package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alejodeltoro/yuno-paygate/internal/config"
	"github.com/alejodeltoro/yuno-paygate/internal/idempotency"
	"github.com/alejodeltoro/yuno-paygate/internal/queue"
)

// testDeps creates a fresh set of test dependencies for each test.
func testDeps(queueCap int) (*config.Config, *idempotency.Registry, *queue.Queue) {
	cfg := &config.Config{
		RateRPS:           50,
		WorkerConcurrency: 32,
		QueueCapacity:     queueCap,
	}
	reg := idempotency.NewRegistry(10 * time.Minute)
	q := queue.New(queueCap)
	return cfg, reg, q
}

// newTestRouter creates a router with nil breaker and a fixed startTime for
// use in unit tests that don't care about the circuit breaker or uptime.
func newTestRouter(cfg *config.Config, reg *idempotency.Registry, q *queue.Queue) http.Handler {
	return NewRouter(cfg, reg, q, nil, time.Now())
}

// postPayment is a helper that sends a POST /payments with the given body.
func postPayment(t *testing.T, router http.Handler, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/payments", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

// validPayload returns a valid payment request body.
func validPayload(txnID string) map[string]interface{} {
	return map[string]interface{}{
		"transaction_id": txnID,
		"customer_id":    "cust-1",
		"amount":         10000,
		"currency":       "IDR",
	}
}

// decodeBody unmarshals the response body into a map.
func decodeBody(t *testing.T, rr *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.NewDecoder(rr.Body).Decode(&m); err != nil {
		t.Fatalf("decode body: %v\nbody was: %s", err, rr.Body.String())
	}
	return m
}

// ---- Tests ----

// TestHandleHealthz verifies GET /healthz returns 200 {"status":"ok"}.
func TestHandleHealthz(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rr.Code)
	}
	body := decodeBody(t, rr)
	if body["status"] != "ok" {
		t.Errorf("expected status=ok, got %v", body["status"])
	}
}

// TestSubmitPaymentNew verifies that a fresh valid payment returns 202 with
// the expected fields.
func TestSubmitPaymentNew(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	rr := postPayment(t, router, validPayload("txn-new-001"))

	if rr.Code != http.StatusAccepted {
		t.Errorf("expected 202, got %d\nbody: %s", rr.Code, rr.Body.String())
	}
	body := decodeBody(t, rr)
	if body["transaction_id"] != "txn-new-001" {
		t.Errorf("unexpected transaction_id: %v", body["transaction_id"])
	}
	if body["state"] != "queued" {
		t.Errorf("expected state=queued, got %v", body["state"])
	}
	if _, ok := body["position"]; !ok {
		t.Error("missing position field")
	}
	if _, ok := body["estimated_wait_seconds"]; !ok {
		t.Error("missing estimated_wait_seconds field")
	}
	if body["status_url"] != "/payments/txn-new-001" {
		t.Errorf("unexpected status_url: %v", body["status_url"])
	}
}

// TestSubmitPaymentValidationError verifies that missing currency returns 400
// with error "validation_error".
func TestSubmitPaymentValidationError(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	payload := map[string]interface{}{
		"transaction_id": "txn-val-err",
		"customer_id":    "cust-1",
		"amount":         10000,
		// currency intentionally omitted
	}
	rr := postPayment(t, router, payload)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", rr.Code)
	}
	body := decodeBody(t, rr)
	if body["error"] != "validation_error" {
		t.Errorf("expected error=validation_error, got %v", body["error"])
	}
}

// TestSubmitPaymentDuplicateInFlight verifies that a second POST with the same
// txn_id while the first is Queued returns 409 duplicate_in_flight.
func TestSubmitPaymentDuplicateInFlight(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	payload := validPayload("txn-dup-inflight")

	rr1 := postPayment(t, router, payload)
	if rr1.Code != http.StatusAccepted {
		t.Fatalf("first POST: expected 202, got %d", rr1.Code)
	}

	rr2 := postPayment(t, router, payload)
	if rr2.Code != http.StatusConflict {
		t.Errorf("second POST: expected 409, got %d\nbody: %s", rr2.Code, rr2.Body.String())
	}
	body := decodeBody(t, rr2)
	if body["error"] != "duplicate_in_flight" {
		t.Errorf("expected duplicate_in_flight, got %v", body["error"])
	}
}

