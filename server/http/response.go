package http

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/azukaar/sumika/server/utils"
)

// WriteJSON writes a JSON response with the given data.
// The body is marshaled before anything is written, so a marshal failure can
// still produce a proper 500. Errors writing to the client (e.g. it hung up)
// are only logged, since headers are already sent at that point.
func WriteJSON(w http.ResponseWriter, data interface{}) {
	body, err := json.Marshal(data)
	if err != nil {
		utils.Error(fmt.Sprintf("Failed to encode JSON response (%T)", data), err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"Failed to encode response"}`))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	body = append(body, '\n')
	if _, err := w.Write(body); err != nil {
		utils.Debug(fmt.Sprintf("Failed to write JSON response: %v", err))
	}
}

// WriteError writes a standardized error response
func WriteError(w http.ResponseWriter, status int, message string) {
	w.WriteHeader(status)
	WriteJSON(w, map[string]string{
		"error": message,
	})
}

// WriteSuccess writes a standardized success response
func WriteSuccess(w http.ResponseWriter, message string) {
	WriteJSON(w, map[string]string{
		"message": message,
	})
}

// WriteValidationError writes a validation error response with details
func WriteValidationError(w http.ResponseWriter, errors []string) {
	w.WriteHeader(http.StatusBadRequest)
	WriteJSON(w, map[string]interface{}{
		"error":   "Validation failed",
		"details": errors,
	})
}

// WriteNotFound writes a standardized not found response
func WriteNotFound(w http.ResponseWriter, resource string) {
	WriteError(w, http.StatusNotFound, resource+" not found")
}

// WriteBadRequest writes a standardized bad request response
func WriteBadRequest(w http.ResponseWriter, message string) {
	WriteError(w, http.StatusBadRequest, message)
}

// WriteInternalError writes a standardized internal server error response
func WriteInternalError(w http.ResponseWriter, message string) {
	WriteError(w, http.StatusInternalServerError, message)
}

// WriteConflict writes a standardized conflict response
func WriteConflict(w http.ResponseWriter, message string) {
	WriteError(w, http.StatusConflict, message)
}