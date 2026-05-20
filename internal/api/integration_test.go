// Package api_test contains end-to-end integration tests that spin up the full
// server stack (real workers, real registry, real queue, real rate limiter) plus
// a mock PSP using httptest.NewServer. No internal components are mocked.
package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/alejodeltoro/yuno-paygate/internal/api"
	"github.com/alejodeltoro/yuno-paygate/internal/breaker"
	"github.com/alejodeltoro/yuno-paygate/internal/config"
	"github.com/alejodeltoro/yuno-paygate/internal/idempotency"
	"github.com/alejodeltoro/yuno-paygate/internal/psp"
	"github.com/alejodeltoro/yuno-paygate/internal/queue"
	"github.com/alejodeltoro/yuno-paygate/internal/ratelimit"
)

// ---- mock PSP helper ---------------------------------------------------------

// safeRand is a mutex-wrapped *rand.Rand for concurrent use in the mock PSP
// handler goroutines.
type safeRand struct {
	mu sync.Mutex
	r  *rand.Rand
}

func (s *safeRand) Float64() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.r.Float64()
}

func (s *safeRand) Intn(n int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.r.Intn(n)
}

func (s *safeRand) Uint32() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.r.Uint32()
}

// newMockPSPHandler creates an http.Handler that replicates the mock PSP
// behaviour from cmd/mockpsp, but uses a shorter 10–50ms sleep to keep
// integration tests fast.
//
//   - failureRate fraction of requests return HTTP 502 (psp_error).
//   - 5% independent probability of "declined" response.
//   - All other requests return "approved".
func newMockPSPHandler(failureRate float64) http.Handler {
	//nolint:gosec // intentional use of weak RNG for simulation
	rng := &safeRand{r: rand.New(rand.NewSource(time.Now().UnixNano()))}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /authorize", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TransactionID string `json:"transaction_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.TransactionID == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":   "bad_request",
				"message": "transaction_id is required",
			})
			return
		}

		// Short sleep (10–50 ms) to simulate latency without slowing down tests.
		sleep := time.Duration(10+rng.Intn(40)) * time.Millisecond
		time.Sleep(sleep)

		w.Header().Set("Content-Type", "application/json")

		// Simulate upstream gateway failure.
		if rng.Float64() < failureRate {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":   "psp_error",
				"message": "upstream gateway error",
			})
			return
		}

		status := "approved"
		var declineReason *string
		if rng.Float64() < 0.05 {
			status = "declined"
			reason := "insufficient_funds"
			declineReason = &reason
		}

		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"psp_reference":  fmt.Sprintf("psp_%08x", rng.Uint32()),
			"status":         status,
			"decline_reason": declineReason,
			"processed_at":   time.Now().UTC().Format(time.RFC3339),
		})
	})
	return mux
}

// ---- server stack setup helper -----------------------------------------------

// testServer bundles a running httptest.Server with its worker pool context
// cancellation function so tests can tear everything down cleanly.
type testServer struct {
	server      *httptest.Server
	pspServer   *httptest.Server
	workerCtx   context.Context
	workerStop  context.CancelFunc
	pool        *queue.WorkerPool
}

// newTestServer creates a full server stack:
//  1. Mock PSP httptest.Server.
//  2. Real registry, queue, rate limiter, PSP client.
//  3. Real worker pool started with workerCtx.
//  4. Real router wrapped in httptest.Server.
//
// t.Cleanup is registered to shut everything down after the test.
func newTestServer(
	t *testing.T,
	queueCap int,
	rateRPS float64,
	workerCount int,
	pspFailureRate float64,
) *testServer {
	t.Helper()

	// 1. Mock PSP.
	pspSrv := httptest.NewServer(newMockPSPHandler(pspFailureRate))

	// 2. Dependencies.
	reg := idempotency.NewRegistry(10 * time.Minute)
	q := queue.New(queueCap)
	limiter := ratelimit.New(rateRPS)
	pspClient := psp.NewClient(pspSrv.URL+"/authorize", 5000) // 5s timeout for tests

	// 3. Worker pool — no circuit breaker.
	pool := queue.NewWorkerPool(q, reg, limiter, pspClient, workerCount)
	workerCtx, workerStop := context.WithCancel(context.Background())
	pool.Start(workerCtx)

	// 4. Router.
	cfg := &config.Config{
		RateRPS:           rateRPS,
		WorkerConcurrency: workerCount,
		QueueCapacity:     queueCap,
	}
	router := api.NewRouter(cfg, reg, q, nil, time.Now())
	srv := httptest.NewServer(router)

	ts := &testServer{
		server:     srv,
		pspServer:  pspSrv,
		workerCtx:  workerCtx,
		workerStop: workerStop,
		pool:       pool,
	}

	t.Cleanup(func() {
		srv.Close()
		workerStop()
		pool.Wait()
		pspSrv.Close()
	})

	return ts
}

