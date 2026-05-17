// Package api wires the HTTP router and provides request handlers for the
// payment queueing service.
package api

import (
	"net/http"
	"time"

	"github.com/alejodeltoro/yuno-paygate/internal/breaker"
	"github.com/alejodeltoro/yuno-paygate/internal/config"
	"github.com/alejodeltoro/yuno-paygate/internal/idempotency"
	"github.com/alejodeltoro/yuno-paygate/internal/metrics"
	"github.com/alejodeltoro/yuno-paygate/internal/queue"
)

// NewRouter creates and returns the service's HTTP handler tree.
// cfg, registry, q, b, and startTime are injected so handlers can access
// shared state. b may be nil when no circuit breaker is configured.
func NewRouter(cfg *config.Config, registry *idempotency.Registry, q *queue.Queue, b *breaker.Breaker, startTime time.Time) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /readyz", makeReadyzHandler(cfg, q))
	mux.HandleFunc("POST /payments", makeSubmitPaymentHandler(cfg, registry, q))
	mux.HandleFunc("GET /payments/{id}", makeGetPaymentStatusHandler(cfg, registry, q))
	mux.HandleFunc("GET /metrics", handleMetrics(cfg, q, b, startTime))

	// Chain middleware: RequestID → AccessLog → Recover → mux
	return RequestID(AccessLog(Recover(mux)))
}

// handleHealthz always returns 200 OK with a trivial JSON body.
func handleHealthz(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// makeReadyzHandler returns the GET /readyz handler. The service is considered
// ready when the queue is not at full capacity (depth < capacity).
// Returns 503 when depth >= capacity, 200 otherwise.
func makeReadyzHandler(cfg *config.Config, q *queue.Queue) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		depth := q.Depth()
		if depth >= cfg.QueueCapacity {
			WriteJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
				"status":      "not_ready",
				"reason":      "queue_full",
				"queue_depth": depth,
			})
			return
		}
		WriteJSON(w, http.StatusOK, map[string]interface{}{
			"status":      "ready",
			"queue_depth": depth,
		})
	}
}

// handleMetrics returns the GET /metrics handler. It collects a point-in-time
// snapshot of all service metrics and returns it as JSON.
func handleMetrics(cfg *config.Config, q *queue.Queue, b *breaker.Breaker, startTime time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		circuitState := "disabled"
		if b != nil {
			circuitState = b.StateString()
		}
		snap := metrics.Global.Snapshot(q.Depth(), circuitState, startTime)
		WriteJSON(w, http.StatusOK, snap)
	}
}

// ---- request / response shapes ----

