package realtime

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/azukaar/sumika/server/utils"
	"github.com/gorilla/websocket"
)

// WebSocket upgrader with proper settings
var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		// Allow all origins for now - in production, restrict this
		return true
	},
}

// Client represents a WebSocket connection
type Client struct {
	conn   *websocket.Conn
	send   chan []byte
	hub    *Hub
	id     string
}

// Hub maintains the set of active clients and broadcasts messages to them
type Hub struct {
	clients    map[*Client]bool
	broadcast  chan []byte
	register   chan *Client
	unregister chan *Client
	mutex      sync.RWMutex
}

// DeviceUpdate represents a device state change to send to clients
type DeviceUpdate struct {
	Type       string                 `json:"type"`        // "device_update", "device_list", etc.
	DeviceName string                 `json:"device_name,omitempty"`
	State      map[string]interface{} `json:"state,omitempty"`
	Device     interface{}            `json:"device,omitempty"`    // Full device object for new devices
	Timestamp  string                 `json:"timestamp"`
}

var globalHub *Hub

// Initialize creates the global hub instance
func Initialize() {
	globalHub = &Hub{
		clients:    make(map[*Client]bool),
		broadcast:  make(chan []byte, 1024),
		register:   make(chan *Client),
		unregister: make(chan *Client),
	}
	go globalHub.run()
}

// GetHub returns the global hub instance
func GetHub() *Hub {
	return globalHub
}

// run handles the main hub loop
func (h *Hub) run() {
	for {
		select {
		case client := <-h.register:
			h.mutex.Lock()
			h.clients[client] = true
			h.mutex.Unlock()
			utils.Debug(fmt.Sprintf("WebSocket client connected: %s (total: %d)", client.id, len(h.clients)))

		case client := <-h.unregister:
			h.mutex.Lock()
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				close(client.send)
				utils.Debug(fmt.Sprintf("WebSocket client disconnected: %s (total: %d)", client.id, len(h.clients)))
			}
			h.mutex.Unlock()

		case message := <-h.broadcast:
			// Full lock: slow clients are removed from the map below
			h.mutex.Lock()
			for client := range h.clients {
				select {
				case client.send <- message:
				default:
					// Client's send buffer is full; drop the client, it will reconnect
					delete(h.clients, client)
					close(client.send)
					utils.Warn(fmt.Sprintf("WebSocket client %s too slow, disconnecting", client.id))
				}
			}
			h.mutex.Unlock()
		}
	}
}

// BroadcastEvent sends a generic event to all connected clients
func BroadcastEvent(eventType string, data map[string]interface{}) {
	if globalHub == nil {
		return
	}
	globalHub.BroadcastEventData(eventType, data)
}

// BroadcastEventData sends event data to all connected clients
func (h *Hub) BroadcastEventData(eventType string, data map[string]interface{}) {
	if h == nil {
		return
	}
	
	// Add event type and timestamp
	event := map[string]interface{}{
		"type":      eventType,
		"timestamp": time.Now().Format(time.RFC3339),
	}
	
	// Merge data into event
	for k, v := range data {
		event[k] = v
	}
	
	message, err := json.Marshal(event)
	if err != nil {
		utils.Error("Error marshaling WebSocket event", err)
		return
	}
	
	utils.Debug(fmt.Sprintf("Broadcasting event %s", eventType))
	select {
	case h.broadcast <- message:
	default:
		utils.Warn("WebSocket broadcast channel full, dropping message")
	}
}

// BroadcastDeviceUpdate sends a device state update to all connected clients
func (h *Hub) BroadcastDeviceUpdate(deviceName string, newState, oldState map[string]interface{}) {
	if h == nil {
		return
	}

	// Create incremental update with only changed fields
	diff := calculateStateDiff(oldState, newState)
	if len(diff) == 0 {
		return // No changes to broadcast
	}

	update := DeviceUpdate{
		Type:       "device_update",
		DeviceName: deviceName,
		State:      diff,
		Timestamp:  fmt.Sprintf("%d", int64(1000000)), // Microsecond timestamp
	}

	message, err := json.Marshal(update)
	if err != nil {
		utils.Error("Error marshaling device update", err)
		return
	}

	utils.Debug(fmt.Sprintf("Broadcasting device update for %s", deviceName))
	select {
	case h.broadcast <- message:
	default:
		utils.Warn("WebSocket broadcast channel full, dropping message")
	}
}

// calculateStateDiff returns only the fields that changed between old and new state
func calculateStateDiff(oldState, newState map[string]interface{}) map[string]interface{} {
	diff := make(map[string]interface{})
	
	// Check for new or changed fields
	for key, newValue := range newState {
		if oldValue, exists := oldState[key]; !exists || !deepEqual(oldValue, newValue) {
			diff[key] = newValue
		}
	}
	
	// Check for removed fields (set to null)
	for key := range oldState {
		if _, exists := newState[key]; !exists {
			diff[key] = nil
		}
	}
	
	return diff
}

// deepEqual compares two interface{} values for deep equality
func deepEqual(a, b interface{}) bool {
	aJson, _ := json.Marshal(a)
	bJson, _ := json.Marshal(b)
	return string(aJson) == string(bJson)
}

// HandleWebSocket handles WebSocket connections
func HandleWebSocket(w http.ResponseWriter, r *http.Request) {
	if globalHub == nil {
		http.Error(w, "WebSocket hub not initialized", http.StatusInternalServerError)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		utils.Warn(fmt.Sprintf("WebSocket upgrade error: %v", err))
		return
	}

	clientID := fmt.Sprintf("%s_%d", r.RemoteAddr, int64(1000000))
	client := &Client{
		conn: conn,
		send: make(chan []byte, 256),
		hub:  globalHub,
		id:   clientID,
	}

	client.hub.register <- client

	// Start client goroutines
	go client.writePump()
	go client.readPump()
}

// readPump handles reading from the WebSocket connection
func (c *Client) readPump() {
	defer func() {
		c.hub.unregister <- c
		c.conn.Close()
	}()

	// Set read deadline and pong handler for keepalive
	c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	for {
		// Read message (mostly for keepalive, we don't expect many client messages)
		_, message, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				utils.Warn(fmt.Sprintf("WebSocket error: %v", err))
			}
			break
		}
		
		// Handle client message if needed
		_ = message
	}
}

// writePump handles writing to the WebSocket connection
func (c *Client) writePump() {
	ticker := time.NewTicker(54 * time.Second)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()

	for {
		select {
		case message, ok := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}

			if err := c.conn.WriteMessage(websocket.TextMessage, message); err != nil {
				utils.Warn(fmt.Sprintf("WebSocket write error: %v", err))
				return
			}

		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}