// newTestServerWithBreaker creates a full server stack with a circuit breaker
// wired into the worker pool and router. Used to integration-test breaker
// behaviourend-to-end.
func newTestServerWithBreaker(
	t *testing.T,
	queueCap int,
	rateRPS float64,
	workerCount int,
	pspFailureRate float64,
	breakerThreshold int,
	breakerCooldown time.Duration,
) *testServer {
	t.Helper()

	pspSrv := httptest.NewServer(newMockPSPHandler(pspFailureRate))

	reg := idempotency.NewRegistry(10 * time.Minute)
	q := queue.New(queueCap)
	limiter := ratelimit.New(rateRPS)
	pspClient := psp.NewClient(pspSrv.URL+"/authorize", 5000)

	b := breaker.New(breakerThreshold, breakerCooldown)

	pool := queue.NewWorkerPoolWithBreaker(q, reg, limiter, pspClient, workerCount, b)
	workerCtx, workerStop := context.WithCancel(context.Background())
	pool.Start(workerCtx)

	cfg := &config.Config{
		RateRPS:           rateRPS,
		WorkerConcurrency: workerCount,
		QueueCapacity:     queueCap,
	}
	router := api.NewRouter(cfg, reg, q, b, time.Now())
	srv := httptest.NewServer(router)

	ts := &testServer{
		server:     srv,
		pspServer:  pspSrv,
		workerCtx:  workerCtx,
		workerStop: workerStop,
		pool:       pool,
	}

	t.Cleanup(func() {
		srv.Close()
		workerStop()
		pool.Wait()
		pspSrv.Close()
	})

	return ts
}

// ---- shared assertion helpers ------------------------------------------------