// submitRequest is the validated body for POST /payments.
type submitRequest struct {
	TransactionID string `json:"transaction_id"`
	CustomerID    string `json:"customer_id"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
}

// submitResponse is the 202 body returned on successful enqueue.
type submitResponse struct {
	TransactionID        string  `json:"transaction_id"`
	State                string  `json:"state"`
	Position             int     `json:"position"`
	EstimatedWaitSeconds float64 `json:"estimated_wait_seconds"`
	StatusURL            string  `json:"status_url"`
}

// validCurrencies is the set of accepted ISO 4217 currency codes.
var validCurrencies = map[string]bool{
	"IDR": true,
	"USD": true,
	"SGD": true,
}

// makeSubmitPaymentHandler returns the POST /payments handler closed over
// the shared dependencies.
func makeSubmitPaymentHandler(cfg *config.Config, reg *idempotency.Registry, q *queue.Queue) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req submitRequest
		if err := DecodeJSON(r, &req); err != nil {
			WriteError(w, http.StatusBadRequest, "validation_error", err.Error())
			return
		}

		// Field-level validation.
		var failingFields []string
		if req.TransactionID == "" {
			failingFields = append(failingFields, "transaction_id")
		}
		if req.CustomerID == "" {
			failingFields = append(failingFields, "customer_id")
		}
		if req.Amount <= 0 {
			failingFields = append(failingFields, "amount")
		}
		if !validCurrencies[req.Currency] {
			failingFields = append(failingFields, "currency")
		}
		if len(failingFields) > 0 {
			WriteErrorWithDetails(w, http.StatusBadRequest, "validation_error",
				"request validation failed", map[string]interface{}{
					"failing_fields": failingFields,
				})
			return
		}

		fp := idempotency.Fingerprint(req.TransactionID, req.CustomerID, req.Amount, req.Currency)
		rec := &idempotency.Record{
			TxnID:       req.TransactionID,
			CustomerID:  req.CustomerID,
			Amount:      req.Amount,
			Currency:    req.Currency,
			Fingerprint: fp,
			State:       idempotency.StateQueued,
			EnqueuedAt:  time.Now(),
			UpdatedAt:   time.Now(),
		}

		result, existing := reg.InsertIfAbsent(rec)
		switch result {
		case idempotency.InsertDuplicateInFlight:
			metrics.Global.DuplicatesInFlight.Add(1)
			WriteErrorWithDetails(w, http.StatusConflict, "duplicate_in_flight",
				"transaction is already queued or being processed",
				map[string]interface{}{
					"transaction_id": existing.TxnID,
					"current_state":  existing.State.String(),
					"status_url":     "/payments/" + existing.TxnID,
				})
			return

		case idempotency.InsertCachedTerminal:
			metrics.Global.DuplicatesCached.Add(1)
			w.Header().Set("X-Idempotent-Replay", "true")
			writeTerminalResponse(w, cfg, existing, q)
			return

		case idempotency.InsertFingerprintConflict:
			WriteErrorWithDetails(w, http.StatusUnprocessableEntity, "idempotency_key_conflict",
				"transaction_id reused with different payload",
				map[string]interface{}{
					"transaction_id": existing.TxnID,
				})
			return
		}

		// InsertOK — enqueue the job.
		job, err := q.Enqueue(rec.TxnID)
		if err != nil {
			// Rollback the registry entry so the slot is freed.
			reg.Rollback(rec.TxnID)
			metrics.Global.QueueFullRejected.Add(1)
			w.Header().Set("Retry-After", "1")
			WriteError(w, http.StatusServiceUnavailable, "queue_full",
				"service is at capacity, please retry")
			return
		}

		reg.UpdateSeq(rec.TxnID, job.Seq)

		position := q.Position(job.Seq)
		eta := calcETA(float64(position), cfg.RateRPS, cfg.WorkerConcurrency)

		WriteJSON(w, http.StatusAccepted, submitResponse{
			TransactionID:        rec.TxnID,
			State:                "queued",
			Position:             position,
			EstimatedWaitSeconds: eta,
			StatusURL:            "/payments/" + rec.TxnID,
		})
	}
}

// makeGetPaymentStatusHandler returns the GET /payments/{id} handler.
func makeGetPaymentStatusHandler(cfg *config.Config, reg *idempotency.Registry, q *queue.Queue) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		rec := reg.Get(id)
		if rec == nil {
			WriteError(w, http.StatusNotFound, "not_found",
				"transaction not found or has expired")
			return
		}

		switch rec.State {
		case idempotency.StateQueued:
			position := q.Position(rec.Seq)
			eta := calcETA(float64(position), cfg.RateRPS, cfg.WorkerConcurrency)
			WriteJSON(w, http.StatusOK, map[string]interface{}{
				"transaction_id":         rec.TxnID,
				"state":                  "queued",
				"position":               position,
				"estimated_wait_seconds": eta,
				"enqueued_at":            rec.EnqueuedAt.UTC().Format(time.RFC3339),
			})

		case idempotency.StateProcessing:
			WriteJSON(w, http.StatusOK, map[string]interface{}{
				"transaction_id": rec.TxnID,
				"state":          "processing",
				"started_at":     rec.StartedAt.UTC().Format(time.RFC3339),
			})

		case idempotency.StateCompleted:
			res := rec.Result
			WriteJSON(w, http.StatusOK, map[string]interface{}{
				"transaction_id": rec.TxnID,
				"state":          "completed",
				"result": map[string]interface{}{
					"status":         res.Status,
					"psp_reference":  res.PSPReference,
					"decline_reason": res.DeclineReason,
					"completed_at":   res.CompletedAt.UTC().Format(time.RFC3339),
				},
			})

		case idempotency.StateFailed:
			res := rec.Result
			WriteJSON(w, http.StatusOK, map[string]interface{}{
				"transaction_id": rec.TxnID,
				"state":          "failed",
				"error": map[string]string{
					"category": res.ErrorCategory,
					"message":  res.Status,
				},
				"failed_at": res.CompletedAt.UTC().Format(time.RFC3339),
			})
		}
	}
}

// writeTerminalResponse writes the same JSON body as GET /payments/{id} for a
// terminal record. Used by the InsertCachedTerminal replay path in POST /payments.
func writeTerminalResponse(w http.ResponseWriter, cfg *config.Config, rec *idempotency.Record, q *queue.Queue) {
	switch rec.State {
	case idempotency.StateCompleted:
		res := rec.Result
		WriteJSON(w, http.StatusOK, map[string]interface{}{
			"transaction_id": rec.TxnID,
			"state":          "completed",
			"result": map[string]interface{}{
				"status":         res.Status,
				"psp_reference":  res.PSPReference,
				"decline_reason": res.DeclineReason,
				"completed_at":   res.CompletedAt.UTC().Format(time.RFC3339),
			},
		})

	case idempotency.StateFailed:
		res := rec.Result
		WriteJSON(w, http.StatusOK, map[string]interface{}{
			"transaction_id": rec.TxnID,
			"state":          "failed",
			"error": map[string]string{
				"category": res.ErrorCategory,
				"message":  res.Status,
			},
			"failed_at": res.CompletedAt.UTC().Format(time.RFC3339),
		})

	default:
		// Should not happen — only called for terminal states.
		WriteError(w, http.StatusInternalServerError, "internal_error",
			"unexpected non-terminal state in replay path")
	}
}

// calcETA estimates the wait in seconds for a job at the given position.
// Formula: position/rate_rps + 0.3*(position/worker_concurrency)
func calcETA(position, rateRPS float64, workerConcurrency int) float64 {
	if rateRPS <= 0 || workerConcurrency <= 0 {
		return 0
	}
	return position/rateRPS + 0.3*(position/float64(workerConcurrency))
}
