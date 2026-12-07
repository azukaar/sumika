package services

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	malgo "github.com/gen2brain/malgo"
	"github.com/gorilla/websocket"

	"github.com/azukaar/sumika/server/config"
	"github.com/azukaar/sumika/server/types"
	"github.com/azukaar/sumika/server/utils"
)

// ---------------------------------------------------------------------------
// intents.json types
// ---------------------------------------------------------------------------

type IntentsData struct {
	Devices []IntentDevice         `json:"devices"`
	Zones   map[string]interface{} `json:"zones"`
}

type IntentDevice struct {
	FriendlyName string           `json:"friendly_name"`
	IEEEAddress  string           `json:"ieee_address"`
	CustomName   string           `json:"custom_name"`
	Categories   []string         `json:"categories"`
	Zones        []string         `json:"zones"`
	Properties   []IntentProperty `json:"properties"`
}

type IntentProperty struct {
	Name       string        `json:"name"`
	Type       string        `json:"type"`
	IsWritable bool          `json:"is_writable"`
	Values     []string      `json:"values,omitempty"`
	MinValue   *float64      `json:"min_value,omitempty"`
	MaxValue   *float64      `json:"max_value,omitempty"`
	Unit       string        `json:"unit,omitempty"`
	Presets    []IntentPreset `json:"presets,omitempty"`
}

type IntentPreset struct {
	Name        string  `json:"name"`
	Value       float64 `json:"value"`
	Description string  `json:"description,omitempty"`
}

// ---------------------------------------------------------------------------
// OpenAI Realtime session
// ---------------------------------------------------------------------------

const (
	openAIRealtimeURL   = "wss://api.openai.com/v1/realtime"
	defaultRealtimeModel = "gpt-realtime" // GA model; override with OPENAI_REALTIME_MODEL
	defaultVoice         = "alloy"
	sessionTimeout       = 2 * time.Minute
	// Close the session when nobody starts speaking this long after it opened or after the AI's
	// last reply finished playing (false triggers, answered questions).
	idleTimeout = 8 * time.Second
	audioInBufSize       = 100
	audioOutBufSize      = 300
)

// SessionContext describes where a conversation comes from and who may be talking.
type SessionContext struct {
	Room      string   // room (zone) of the mic that heard the wake word; default target for requests
	Languages []string // languages the household speaks; anything else is ignored. Empty = any
}

// OpenAISession manages a single voice conversation over the OpenAI
// Realtime WebSocket API.
type OpenAISession struct {
	conn    *websocket.Conn
	writeMu sync.Mutex // serialises WebSocket writes

	apiKey  string
	model   string
	voice   string
	devices []IntentDevice
	ctx     SessionContext

	audioIn  chan []byte // 16 kHz PCM from mic
	audioOut chan []byte // 24 kHz PCM to speaker

	// Callbacks — set by the caller before Connect().
	OnCommand    func(types.DeviceCommand)
	OnTranscript func(text string)
	OnError      func(err error)
	OnEnd        func()

	echoCanceller *EchoCanceller // nil when echo cancellation is disabled

	ending          bool
	active          bool
	speaking        bool      // true while AI is producing audio
	audioRecvStart  time.Time // when first audio delta of current response arrived
	audioRecvBytes  int64     // total decoded PCM bytes received for current response
	lastAITranscript string  // last thing the AI said — used for echo detection
	idleGen          int     // bumped on user speech; a pending idle timeout only fires if unchanged
	mu              sync.Mutex
	closeOnce       sync.Once
	done            chan struct{}
}

// NewOpenAISession creates a session. Call Connect() to start it.
func NewOpenAISession(apiKey string, devices []IntentDevice, sctx SessionContext, echoCancellation bool) *OpenAISession {
	model := os.Getenv("OPENAI_REALTIME_MODEL")
	if model == "" {
		model = defaultRealtimeModel
	}
	voice := os.Getenv("OPENAI_VOICE")
	if voice == "" {
		voice = defaultVoice
	}
	s := &OpenAISession{
		apiKey:   apiKey,
		model:    model,
		voice:    voice,
		devices:  devices,
		ctx:      sctx,
		audioIn:  make(chan []byte, audioInBufSize),
		audioOut: make(chan []byte, audioOutBufSize),
		done:     make(chan struct{}),
	}
	if echoCancellation {
		s.echoCanceller = NewEchoCanceller()
		utils.Log("OpenAI Realtime: echo cancellation enabled")
	}
	return s
}

