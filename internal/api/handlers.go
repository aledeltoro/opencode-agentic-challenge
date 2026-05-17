// Package api wires the HTTP router and provides handler stubs.
// Full business logic is added in Phase 2.
package api

import (
	"net/http"

	"github.com/alejodeltoro/yuno-paygate/internal/config"
)

// NewRouter creates and returns the service's HTTP handler tree.
// Additional service-layer dependencies (registry, queue, workers, …) will be
// injected via this function in Phase 2; the signature will expand accordingly.
func NewRouter(cfg *config.Config) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", handleHealthz)

	// Stubs — full implementation in Phase 2.
	mux.HandleFunc("POST /payments", handleSubmitPayment)
	mux.HandleFunc("GET /payments/{id}", handleGetPaymentStatus)

	// Chain middleware: RequestID → AccessLog → Recover → mux
	// Recover must be innermost (wrapping only mux) so that AccessLog's
	// responseWriter wrapper is already in place when a panic fires, allowing
	// Recover to write the 500 status through the wrapper and AccessLog to log
	// the final status code correctly.
	return RequestID(AccessLog(Recover(mux)))
}

// handleHealthz always returns 200 OK with a trivial JSON body.
// It is intentionally unconditional in Phase 1; Phase 3 will add /readyz for
// liveness-aware health checks.
func handleHealthz(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleSubmitPayment is a stub for POST /payments.
// Returns 501 Not Implemented until Phase 2 wires in the registry and queue.
func handleSubmitPayment(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusNotImplemented, map[string]string{"status": "not implemented"})
}

// handleGetPaymentStatus is a stub for GET /payments/{id}.
// Returns 501 Not Implemented until Phase 2 wires in the registry.
func handleGetPaymentStatus(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusNotImplemented, map[string]string{"status": "not implemented"})
}
