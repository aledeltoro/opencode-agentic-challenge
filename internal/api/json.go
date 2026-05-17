package api

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// ErrorResponse is the canonical error envelope returned by every non-2xx
// response in the service.
// Details is always emitted (as {} when empty) so clients can rely on the field
// always being present. TransactionID and Message use omitempty because they
// are optional contextual fields, not structural ones.
type ErrorResponse struct {
	Error         string          `json:"error"`
	Message       string          `json:"message,omitempty"`
	TransactionID string          `json:"transaction_id,omitempty"`
	Details       json.RawMessage `json:"details"`
}

// WriteJSON serialises v to JSON, sets the Content-Type header, and writes the
// given HTTP status code. Serialisation errors are swallowed because the
// response header has already been sent; callers must ensure v is serialisable.
func WriteJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// Best-effort: header already written, nothing useful we can do.
		_ = err
	}
}

// WriteError writes a canonical ErrorResponse envelope with the given HTTP
// status code, snake_case error code and human-readable message.
// Details is always emitted as {} when no extra context is available.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	WriteJSON(w, status, ErrorResponse{
		Error:   code,
		Message: message,
		Details: json.RawMessage(`{}`),
	})
}

// WriteErrorWithDetails writes a canonical ErrorResponse with an additional
// structured details payload.
func WriteErrorWithDetails(w http.ResponseWriter, status int, code, message string, details interface{}) {
	raw, err := json.Marshal(details)
	if err != nil {
		raw = json.RawMessage(`{}`)
	}
	WriteJSON(w, status, ErrorResponse{
		Error:   code,
		Message: message,
		Details: raw,
	})
}

// DecodeJSON decodes the JSON body of r into v. It returns a descriptive error
// if the body is empty or malformed. Unknown fields are rejected (strict
// decoding) to surface client bugs early — payment requests must match the
// documented schema exactly.
func DecodeJSON(r *http.Request, v interface{}) error {
	if r.Body == nil {
		return fmt.Errorf("request body is empty")
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}