// Connect dials the WebSocket and starts background goroutines.
func (s *OpenAISession) Connect() error {
	url := fmt.Sprintf("%s?model=%s", openAIRealtimeURL, s.model)

	header := http.Header{}
	header.Set("Authorization", "Bearer "+s.apiKey)
	// No "OpenAI-Beta: realtime=v1" header: the beta API shape has been shut down, this speaks the GA protocol.

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}
	conn, _, err := dialer.Dial(url, header)
	if err != nil {
		return fmt.Errorf("openai realtime dial: %w", err)
	}
	s.conn = conn

	s.mu.Lock()
	s.active = true
	s.mu.Unlock()

	go s.readLoop()
	go s.audioSendLoop()

	// Session timeout
	go func() {
		timer := time.NewTimer(sessionTimeout)
		defer timer.Stop()
		select {
		case <-timer.C:
			utils.Warn("OpenAI Realtime: session timeout, closing")
			s.Close()
		case <-s.done:
		}
	}()

	utils.Log(fmt.Sprintf("OpenAI Realtime: connected (model=%s, voice=%s)", s.model, s.voice))
	return nil
}

// Close tears down the session. Safe to call multiple times.
func (s *OpenAISession) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.active = false
		s.mu.Unlock()

		if s.conn != nil {
			_ = s.conn.Close()
		}
		close(s.done)

		if s.OnEnd != nil {
			s.OnEnd()
		}
	})
}

// Done returns a channel closed when the session ends.
func (s *OpenAISession) Done() <-chan struct{} { return s.done }

// IsActive reports whether the session is connected.
func (s *OpenAISession) IsActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

// SendAudio queues a 16 kHz PCM chunk for transmission to OpenAI.
// Non-blocking; drops audio if the send buffer is full.
// Audio always flows into the pipeline so the echo canceller can adapt
// continuously. The actual gating (mute) happens in audioSendLoop.
func (s *OpenAISession) SendAudio(pcm16k []byte) {
	if !s.IsActive() {
		return
	}
	buf := make([]byte, len(pcm16k))
	copy(buf, pcm16k)
	select {
	case s.audioIn <- buf:
	default:
	}
}

// ---------------------------------------------------------------------------
// Event loop
// ---------------------------------------------------------------------------

func (s *OpenAISession) readLoop() {
	defer s.Close()
	for {
		_, msg, err := s.conn.ReadMessage()
		if err != nil {
			if s.IsActive() {
				utils.Warn(fmt.Sprintf("OpenAI Realtime: read error: %v", err))
				if s.OnError != nil {
					s.OnError(err)
				}
			}
			return
		}
		s.handleEvent(msg)
	}
}

func (s *OpenAISession) handleEvent(raw []byte) {
	var ev map[string]interface{}
	if err := json.Unmarshal(raw, &ev); err != nil {
		utils.Warn(fmt.Sprintf("OpenAI Realtime: bad JSON: %v", err))
		return
	}
	evType, _ := ev["type"].(string)

	switch evType {
	case "session.created":
		utils.Debug("OpenAI Realtime: session created, sending config")
		s.sendEvent(s.buildSessionUpdate())

	case "session.updated":
		utils.Debug("OpenAI Realtime: session configured")
		s.armIdleTimeout()

	case "response.output_audio.delta":
		s.mu.Lock()
		if !s.speaking {
			s.speaking = true
			s.audioRecvStart = time.Now()
			s.audioRecvBytes = 0
			// Without echo cancellation, discard any mic audio OpenAI already buffered.
			if s.echoCanceller == nil {
				go func() { _ = s.sendEvent(map[string]interface{}{"type": "input_audio_buffer.clear"}) }()
			}
		}
		s.mu.Unlock()
		s.handleAudioDelta(ev)

	case "response.output_audio.done":
		// AI finished sending audio, but the playback pipeline still has
		// buffered data. Estimate remaining playback time and wait.
		go func() {
			s.mu.Lock()
			// 24 kHz × 2 bytes/sample = 48000 bytes/sec
			totalDur := time.Duration(float64(s.audioRecvBytes) / 48000.0 * float64(time.Second))
			elapsed := time.Since(s.audioRecvStart)
			s.mu.Unlock()

			remaining := totalDur - elapsed
			if remaining > 0 {
				time.Sleep(remaining)
			}
			// Extra grace for OS audio buffer + room reverb tail.
			time.Sleep(500 * time.Millisecond)

			s.mu.Lock()
			s.speaking = false
			s.mu.Unlock()
			if s.echoCanceller == nil {
				utils.Debug("OpenAI Realtime: mic un-muted after AI speech")
			} else {
				utils.Debug("OpenAI Realtime: AI speech playback finished")
			}
		}()

	case "response.done":
		s.handleResponseDone(ev)

	case "conversation.item.input_audio_transcription.completed":
		if transcript, ok := ev["transcript"].(string); ok && transcript != "" {
			utils.Log(fmt.Sprintf("OpenAI Realtime: user said: \"%s\"", transcript))
			if s.OnTranscript != nil {
				s.OnTranscript(transcript)
			}
			if foreignSpeech(transcript, s.ctx.Languages) {
				// The model doesn't reliably ignore short phrases in other languages (it answers
				// "네?" to a Korean "Sumida!"), so drop them here: cancel any reply and end silently.
				utils.Log("OpenAI Realtime: speech in a language that isn't selected, ending session")
				s.mu.Lock()
				s.ending = true
				s.mu.Unlock()
				_ = s.sendEvent(map[string]interface{}{"type": "response.cancel"})
				s.Close()
			}
		}

	case "input_audio_buffer.speech_started":
		utils.Debug("OpenAI Realtime: speech started")
		s.mu.Lock()
		s.idleGen++ // the user is talking: cancel any pending idle timeout
		s.mu.Unlock()

	case "input_audio_buffer.speech_stopped":
		utils.Debug("OpenAI Realtime: speech stopped")

	case "response.output_audio_transcript.done":
		if transcript, ok := ev["transcript"].(string); ok && transcript != "" {
			utils.Debug(fmt.Sprintf("OpenAI Realtime: assistant said: \"%s\"", transcript))
		}

	case "error":
		errObj, _ := ev["error"].(map[string]interface{})
		errMsg, _ := errObj["message"].(string)
		utils.Warn(fmt.Sprintf("OpenAI Realtime: error: %s", errMsg))
		if s.OnError != nil {
			s.OnError(fmt.Errorf("openai: %s", errMsg))
		}

	default:
		if os.Getenv("DEBUG_OPENAI") != "" {
			utils.Debug(fmt.Sprintf("OpenAI Realtime: %s", evType))
		}
	}
}

