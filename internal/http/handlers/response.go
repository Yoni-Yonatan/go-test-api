package handlers

import (
	"encoding/json"
	"net/http"

	"payment-service/internal/http/middleware"
)

type apiErrorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id,omitempty"`
}

type apiErrorEnvelope struct {
	Error apiErrorBody `json:"error"`
}

// WriteJSON encodes payload with Content-Type: application/json and the supplied HTTP status.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// WriteError emits a standardized JSON error envelope preserving request_id traceability.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	reqID := ""
	if r != nil {
		reqID = middleware.RequestIDFromContext(r.Context())
	}
	WriteJSON(w, status, apiErrorEnvelope{
		Error: apiErrorBody{
			Code:      code,
			Message:   message,
			RequestID: reqID,
		},
	})
}