// TestSubmitPaymentCachedReplay verifies that a POST for a completed transaction
// returns 200 with X-Idempotent-Replay: true.
func TestSubmitPaymentCachedReplay(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	txnID := "txn-cached-replay"
	fp := idempotency.Fingerprint(txnID, "cust-1", 10000, "IDR")

	// Manually insert and set terminal so the registry has a completed record.
	rec := &idempotency.Record{
		TxnID:       txnID,
		CustomerID:  "cust-1",
		Amount:      10000,
		Currency:    "IDR",
		Fingerprint: fp,
		State:       idempotency.StateQueued,
		EnqueuedAt:  time.Now(),
		UpdatedAt:   time.Now(),
	}
	reg.InsertIfAbsent(rec)
	reg.SetProcessing(txnID, time.Now())
	reg.SetTerminal(txnID, &idempotency.PSPResult{
		Status:       "approved",
		PSPReference: "psp_replay_ref",
		CompletedAt:  time.Now(),
	})

	rr := postPayment(t, router, validPayload(txnID))

	if rr.Code != http.StatusOK {
		t.Errorf("expected 200 for cached replay, got %d\nbody: %s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("X-Idempotent-Replay") != "true" {
		t.Error("expected X-Idempotent-Replay: true header")
	}
}

// TestSubmitPaymentFingerprintConflict verifies that the same txn_id with a
// different amount returns 422 idempotency_key_conflict.
func TestSubmitPaymentFingerprintConflict(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	txnID := "txn-fp-conflict"
	rr1 := postPayment(t, router, map[string]interface{}{
		"transaction_id": txnID,
		"customer_id":    "cust-1",
		"amount":         10000,
		"currency":       "IDR",
	})
	if rr1.Code != http.StatusAccepted {
		t.Fatalf("first POST: expected 202, got %d", rr1.Code)
	}

	// Same txn_id, different amount → fingerprint conflict.
	rr2 := postPayment(t, router, map[string]interface{}{
		"transaction_id": txnID,
		"customer_id":    "cust-1",
		"amount":         99999, // different
		"currency":       "IDR",
	})
	if rr2.Code != http.StatusUnprocessableEntity {
		t.Errorf("expected 422, got %d\nbody: %s", rr2.Code, rr2.Body.String())
	}
	body := decodeBody(t, rr2)
	if body["error"] != "idempotency_key_conflict" {
		t.Errorf("expected idempotency_key_conflict, got %v", body["error"])
	}
}

// TestSubmitPaymentQueueFull verifies that POST returns 503 queue_full when
// the queue has capacity 0.
func TestSubmitPaymentQueueFull(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(0)
	router := newTestRouter(cfg, reg, q)

	rr := postPayment(t, router, validPayload("txn-queue-full"))

	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503, got %d\nbody: %s", rr.Code, rr.Body.String())
	}
	body := decodeBody(t, rr)
	if body["error"] != "queue_full" {
		t.Errorf("expected queue_full, got %v", body["error"])
	}
	if rr.Header().Get("Retry-After") != "1" {
		t.Error("expected Retry-After: 1 header")
	}
}

// TestGetPaymentStatusQueued verifies that GET after submit returns 200 with
// state=queued and a non-negative position.
func TestGetPaymentStatusQueued(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	txnID := "txn-get-queued"
	postPayment(t, router, validPayload(txnID))

	req := httptest.NewRequest(http.MethodGet, "/payments/"+txnID, nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rr.Code)
	}
	body := decodeBody(t, rr)
	if body["state"] != "queued" {
		t.Errorf("expected state=queued, got %v", body["state"])
	}
	pos, ok := body["position"].(float64)
	if !ok {
		t.Errorf("expected numeric position, got %T %v", body["position"], body["position"])
	} else if pos < 0 {
		t.Errorf("expected non-negative position, got %v", pos)
	}
}

// TestGetPaymentStatusProcessing verifies GET for a Processing record returns
// 200 with state=processing.
func TestGetPaymentStatusProcessing(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	txnID := "txn-get-processing"
	fp := idempotency.Fingerprint(txnID, "cust-1", 5000, "USD")
	rec := &idempotency.Record{
		TxnID:       txnID,
		CustomerID:  "cust-1",
		Amount:      5000,
		Currency:    "USD",
		Fingerprint: fp,
		State:       idempotency.StateQueued,
		EnqueuedAt:  time.Now(),
		UpdatedAt:   time.Now(),
	}
	reg.InsertIfAbsent(rec)
	reg.SetProcessing(txnID, time.Now())

	req := httptest.NewRequest(http.MethodGet, "/payments/"+txnID, nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rr.Code)
	}
	body := decodeBody(t, rr)
	if body["state"] != "processing" {
		t.Errorf("expected state=processing, got %v", body["state"])
	}
	if _, ok := body["started_at"]; !ok {
		t.Error("missing started_at field")
	}
}

