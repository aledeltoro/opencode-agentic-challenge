package api

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"
)

// ctxKey is an unexported type for context keys in this package, preventing
// collisions with keys defined in other packages.
type ctxKey string

const requestIDKey ctxKey = "request_id"

// RequestIDFromContext returns the request-ID stored in ctx, or an empty
// string if none was set.
func RequestIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(requestIDKey).(string)
	return v
}

// RequestID is a middleware that generates a UUID v4 for every inbound request,
// stores it in the request context, and echoes it back in the X-Request-ID
// response header.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newUUID()
		ctx := context.WithValue(r.Context(), requestIDKey, id)
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Recover is a middleware that catches any panic from downstream handlers,
// logs the panic value and stack trace via slog, and writes a 500 JSON error
// response using the canonical error envelope.
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("panic recovered",
					"panic", fmt.Sprintf("%v", rec),
					"stack", string(debug.Stack()),
					"request_id", RequestIDFromContext(r.Context()),
				)
				WriteError(w, http.StatusInternalServerError, "internal_error", "an unexpected error occurred")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// AccessLog is a middleware that wraps the ResponseWriter to capture the
// status code, then logs method, path, status, latency, and request-ID after
// the downstream handler returns.
func AccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rw, r)
		slog.Info("access",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rw.status,
			"latency_ms", time.Since(start).Milliseconds(),
			"request_id", RequestIDFromContext(r.Context()),
		)
	})
}

// responseWriter wraps http.ResponseWriter to capture the status code written
// by the downstream handler.
type responseWriter struct {
	http.ResponseWriter
	status  int
	written bool
}

// WriteHeader captures the status code before delegating to the embedded
// ResponseWriter. It is idempotent: only the first call takes effect, matching
// standard library behaviour.
func (rw *responseWriter) WriteHeader(code int) {
	if !rw.written {
		rw.status = code
		rw.written = true
		rw.ResponseWriter.WriteHeader(code)
	}
}

// Write ensures the status is marked as written (implicitly 200) if
// WriteHeader was never called before the first Write.
func (rw *responseWriter) Write(b []byte) (int, error) {
	if !rw.written {
		rw.written = true
		rw.status = http.StatusOK // be explicit: Go's implicit status on first Write is 200
	}
	return rw.ResponseWriter.Write(b)
}

// newUUID generates a random UUID v4 string using crypto/rand.
// Format: xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	// Set version 4 (bits 12–15 of byte 6)
	b[6] = (b[6] & 0x0f) | 0x40
	// Set variant bits (bits 6–7 of byte 8)
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