// ---------------------------------------------------------------------------
// Audio I/O
// ---------------------------------------------------------------------------

func (s *OpenAISession) audioSendLoop() {
	for {
		select {
		case pcm, ok := <-s.audioIn:
			if !ok {
				return
			}
			// Always run EC so the filter keeps adapting, even during mute.
			if s.echoCanceller != nil {
				pcm = s.echoCanceller.Process(pcm)
			}

			// Decide whether to forward to OpenAI.
			s.mu.Lock()
			isSpeaking := s.speaking
			speakStart := s.audioRecvStart
			s.mu.Unlock()

			if isSpeaking {
				// Hard-mute for first 2s to block the initial echo burst.
				if time.Since(speakStart) < 2*time.Second {
					continue
				}
				// After 2s: with EC the cleaned audio goes through (user
				// can interrupt); without EC stay muted (no way to filter).
				if s.echoCanceller == nil {
					continue
				}
			}

			upsampled := upsample16to24(pcm)
			encoded := base64.StdEncoding.EncodeToString(upsampled)
			_ = s.sendEvent(map[string]interface{}{
				"type":  "input_audio_buffer.append",
				"audio": encoded,
			})
		case <-s.done:
			return
		}
	}
}

func (s *OpenAISession) handleAudioDelta(ev map[string]interface{}) {
	deltaB64, ok := ev["delta"].(string)
	if !ok || deltaB64 == "" {
		return
	}
	pcm, err := base64.StdEncoding.DecodeString(deltaB64)
	if err != nil {
		return
	}
	s.mu.Lock()
	s.audioRecvBytes += int64(len(pcm))
	s.mu.Unlock()
	select {
	case s.audioOut <- pcm:
	default:
	}
}

// ---------------------------------------------------------------------------
// Response / function calling
// ---------------------------------------------------------------------------

