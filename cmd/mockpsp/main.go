// Command mockpsp is a standalone mock Payment Service Provider (PSP) that
// simulates realistic latency and configurable failure rates.
// It listens on MOCK_PSP_PORT (default 9090) and exposes a single endpoint:
//
//	POST /authorize
//
// Behaviour:
//   - Validates the request body contains at least a "transaction_id" field.
//   - Sleeps 100–500 ms to simulate PSP network + processing latency.
//   - With probability MOCK_PSP_FAILURE_RATE (default 0.07) returns HTTP 502.
//   - With independent 5 % probability returns status "declined".
//   - Otherwise returns HTTP 200 with status "approved".
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// authorizeRequest is the minimal shape expected from the payment service.
type authorizeRequest struct {
	TransactionID string `json:"transaction_id"`
}

// authorizeResponse is returned on HTTP 200.
type authorizeResponse struct {
	PSPReference  string  `json:"psp_reference"`
	Status        string  `json:"status"`
	DeclineReason *string `json:"decline_reason"`
	ProcessedAt   string  `json:"processed_at"`
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	port := envString("MOCK_PSP_PORT", "9090")
	failureRate := envFloat64("MOCK_PSP_FAILURE_RATE", 0.07)

	// Seed a local random source (math/rand is fine — this is a test mock).
	// Wrapped in a safeRand to guard against concurrent access from multiple
	// goroutines serving simultaneous HTTP requests.
	//nolint:gosec // intentional use of weak RNG for simulation
	rng := &safeRand{r: rand.New(rand.NewSource(time.Now().UnixNano()))}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /authorize", makeAuthorizeHandler(rng, failureRate))

	srv := &http.Server{
		Addr:    ":" + port,
		Handler: mux,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		slog.Info("mock PSP starting", "port", port, "failure_rate", failureRate)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("mock PSP error", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("mock PSP shutdown signal received")

	drainSeconds := envInt("DRAIN_TIMEOUT_SECONDS", 10)
	shutdownCtx, cancel := context.WithTimeout(
		context.Background(),
		time.Duration(drainSeconds)*time.Second,
	)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("mock PSP graceful shutdown failed", "err", err)
	}
	slog.Info("mock PSP stopped")
}

// safeRand wraps *rand.Rand with a mutex to make it safe for concurrent use
// across multiple HTTP handler goroutines.
type safeRand struct {
	mu sync.Mutex
	r  *rand.Rand
}

func (s *safeRand) Intn(n int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.r.Intn(n)
}

func (s *safeRand) Float64() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.r.Float64()
}

func (s *safeRand) Uint32() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.r.Uint32()
}

// makeAuthorizeHandler returns an http.HandlerFunc that simulates PSP behaviour
// using the supplied random source and failure rate.
func makeAuthorizeHandler(rng *safeRand, failureRate float64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Decode and validate request body.
		var req authorizeRequest
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&req); err != nil || req.TransactionID == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":   "bad_request",
				"message": "transaction_id is required",
			})
			return
		}

		// Simulate realistic PSP latency: 100–500 ms.
		sleep := time.Duration(100+rng.Intn(400)) * time.Millisecond
		time.Sleep(sleep)

		w.Header().Set("Content-Type", "application/json")

		// Simulate upstream gateway failure with configurable probability.
		if rng.Float64() < failureRate {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":   "psp_error",
				"message": "upstream gateway error",
			})
			return
		}

		// Build the success response; independently simulate 5 % decline rate.
		resp := authorizeResponse{
			PSPReference: fmt.Sprintf("psp_%s", randomHex8(rng)),
			Status:       "approved",
			ProcessedAt:  time.Now().UTC().Format(time.RFC3339),
		}

		if rng.Float64() < 0.05 {
			resp.Status = "declined"
			reason := "insufficient_funds"
			resp.DeclineReason = &reason
		}

		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	}
}

// randomHex8 returns an 8-character lowercase hex string using the provided
// random source.
func randomHex8(rng *safeRand) string {
	return fmt.Sprintf("%08x", rng.Uint32())
}

// envString returns the value of key from the environment, or def if absent.
func envString(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envFloat64 returns the float64 value of key from the environment, or def if
// absent or unparseable.
func envFloat64(key string, def float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}

// envInt returns the int value of key from the environment, or def if absent
// or unparseable.
func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return i
}