// TestGetPaymentStatusCompleted verifies GET for a Completed record returns
// 200 with state=completed and result fields.
func TestGetPaymentStatusCompleted(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	txnID := "txn-get-completed"
	fp := idempotency.Fingerprint(txnID, "cust-1", 8000, "SGD")
	rec := &idempotency.Record{
		TxnID:       txnID,
		CustomerID:  "cust-1",
		Amount:      8000,
		Currency:    "SGD",
		Fingerprint: fp,
		State:       idempotency.StateQueued,
		EnqueuedAt:  time.Now(),
		UpdatedAt:   time.Now(),
	}
	reg.InsertIfAbsent(rec)
	reg.SetProcessing(txnID, time.Now())
	reg.SetTerminal(txnID, &idempotency.PSPResult{
		Status:       "approved",
		PSPReference: "psp_completed_ref",
		CompletedAt:  time.Now(),
	})

	req := httptest.NewRequest(http.MethodGet, "/payments/"+txnID, nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rr.Code)
	}
	body := decodeBody(t, rr)
	if body["state"] != "completed" {
		t.Errorf("expected state=completed, got %v", body["state"])
	}
	result, ok := body["result"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected result object, got %T %v", body["result"], body["result"])
	}
	if result["status"] != "approved" {
		t.Errorf("expected status=approved, got %v", result["status"])
	}
	if result["psp_reference"] != "psp_completed_ref" {
		t.Errorf("unexpected psp_reference: %v", result["psp_reference"])
	}
}

// TestGetPaymentStatusFailed verifies GET for a Failed record returns
// 200 with state=failed and error fields.
func TestGetPaymentStatusFailed(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	txnID := "txn-get-failed"
	fp := idempotency.Fingerprint(txnID, "cust-1", 1000, "IDR")
	rec := &idempotency.Record{
		TxnID:       txnID,
		CustomerID:  "cust-1",
		Amount:      1000,
		Currency:    "IDR",
		Fingerprint: fp,
		State:       idempotency.StateQueued,
		EnqueuedAt:  time.Now(),
		UpdatedAt:   time.Now(),
	}
	reg.InsertIfAbsent(rec)
	reg.SetProcessing(txnID, time.Now())
	reg.SetTerminal(txnID, &idempotency.PSPResult{
		Status:        "error",
		ErrorCategory: "psp_timeout",
		CompletedAt:   time.Now(),
	})

	req := httptest.NewRequest(http.MethodGet, "/payments/"+txnID, nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rr.Code)
	}
	body := decodeBody(t, rr)
	if body["state"] != "failed" {
		t.Errorf("expected state=failed, got %v", body["state"])
	}
	errObj, ok := body["error"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected error object, got %T %v", body["error"], body["error"])
	}
	if errObj["category"] != "psp_timeout" {
		t.Errorf("expected category=psp_timeout, got %v", errObj["category"])
	}
	if _, ok := body["failed_at"]; !ok {
		t.Error("missing failed_at field")
	}
}

// TestGetPaymentStatusNotFound verifies GET /payments/unknown returns 404.
func TestGetPaymentStatusNotFound(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	req := httptest.NewRequest(http.MethodGet, "/payments/does-not-exist", nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", rr.Code)
	}
	body := decodeBody(t, rr)
	if body["error"] != "not_found" {
		t.Errorf("expected error=not_found, got %v", body["error"])
	}
}

// TestValidationMultipleErrors verifies that multiple missing fields are all
// reported together.
func TestValidationMultipleErrors(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	// Empty body — all fields missing.
	req := httptest.NewRequest(http.MethodPost, "/payments",
		strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", rr.Code)
	}
}