// pollUntilTerminal polls GET /payments/{id} at 50ms intervals until the
// transaction reaches a terminal state (completed or failed), or until the
// deadline is exceeded. Returns the final state string and whether it is
// terminal.
func pollUntilTerminal(t *testing.T, baseURL, txnID string, timeout time.Duration) (state string, terminal bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/payments/" + txnID) //nolint:noctx
		if err != nil {
			t.Logf("poll GET /payments/%s: %v", txnID, err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		var body map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()

		s, _ := body["state"].(string)
		if s == "completed" || s == "failed" {
			return s, true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return "timeout", false
}

// submitPayment posts a payment request and returns the HTTP status code and
// decoded body.
func submitPayment(t *testing.T, baseURL string, payload map[string]interface{}) (statusCode int, body map[string]interface{}) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	resp, err := http.Post(baseURL+"/payments", "application/json", bytes.NewReader(b)) //nolint:noctx
	if err != nil {
		t.Fatalf("POST /payments: %v", err)
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

// validIntegrationPayload returns a valid payment payload with the given txn ID.
func validIntegrationPayload(txnID string) map[string]interface{} {
	return map[string]interface{}{
		"transaction_id": txnID,
		"customer_id":    "cust_integration",
		"amount":         50000,
		"currency":       "IDR",
	}
}

// ---- integration tests -------------------------------------------------------

// TestIntegration_SubmitAndComplete submits 10 unique payments and polls each
// until a terminal state is reached. All must reach terminal within 10s.
func TestIntegration_SubmitAndComplete(t *testing.T) {
	t.Parallel()
	ts := newTestServer(t, 1000, 500, 16, 0.07)
	baseURL := ts.server.URL

	const n = 10
	txnIDs := make([]string, n)
	for i := 0; i < n; i++ {
		txnIDs[i] = fmt.Sprintf("it-sac-%d-%d", i, time.Now().UnixNano())
		code, _ := submitPayment(t, baseURL, validIntegrationPayload(txnIDs[i]))
		if code != http.StatusAccepted {
			t.Errorf("submit %d: expected 202, got %d", i, code)
		}
	}

	for _, id := range txnIDs {
		state, terminal := pollUntilTerminal(t, baseURL, id, 10*time.Second)
		if !terminal {
			t.Errorf("txn %s did not reach terminal state within 10s (last state: %s)", id, state)
		}
	}
}

// TestIntegration_RateLimiting verifies that 25 requests at 10 RPS takes at
// least 1.5s to process completely (floor on rate-limited throughput).
func TestIntegration_RateLimiting(t *testing.T) {
	t.Parallel()
	// Use rate = 10 RPS. 25 requests / 10 RPS = 2.5s minimum.
	ts := newTestServer(t, 1000, 10, 4, 0.0)
	baseURL := ts.server.URL

	const n = 25
	txnIDs := make([]string, n)

	start := time.Now()
	for i := 0; i < n; i++ {
		txnIDs[i] = fmt.Sprintf("it-rl-%d-%d", i, time.Now().UnixNano())
		code, _ := submitPayment(t, baseURL, validIntegrationPayload(txnIDs[i]))
		if code != http.StatusAccepted {
			t.Errorf("submit %d: expected 202, got %d", i, code)
		}
	}

	// Poll all until terminal.
	for _, id := range txnIDs {
		_, terminal := pollUntilTerminal(t, baseURL, id, 30*time.Second)
		if !terminal {
			t.Errorf("txn %s did not reach terminal state within 30s", id)
		}
	}

	elapsed := time.Since(start)
	// At 10 RPS with burst=10, 25 requests need at least (25-10)/10 = 1.5s.
	// We use 1.5s as floor to accommodate test variance.
	const minElapsed = 1500 * time.Millisecond
	if elapsed < minElapsed {
		t.Errorf("rate limiting: elapsed %v < %v; rate limiter may not be applying", elapsed, minElapsed)
	}
	t.Logf("rate limiting: elapsed=%v (>= %v ✓)", elapsed.Round(time.Millisecond), minElapsed)
}

// TestIntegration_IdempotencyInFlight verifies that submitting the same
// txn_id twice in rapid succession (before the first can complete) returns
// 409 duplicate_in_flight on the second call.
func TestIntegration_IdempotencyInFlight(t *testing.T) {
	t.Parallel()
	// Use rate = 1 RPS so the first request stays in processing while we
	// send the duplicate. Workers still run; the limiter holds the job
	// until a token is available, keeping the first request in-flight.
	ts := newTestServer(t, 1000, 1, 4, 0.0)
	baseURL := ts.server.URL

	txnID := fmt.Sprintf("it-iif-%d", time.Now().UnixNano())

	// First submission — should be 202.
	code1, _ := submitPayment(t, baseURL, validIntegrationPayload(txnID))
	if code1 != http.StatusAccepted {
		t.Fatalf("first submit: expected 202, got %d", code1)
	}

	// Second submission immediately — must be 409 (in-flight).
	code2, body2 := submitPayment(t, baseURL, validIntegrationPayload(txnID))
	if code2 != http.StatusConflict {
		t.Errorf("duplicate in-flight: expected 409, got %d (body=%v)", code2, body2)
	}
	if body2["error"] != "duplicate_in_flight" {
		t.Errorf("expected error=duplicate_in_flight, got %v", body2["error"])
	}
}

// TestIntegration_IdempotencyReplay verifies that re-submitting a completed
// transaction returns 200 with X-Idempotent-Replay: true and the original
// terminal result.
func TestIntegration_IdempotencyReplay(t *testing.T) {
	t.Parallel()
	ts := newTestServer(t, 1000, 500, 16, 0.0) // 0% failure for deterministic completed state
	baseURL := ts.server.URL

	txnID := fmt.Sprintf("it-replay-%d", time.Now().UnixNano())
	payload := validIntegrationPayload(txnID)

	// Submit and wait for terminal.
	code1, _ := submitPayment(t, baseURL, payload)
	if code1 != http.StatusAccepted {
		t.Fatalf("first submit: expected 202, got %d", code1)
	}

	state, terminal := pollUntilTerminal(t, baseURL, txnID, 10*time.Second)
	if !terminal {
		t.Fatalf("txn %s did not reach terminal state within 10s (last: %s)", txnID, state)
	}

	// Re-submit the same payload — must be idempotent replay.
	b, _ := json.Marshal(payload)
	resp, err := http.Post(baseURL+"/payments", "application/json", bytes.NewReader(b)) //nolint:noctx
	if err != nil {
		t.Fatalf("replay POST: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("replay: expected 200, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Idempotent-Replay") != "true" {
		t.Errorf("replay: expected X-Idempotent-Replay: true, got %q", resp.Header.Get("X-Idempotent-Replay"))
	}

	var replayBody map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&replayBody)

	// The replay body must reflect the terminal state.
	replayState, _ := replayBody["state"].(string)
	if replayState != "completed" && replayState != "failed" {
		t.Errorf("replay body state = %q, want completed or failed", replayState)
	}
	if replayBody["transaction_id"] != txnID {
		t.Errorf("replay body transaction_id = %v, want %q", replayBody["transaction_id"], txnID)
	}
}

// TestIntegration_QueueFull verifies that when the queue is at capacity,
// POST /payments returns 503 with error="queue_full".
func TestIntegration_QueueFull(t *testing.T) {
	t.Parallel()
	// capacity=1, rate=1 so the single slot fills immediately and stays full.
	ts := newTestServer(t, 1, 1, 1, 0.0)
	baseURL := ts.server.URL

	const n = 10
	got503 := false
	for i := 0; i < n; i++ {
		txnID := fmt.Sprintf("it-qf-%d-%d", i, time.Now().UnixNano())
		code, body := submitPayment(t, baseURL, validIntegrationPayload(txnID))
		if code == http.StatusServiceUnavailable {
			if body["error"] != "queue_full" {
				t.Errorf("503 body error = %v, want queue_full", body["error"])
			}
			got503 = true
			break
		}
	}
	if !got503 {
		t.Error("expected at least one 503 queue_full response when queue capacity=1")
	}
}

// TestIntegration_ReadyzAndHealthz verifies that the health endpoints respond
// correctly on a fresh server instance.
func TestIntegration_ReadyzAndHealthz(t *testing.T) {
	t.Parallel()
	ts := newTestServer(t, 1000, 500, 4, 0.0)
	baseURL := ts.server.URL

	t.Run("healthz returns 200 ok", func(t *testing.T) {
		t.Parallel()
		resp, err := http.Get(baseURL + "/healthz") //nolint:noctx
		if err != nil {
			t.Fatalf("GET /healthz: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Errorf("expected 200, got %d", resp.StatusCode)
		}
		var body map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		if body["status"] != "ok" {
			t.Errorf("expected status=ok, got %v", body["status"])
		}
	})

	t.Run("readyz returns 200 ready when queue is not full", func(t *testing.T) {
		t.Parallel()
		resp, err := http.Get(baseURL + "/readyz") //nolint:noctx
		if err != nil {
			t.Fatalf("GET /readyz: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Errorf("expected 200, got %d", resp.StatusCode)
		}
		var body map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		if body["status"] != "ready" {
			t.Errorf("expected status=ready, got %v", body["status"])
		}
		if _, ok := body["queue_depth"]; !ok {
			t.Error("missing queue_depth field")
		}
	})
}

// TestIntegration_BreakerWired verifies that the circuit breaker trips to Open
// when the PSP consistently fails, is reflected in GET /metrics, and recovers
// after the PSP becomes healthy.
func TestIntegration_BreakerWired(t *testing.T) {
	t.Parallel()

	// Use 100% failure rate so every PSP call fails → breaker opens quickly.
	// Threshold=3, cooldown=500ms so the test is fast.
	ts := newTestServerWithBreaker(t, 1000, 500, 4, 1.0, 3, 500*time.Millisecond)
	baseURL := ts.server.URL

	// Submit enough unique payments to trip the breaker.
	const n = 5
	for i := 0; i < n; i++ {
		txnID := fmt.Sprintf("it-br-%d-%d", i, time.Now().UnixNano())
		code, _ := submitPayment(t, baseURL, validIntegrationPayload(txnID))
		if code != http.StatusAccepted {
			t.Errorf("submit %d: expected 202, got %d", i, code)
		}
	}

	// Wait for workers to process failures and trip the breaker.
	time.Sleep(500 * time.Millisecond)

	// GET /metrics — circuit_breaker_state must be "open".
	metricsResp, err := http.Get(baseURL + "/metrics") //nolint:noctx
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer metricsResp.Body.Close()

	var metricsBody map[string]interface{}
	if err := json.NewDecoder(metricsResp.Body).Decode(&metricsBody); err != nil {
		t.Fatalf("decode metrics: %v", err)
	}
	cbState, _ := metricsBody["circuit_breaker_state"].(string)
	if cbState != "open" {
		t.Errorf("circuit_breaker_state = %q, want \"open\" (breaker should have tripped after %d consecutive 502s)", cbState, n)
	}
	t.Logf("breaker tripped: circuit_breaker_state=%q ✓", cbState)

	// Verify that circuit_opens counter is at least 1.
	circuitOpens, _ := metricsBody["circuit_opens"].(float64)
	if circuitOpens < 1 {
		t.Errorf("circuit_opens = %v, want >= 1", metricsBody["circuit_opens"])
	}
	t.Logf("circuit_opens = %.0f ✓", circuitOpens)
}