func (s *OpenAISession) handleResponseDone(ev map[string]interface{}) {
	resp, ok := ev["response"].(map[string]interface{})
	if !ok {
		return
	}
	output, ok := resp["output"].([]interface{})
	if !ok {
		return
	}

	called, ending := false, false
	for _, item := range output {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if m["type"] == "function_call" {
			callID, _ := m["call_id"].(string)
			name, _ := m["name"].(string)
			args, _ := m["arguments"].(string)
			called = true
			if s.executeFunctionCall(callID, name, args) {
				ending = true
			}
		}
	}

	if ending {
		// No follow-up response: whatever the AI had to say was in this response, so a new one
		// would only add an unwanted "goodbye". Close once that speech (if any) has played.
		go func() {
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				s.mu.Lock()
				speaking := s.speaking
				s.mu.Unlock()
				if !speaking {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			s.Close()
		}()
		return
	}
	if called {
		// Let the AI continue after seeing the function results.
		_ = s.sendEvent(map[string]interface{}{
			"type": "response.create",
		})
		return
	}
	// A reply without tool calls (an answer, or "Yes?"): end the session unless the user speaks again.
	s.armIdleTimeout()
}

// armIdleTimeout closes the session if the user doesn't start speaking within idleTimeout
// after the AI's current speech (if any) has finished playing.
func (s *OpenAISession) armIdleTimeout() {
	s.mu.Lock()
	s.idleGen++
	gen := s.idleGen
	s.mu.Unlock()

	go func() {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			s.mu.Lock()
			speaking := s.speaking
			s.mu.Unlock()
			if !speaking {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		select {
		case <-time.After(idleTimeout):
		case <-s.done:
			return
		}
		s.mu.Lock()
		stale := gen != s.idleGen
		s.mu.Unlock()
		if !stale {
			utils.Log("OpenAI Realtime: no speech, ending session")
			s.Close()
		}
	}()
}

// executeFunctionCall runs one tool call and returns its result to the AI.
// Reports whether the call ends the conversation.
func (s *OpenAISession) executeFunctionCall(callID, name, argsJSON string) bool {
	var result string
	ending := false

	switch name {
	case "control_device":
		result = s.controlDevice(argsJSON)

	case "end_conversation":
		utils.Log("OpenAI Realtime: AI called end_conversation")
		result = `{"success":true}`
		ending = true
		s.mu.Lock()
		s.ending = true
		s.mu.Unlock()

	default:
		result = fmt.Sprintf(`{"error":"unknown function %s"}`, name)
	}

	_ = s.sendEvent(map[string]interface{}{
		"type": "conversation.item.create",
		"item": map[string]interface{}{
			"type":    "function_call_output",
			"call_id": callID,
			"output":  result,
		},
	})
	return ending
}

func (s *OpenAISession) controlDevice(argsJSON string) string {
	var args struct {
		IEEEAddresses []string               `json:"ieee_addresses"`
		Settings      map[string]interface{} `json:"settings"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return fmt.Sprintf(`{"success":false,"error":"bad args: %s"}`, err)
	}
	if len(args.IEEEAddresses) == 0 || len(args.Settings) == 0 {
		return `{"success":false,"error":"ieee_addresses and settings are required"}`
	}

	var changed []string
	for _, addr := range args.IEEEAddresses {
		// Resolve device name for logging.
		deviceName := addr
		for _, dev := range s.devices {
			if dev.IEEEAddress == addr {
				if dev.CustomName != "" {
					deviceName = dev.CustomName
				}
				break
			}
		}

		for _, property := range orderedSettingKeys(args.Settings) {
			raw := args.Settings[property]
			value := raw
			if str, ok := raw.(string); ok {
				value = parseControlValue(str)
			}

			utils.Log(fmt.Sprintf("OpenAI Realtime: %s → %s = %v", deviceName, property, value))
			if s.OnCommand != nil {
				s.OnCommand(types.DeviceCommand{
					IEEEAddress: addr,
					CustomName:  deviceName,
					Property:    property,
					Value:       value,
				})
			}
		}
		changed = append(changed, deviceName)
	}

	out, _ := json.Marshal(map[string]interface{}{"success": true, "devices": changed})
	return string(out)
}

// orderedSettingKeys returns the setting names with "state" first (so a light is on before its
// brightness/color are applied), then the rest alphabetically.
func orderedSettingKeys(settings map[string]interface{}) []string {
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if (keys[i] == "state") != (keys[j] == "state") {
			return keys[i] == "state"
		}
		return keys[i] < keys[j]
	})
	return keys
}

// parseControlValue turns a string value into a JSON object/array or a number when it is one
// (e.g. `{"hex":"#FF0000"}` or "120"); anything else (ON, OFF, preset names) stays a string.
func parseControlValue(str string) interface{} {
	var jsonVal interface{}
	if err := json.Unmarshal([]byte(str), &jsonVal); err == nil {
		switch jsonVal.(type) {
		case map[string]interface{}, []interface{}:
			return jsonVal
		}
	}
	if f, err := strconv.ParseFloat(str, 64); err == nil {
		return f
	}
	return str
}

// ---------------------------------------------------------------------------
// Session configuration builders
// ---------------------------------------------------------------------------

func (s *OpenAISession) buildSessionUpdate() map[string]interface{} {
	return map[string]interface{}{
		"type": "session.update",
		// GA session shape: audio settings nested under audio.input / audio.output.
		// output_modalities can't be ["text","audio"] any more; "audio" still produces transcripts.
		"session": map[string]interface{}{
			"type":              "realtime",
			"output_modalities": []string{"audio"},
			"instructions":      buildSystemPrompt(s.devices, s.ctx),
			"audio": map[string]interface{}{
				"input": map[string]interface{}{
					"format": map[string]interface{}{"type": "audio/pcm", "rate": 24000},
					"transcription": map[string]interface{}{
						"model": "gpt-4o-mini-transcribe",
					},
					"turn_detection": map[string]interface{}{
						"type":                "server_vad",
						"threshold":           0.5,
						"prefix_padding_ms":   300,
						"silence_duration_ms": 500,
					},
				},
				"output": map[string]interface{}{
					"format": map[string]interface{}{"type": "audio/pcm", "rate": 24000},
					"voice":  s.voice,
				},
			},
			"tools":       buildTools(s.devices),
			"tool_choice": "auto",
		},
	}
}

func buildTools(devices []IntentDevice) []interface{} {
	tools := []interface{}{
		map[string]interface{}{
			"type":        "function",
			"name":        "control_device",
			"description": "Apply settings to one or more smart home devices in a single call. Every listed device gets every setting, so group devices that share the same settings (e.g. all lights of a room) and call it once per group. Use the exact ieee_address values from the device list.",
			"parameters": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"ieee_addresses": map[string]interface{}{
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"description": "IEEE addresses of the devices to change",
					},
					"settings": map[string]interface{}{
						"type":                 "object",
						"additionalProperties": true,
						"description":          "Property → value to set, e.g. {\"state\":\"ON\",\"brightness\":120,\"color_temp\":400} or {\"color\":{\"hex\":\"#FF0000\"}}. ON/OFF/TOGGLE for binary properties, numbers for numeric ones, a preset name where presets are listed.",
					},
				},
				"required": []string{"ieee_addresses", "settings"},
			},
		},
		map[string]interface{}{
			"type":        "function",
			"name":        "end_conversation",
			"description": "End the voice session. Call it as soon as the request is carried out, when the user says goodbye, or right away without speaking when what you heard was not meant for you (false trigger).",
			"parameters": map[string]interface{}{
				"type":       "object",
				"properties": map[string]interface{}{},
			},
		},
	}
	return tools
}

func buildSystemPrompt(devices []IntentDevice, sctx SessionContext) string {
	var sb strings.Builder
	sb.WriteString(`You are Sumika, the voice assistant of a smart home. Your job is to control the home's devices with the control_device function. You are not a general-purpose chatbot.

FALSE TRIGGERS: You only start listening after a wake-word detector thinks it heard your name, and it often fires by mistake on TV, films, music or conversations that are not meant for you. If what you hear is not a request a smart-home assistant could act on (for example people talking about buying a table or visiting someone, film dialogue, song lyrics, noise, or fragments that don't make sense), it was a false trigger: say nothing at all (no greeting, apology or question) and call end_conversation immediately. If you only hear your name and nothing else, the user is calling you: answer with the single word "Yes?" (in the household's language) and wait for the request.

`)

	if len(sctx.Languages) > 0 {
		langs := strings.Join(sctx.Languages, ", ")
		sb.WriteString(fmt.Sprintf(`LANGUAGES: The people in this home only talk to you in: %s. Speech that contains any words in another language is background audio (TV, films), even if it also contains something that sounds like your name: treat it as a false trigger, say nothing and call end_conversation. This rule comes before every other rule, including answering when you hear your name. Reply in the language the user spoke to you, from that list; if you can't tell, use %s. Your name is not a hint about which language to use.

`, langs, sctx.Languages[0]))
	} else {
		sb.WriteString("LANGUAGE: Reply in the language the user spoke to you. Your name is not a hint about which language to use.\n\n")
	}

	sb.WriteString(`BEHAVIOUR:
- Only speak when it is really necessary: to answer a question, to say something failed, or when a request is truly impossible to interpret. A chime already tells the user you are done.
- After carrying out a request, do not confirm it, describe it, or ask "anything else?": call end_conversation without speaking.
- Take initiative. For a mood or scene ("make it cozy", "movie time", "I'm going to bed"), choose fitting settings yourself (which lights, brightness, color temperature or color) and apply them. Don't describe the mood or the settings, and don't ask for confirmation.
- When a request is slightly ambiguous, pick the most sensible interpretation instead of asking.
- Make all the device changes a request needs at once: one control_device call per group of devices that get the same settings, all in the same response.
- You cannot read the current state of devices or sensors. If asked about it, say briefly that you can't check that yet, and never change a device when the user only asked a question.
- Once you have answered or done what was asked, call end_conversation in that same response.
- When you do speak, keep it to one short sentence.

`)

	if sctx.Room != "" {
		sb.WriteString(fmt.Sprintf(`ROOM: The microphone that heard this request is in the %q room. When the user doesn't name a room ("turn on the lights", "make it cozy"), act on the devices in %q. Act on other rooms only when the user names them or asks for the whole home.

`, sctx.Room, sctx.Room))
	}

	// Color control instructions.
	sb.WriteString("COLOR CONTROL: To change a light's color, use the setting \"color\" with a JSON object value.\n")
	sb.WriteString("  Examples: {\"hex\":\"#FF0000\"} for red, {\"hue\":120,\"saturation\":254} for green.\n")
	sb.WriteString("  Do NOT set hue or saturation as separate properties — always combine them under \"color\".\n")
	sb.WriteString("  Common colors: red=#FF0000, green=#00FF00, blue=#0000FF, yellow=#FFFF00,\n")
	sb.WriteString("  purple=#800080, orange=#FFA500, pink=#FFC0CB, cyan=#00FFFF, white=#FFFFFF.\n\n")

	sb.WriteString("Available devices:\n")

	for _, dev := range devices {
		name := dev.CustomName
		if name == "" {
			name = dev.FriendlyName
		}

		// Filter to writable properties, skip hue/saturation (covered by color instruction).
		var props []string
		hasColor := false
		for _, p := range dev.Properties {
			if !p.IsWritable {
				continue
			}
			if p.Name == "hue" || p.Name == "saturation" {
				hasColor = true
				continue
			}
			desc := p.Name
			if len(p.Values) > 0 {
				desc += "(" + strings.Join(p.Values, "/") + ")"
			}
			if p.MinValue != nil && p.MaxValue != nil {
				desc += fmt.Sprintf("(%.0f–%.0f", *p.MinValue, *p.MaxValue)
				if p.Unit != "" {
					desc += " " + p.Unit
				}
				desc += ")"
			}
			if len(p.Presets) > 0 {
				var names []string
				for _, pr := range p.Presets {
					names = append(names, pr.Name)
				}
				desc += " presets:" + strings.Join(names, "/")
			}
			props = append(props, desc)
		}
		if hasColor {
			props = append(props, "color (use JSON: {\"hex\":\"#RRGGBB\"} or {\"hue\":0-360,\"saturation\":0-254})")
		}
		if len(props) == 0 {
			continue
		}

		zones := filterNonEmpty(dev.Zones)
		zonePart := ""
		if len(zones) > 0 {
			zonePart = ", " + strings.Join(zones, "/")
		}
		catPart := ""
		if len(dev.Categories) > 0 {
			catPart = " [" + dev.Categories[0] + "]"
		}

		sb.WriteString(fmt.Sprintf("\n- %s (ieee: %s%s)%s\n", name, dev.IEEEAddress, zonePart, catPart))
		sb.WriteString("    " + strings.Join(props, " | ") + "\n")
	}
	return sb.String()
}

// Writing systems used by the languages offered in the settings. Latin is always accepted
// (names, brands and loanwords show up in Latin script in any language).
var languageScripts = map[string][]*unicode.RangeTable{
	"english": {unicode.Latin}, "french": {unicode.Latin}, "spanish": {unicode.Latin},
	"german": {unicode.Latin}, "italian": {unicode.Latin}, "portuguese": {unicode.Latin},
	"dutch": {unicode.Latin}, "polish": {unicode.Latin},
	"russian":  {unicode.Cyrillic},
	"arabic":   {unicode.Arabic},
	"hindi":    {unicode.Devanagari},
	"chinese":  {unicode.Han},
	"japanese": {unicode.Hiragana, unicode.Katakana, unicode.Han},
	"korean":   {unicode.Hangul, unicode.Han},
}

var detectableScripts = []*unicode.RangeTable{
	unicode.Hangul, unicode.Hiragana, unicode.Katakana, unicode.Han, unicode.Cyrillic,
	unicode.Arabic, unicode.Devanagari, unicode.Thai, unicode.Hebrew, unicode.Greek,
}

// foreignSpeech reports whether a transcript is clearly in a language the household doesn't speak:
// at least two words written in a script none of the selected languages use. A single such word
// is let through, because the transcriber sometimes writes a lone "Sumika" as スミカ or 수미카.
// Languages written in Latin script can't be told apart this way; the prompt handles those.
func foreignSpeech(transcript string, languages []string) bool {
	if len(languages) == 0 {
		return false
	}
	allowed := []*unicode.RangeTable{unicode.Latin}
	for _, lang := range languages {
		scripts, ok := languageScripts[strings.ToLower(strings.TrimSpace(lang))]
		if !ok {
			return false // unknown language: don't guess which scripts it uses
		}
		allowed = append(allowed, scripts...)
	}

	foreignWords := 0
	for _, word := range strings.FieldsFunc(transcript, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	}) {
		for _, r := range word {
			if !unicode.IsLetter(r) || unicode.In(r, allowed...) {
				continue
			}
			if unicode.In(r, detectableScripts...) {
				foreignWords++
				break
			}
		}
	}
	return foreignWords >= 2
}

func filterNonEmpty(ss []string) []string {
	var out []string
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// WebSocket helpers
// ---------------------------------------------------------------------------

func (s *OpenAISession) sendEvent(ev map[string]interface{}) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.conn == nil {
		return fmt.Errorf("connection closed")
	}
	return s.conn.WriteJSON(ev)
}

// ---------------------------------------------------------------------------
// intents.json loader
// ---------------------------------------------------------------------------

func loadIntentsData() (*IntentsData, error) {
	path := buildAssetPath("intents.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read intents.json: %w", err)
	}
	var intents IntentsData
	if err := json.Unmarshal(data, &intents); err != nil {
		return nil, fmt.Errorf("parse intents.json: %w", err)
	}
	return &intents, nil
}

// ---------------------------------------------------------------------------
// Audio resampling: 16 kHz → 24 kHz (ratio 3:2, linear interpolation)
// ---------------------------------------------------------------------------

func upsample16to24(pcm16k []byte) []byte {
	inSamples := len(pcm16k) / 2
	if inSamples < 2 {
		return pcm16k
	}
	outSamples := inSamples * 3 / 2
	out := make([]byte, outSamples*2)

	for i := 0; i < outSamples; i++ {
		srcPos := float64(i) * 2.0 / 3.0
		idx := int(srcPos)
		frac := srcPos - float64(idx)

		if idx >= inSamples-1 {
			copy(out[i*2:], pcm16k[(inSamples-1)*2:(inSamples-1)*2+2])
			continue
		}
		s0 := int16(binary.LittleEndian.Uint16(pcm16k[idx*2:]))
		s1 := int16(binary.LittleEndian.Uint16(pcm16k[(idx+1)*2:]))
		sample := int16(float64(s0) + frac*float64(s1-s0))
		binary.LittleEndian.PutUint16(out[i*2:], uint16(sample))
	}
	return out
}

// ---------------------------------------------------------------------------
// Echo cancellation — NLMS adaptive filter
// ---------------------------------------------------------------------------
//
// Subtracts estimated speaker echo from the mic signal. The playback audio
// (reference) is fed via FeedReference; the mic audio is cleaned by Process.
// The adaptive filter automatically learns the echo path (delay + room
// response) within ~1-2 seconds.

const (
	ecFilterMs   = 150                                  // filter length (ms)
	ecSampleRate = 16000                                // working sample rate
	ecFilterLen  = ecFilterMs * ecSampleRate / 1000     // 2400 taps
	ecStepSize   = 0.25                                 // NLMS adaptation rate
)

type EchoCanceller struct {
	weights []float64 // adaptive FIR filter
	refBuf  []float64 // circular reference buffer
	refPos  int

	incoming []byte     // pending 24 kHz reference audio from playback thread
	inMu     sync.Mutex // protects incoming only (fast append)
}

func NewEchoCanceller() *EchoCanceller {
	return &EchoCanceller{
		weights: make([]float64, ecFilterLen),
		refBuf:  make([]float64, ecFilterLen),
	}
}

// FeedReference enqueues playback audio (24 kHz PCM). Called from the
// audio playback callback — must be fast.
func (ec *EchoCanceller) FeedReference(pcm24k []byte) {
	pcm16k := downsample24to16(pcm24k)
	if len(pcm16k) == 0 {
		return
	}
	ec.inMu.Lock()
	ec.incoming = append(ec.incoming, pcm16k...)
	ec.inMu.Unlock()
}

// Process removes estimated echo from 16 kHz mic audio.
// Called from audioSendLoop (regular goroutine, not an audio callback).
func (ec *EchoCanceller) Process(mic16k []byte) []byte {
	// Drain pending reference audio into the ring buffer.
	ec.inMu.Lock()
	refData := ec.incoming
	ec.incoming = nil
	ec.inMu.Unlock()

	for i := 0; i+1 < len(refData); i += 2 {
		s := float64(int16(binary.LittleEndian.Uint16(refData[i:]))) / 32768.0
		ec.refBuf[ec.refPos] = s
		ec.refPos = (ec.refPos + 1) % ecFilterLen
	}

	// NLMS: for each mic sample, estimate and subtract echo.
	out := make([]byte, len(mic16k))
	for i := 0; i+1 < len(mic16k); i += 2 {
		micF := float64(int16(binary.LittleEndian.Uint16(mic16k[i:]))) / 32768.0

		var echo, refPow float64
		for j := 0; j < ecFilterLen; j++ {
			idx := (ec.refPos - 1 - j + ecFilterLen) % ecFilterLen
			r := ec.refBuf[idx]
			echo += ec.weights[j] * r
			refPow += r * r
		}

		errSig := micF - echo

		// Adapt weights.
		if refPow > 1e-10 {
			step := ecStepSize / (refPow + 1e-8)
			for j := 0; j < ecFilterLen; j++ {
				idx := (ec.refPos - 1 - j + ecFilterLen) % ecFilterLen
				ec.weights[j] += step * errSig * ec.refBuf[idx]
			}
		}

		// Clamp to int16 range.
		v := errSig * 32768.0
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		binary.LittleEndian.PutUint16(out[i:], uint16(int16(v)))
	}
	return out
}

// downsample24to16 resamples 24 kHz → 16 kHz PCM (ratio 2:3, linear interpolation).
func downsample24to16(pcm24k []byte) []byte {
	inSamples := len(pcm24k) / 2
	if inSamples < 3 {
		return nil
	}
	outSamples := inSamples * 2 / 3
	out := make([]byte, outSamples*2)
	for i := 0; i < outSamples; i++ {
		srcPos := float64(i) * 3.0 / 2.0
		idx := int(srcPos)
		frac := srcPos - float64(idx)
		if idx >= inSamples-1 {
			copy(out[i*2:], pcm24k[(inSamples-1)*2:(inSamples-1)*2+2])
			continue
		}
		s0 := int16(binary.LittleEndian.Uint16(pcm24k[idx*2:]))
		s1 := int16(binary.LittleEndian.Uint16(pcm24k[(idx+1)*2:]))
		sample := int16(float64(s0) + frac*float64(s1-s0))
		binary.LittleEndian.PutUint16(out[i*2:], uint16(sample))
	}
	return out
}

// ---------------------------------------------------------------------------
// Streaming audio playback (24 kHz)
// ---------------------------------------------------------------------------

// audioBuffer is a simple thread-safe byte buffer for bridging the
// WebSocket reader goroutine and the malgo playback callback thread.
type audioBuffer struct {
	data []byte
	mu   sync.Mutex
}

func (b *audioBuffer) Write(p []byte) {
	b.mu.Lock()
	b.data = append(b.data, p...)
	b.mu.Unlock()
}

func (b *audioBuffer) Read(p []byte) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := copy(p, b.data)
	b.data = append(b.data[:0], b.data[n:]...)
	return n
}

// startOpenAIPlayback plays 24 kHz PCM audio chunks arriving on audioOut.
// Blocks until done is closed. If ec is non-nil, played audio is fed as
// the echo cancellation reference signal.
func startOpenAIPlayback(audioOut <-chan []byte, done <-chan struct{}, ec *EchoCanceller) {
	buf := &audioBuffer{}

	// Feeder: channel → buffer
	go func() {
		for {
			select {
			case chunk, ok := <-audioOut:
				if !ok {
					return
				}
				buf.Write(chunk)
			case <-done:
				return
			}
		}
	}()

	// Reuse shared malgo context if available.
	sharedAudioCtxMutex.RLock()
	ctx := sharedAudioCtx
	sharedAudioCtxMutex.RUnlock()

	var ownCtx *malgo.AllocatedContext
	if ctx == nil {
		var err error
		ownCtx, err = malgo.InitContext(nil, malgo.ContextConfig{}, func(msg string) {})
		if err != nil {
			utils.Warn(fmt.Sprintf("OpenAI playback: init context: %v", err))
			return
		}
		ctx = ownCtx
		defer func() {
			_ = ownCtx.Uninit()
			ownCtx.Free()
		}()
	}

	devCfg := malgo.DefaultDeviceConfig(malgo.Playback)
	devCfg.Playback.Format = malgo.FormatS16
	devCfg.Playback.Channels = 1
	devCfg.SampleRate = 24000

	// Use configured output device.
	cfg := config.GetConfig()
	if (cfg.Voice.OutputDevice != "default" && cfg.Voice.OutputDevice != "") || cfg.Voice.OutputDeviceName != "" {
		if info, err := findAudioDevice(ctx, cfg.Voice.OutputDevice, cfg.Voice.OutputDeviceName, malgo.Playback); err == nil {
			devCfg.Playback.DeviceID = info.ID.Pointer()
		}
	}

	onSendFrames := func(pOutput []byte, _ []byte, _ uint32) {
		n := buf.Read(pOutput)
		for i := n; i < len(pOutput); i++ {
			pOutput[i] = 0 // silence
		}
		// Feed played audio to echo canceller as reference signal.
		if ec != nil {
			ref := make([]byte, len(pOutput))
			copy(ref, pOutput)
			ec.FeedReference(ref)
		}
	}

	device, err := malgo.InitDevice(ctx.Context, devCfg, malgo.DeviceCallbacks{Data: onSendFrames})
	if err != nil {
		utils.Warn(fmt.Sprintf("OpenAI playback: init device: %v", err))
		return
	}
	defer device.Uninit()

	if err := device.Start(); err != nil {
		utils.Warn(fmt.Sprintf("OpenAI playback: start: %v", err))
		return
	}
	defer func() { _ = device.Stop() }()

	<-done
}