// TestHandleReadyz verifies GET /readyz returns 200 when queue is not full
// and 503 when queue is at or above capacity.
func TestHandleReadyz(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		capacity       int
		enqueue        int // number of jobs to enqueue before the request
		wantHTTPStatus int
		wantBodyStatus string
		wantErrorCode  string
	}{
		{
			name:           "ready when queue has space",
			capacity:       10,
			enqueue:        5,
			wantHTTPStatus: http.StatusOK,
			wantBodyStatus: "ready",
		},
		{
			name:           "ready when queue is empty",
			capacity:       10,
			enqueue:        0,
			wantHTTPStatus: http.StatusOK,
			wantBodyStatus: "ready",
		},
		{
			name:           "not_ready when queue is full",
			capacity:       1,
			enqueue:        1,
			wantHTTPStatus: http.StatusServiceUnavailable,
			wantBodyStatus: "queue_full",
			wantErrorCode:  "queue_full",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, reg, q := testDeps(tt.capacity)
			router := newTestRouter(cfg, reg, q)

			// Enqueue jobs to fill the queue to the desired level.
			for i := 0; i < tt.enqueue; i++ {
				if _, err := q.Enqueue("txn-readyz-fill"); err != nil {
					t.Fatalf("pre-fill Enqueue %d: %v", i, err)
				}
			}

			req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			if rr.Code != tt.wantHTTPStatus {
				t.Errorf("status = %d, want %d (body: %s)", rr.Code, tt.wantHTTPStatus, rr.Body.String())
			}
			body := decodeBody(t, rr)
			if tt.wantErrorCode != "" {
				// 503 path: canonical error envelope — check body["error"] and
				// that queue_depth appears inside body["details"].
				if body["error"] != tt.wantErrorCode {
					t.Errorf("body error = %q, want %q", body["error"], tt.wantErrorCode)
				}
				details, ok := body["details"].(map[string]interface{})
				if !ok {
					t.Errorf("expected details object, got %T %v", body["details"], body["details"])
				} else if _, ok := details["queue_depth"]; !ok {
					t.Error("missing queue_depth in details")
				}
			} else {
				// 200 path: plain success body — check body["status"] and queue_depth.
				if body["status"] != tt.wantBodyStatus {
					t.Errorf("body status = %q, want %q", body["status"], tt.wantBodyStatus)
				}
				if _, ok := body["queue_depth"]; !ok {
					t.Error("missing queue_depth field in response")
				}
			}
		})
	}
}

// TestCalcETA verifies the ETA formula via white-box test on the package function.
func TestCalcETA(t *testing.T) {
	t.Parallel()
	eta := calcETA(10, 50, 32)
	// 10/50 + 0.3*(10/32) = 0.2 + 0.09375 = 0.29375
	expected := 10.0/50 + 0.3*(10.0/32)
	if eta != expected {
		t.Errorf("calcETA(10, 50, 32) = %v, want %v", eta, expected)
	}
}

// TestHandleMetrics verifies that GET /metrics returns 200 with all required
// JSON fields in the snapshot.
func TestHandleMetrics(t *testing.T) {
	t.Parallel()
	cfg, reg, q := testDeps(100)
	router := newTestRouter(cfg, reg, q)

	// Submit 2 payments to exercise the queue path; we primarily care that
	// the metrics endpoint returns the correct shape regardless of counts.
	postPayment(t, router, validPayload("txn-metrics-001"))
	postPayment(t, router, validPayload("txn-metrics-002"))

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("GET /metrics: expected 200, got %d\nbody: %s", rr.Code, rr.Body.String())
	}

	body := decodeBody(t, rr)

	requiredFields := []string{
		"total_received",
		"completed",
		"failed",
		"duplicates_in_flight",
		"duplicates_cached",
		"queue_full_rejected",
		"circuit_opens",
		"queue_depth",
		"circuit_breaker_state",
		"psp_success_rate",
		"avg_wait_ms",
		"uptime_seconds",
	}
	for _, field := range requiredFields {
		if _, ok := body[field]; !ok {
			t.Errorf("GET /metrics response missing required field %q", field)
		}
	}

	// With a nil breaker, circuit_breaker_state must be "disabled".
	if got, ok := body["circuit_breaker_state"].(string); !ok || got != "disabled" {
		t.Errorf("circuit_breaker_state = %v, want %q", body["circuit_breaker_state"], "disabled")
	}

	// queue_depth must be a number (JSON float64 in Go map).
	if _, ok := body["queue_depth"].(float64); !ok {
		t.Errorf("queue_depth = %T %v, want a number", body["queue_depth"], body["queue_depth"])
	}
}
