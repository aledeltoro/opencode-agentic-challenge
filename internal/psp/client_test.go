package psp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// newTestServer returns an httptest.Server that calls the provided handler and
// its URL so PSP client tests can point at it.
func newTestServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, srv.URL + "/authorize"
}

// TestAuthorizeApproved verifies that a 200 "approved" response is decoded correctly.
func TestAuthorizeApproved(t *testing.T) {
	t.Parallel()
	srv, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		resp := AuthResponse{
			PSPReference: "psp_abc123",
			Status:       "approved",
			ProcessedAt:  time.Now().UTC(),
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	_ = srv

	client := NewClient(url, 2000)
	resp, err := client.Authorize(context.Background(), AuthRequest{
		TransactionID:     "txn-1",
		Amount:            10000,
		Currency:          "IDR",
		CustomerReference: "cust-1",
	})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if resp.Status != "approved" {
		t.Errorf("expected status approved, got %s", resp.Status)
	}
	if resp.PSPReference != "psp_abc123" {
		t.Errorf("expected psp_abc123, got %s", resp.PSPReference)
	}
}

// TestAuthorizeDeclined verifies that a 200 "declined" response is decoded and
// returned without error (declined is a valid business outcome).
func TestAuthorizeDeclined(t *testing.T) {
	t.Parallel()
	srv, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		resp := AuthResponse{
			PSPReference:  "psp_dec001",
			Status:        "declined",
			DeclineReason: "insufficient_funds",
			ProcessedAt:   time.Now().UTC(),
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	_ = srv

	client := NewClient(url, 2000)
	resp, err := client.Authorize(context.Background(), AuthRequest{
		TransactionID:     "txn-2",
		Amount:            99999,
		Currency:          "USD",
		CustomerReference: "cust-2",
	})
	if err != nil {
		t.Fatalf("expected no error for declined, got %v", err)
	}
	if resp.Status != "declined" {
		t.Errorf("expected declined, got %s", resp.Status)
	}
	if resp.DeclineReason != "insufficient_funds" {
		t.Errorf("expected insufficient_funds, got %s", resp.DeclineReason)
	}
}

// TestAuthorize5xx verifies that an HTTP 5xx response returns a PSPError with
// Category "psp_error".
func TestAuthorize5xx(t *testing.T) {
	t.Parallel()
	srv, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	_ = srv

	client := NewClient(url, 2000)
	_, err := client.Authorize(context.Background(), AuthRequest{
		TransactionID: "txn-3",
		Amount:        1,
		Currency:      "SGD",
	})
	if err == nil {
		t.Fatal("expected PSPError, got nil")
	}
	pspErr, ok := err.(*PSPError)
	if !ok {
		t.Fatalf("expected *PSPError, got %T", err)
	}
	if pspErr.Category != "psp_error" {
		t.Errorf("expected psp_error, got %s", pspErr.Category)
	}
}

// TestAuthorize4xx verifies that an HTTP 4xx response returns a PSPError with
// Category "psp_rejected".
func TestAuthorize4xx(t *testing.T) {
	t.Parallel()
	srv, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	})
	_ = srv

	client := NewClient(url, 2000)
	_, err := client.Authorize(context.Background(), AuthRequest{
		TransactionID: "txn-4",
		Amount:        1,
		Currency:      "USD",
	})
	if err == nil {
		t.Fatal("expected PSPError, got nil")
	}
	pspErr, ok := err.(*PSPError)
	if !ok {
		t.Fatalf("expected *PSPError, got %T", err)
	}
	if pspErr.Category != "psp_rejected" {
		t.Errorf("expected psp_rejected, got %s", pspErr.Category)
	}
}

// TestAuthorizeTimeout verifies that a timeout returns *PSPError{Category: "psp_timeout"}.
func TestAuthorizeTimeout(t *testing.T) {
	t.Parallel()
	srv, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Sleep longer than the client timeout.
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})
	_ = srv

	// 50ms client timeout → will expire before the server responds.
	client := NewClient(url, 50)
	_, err := client.Authorize(context.Background(), AuthRequest{
		TransactionID: "txn-5",
		Amount:        1,
		Currency:      "IDR",
	})
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	pspErr, ok := err.(*PSPError)
	if !ok {
		t.Fatalf("expected *PSPError, got %T", err)
	}
	if pspErr.Category != "psp_timeout" {
		t.Errorf("expected psp_timeout, got %s", pspErr.Category)
	}
}

// TestAuthorizeContextCancelled verifies that a pre-cancelled context returns
// *PSPError{Category: "psp_timeout"}.
func TestAuthorizeContextCancelled(t *testing.T) {
	t.Parallel()
	srv, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})
	_ = srv

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel

	client := NewClient(url, 2000)
	_, err := client.Authorize(ctx, AuthRequest{
		TransactionID: "txn-6",
		Amount:        1,
		Currency:      "USD",
	})
	if err == nil {
		t.Fatal("expected error with cancelled context")
	}
	pspErr, ok := err.(*PSPError)
	if !ok {
		t.Fatalf("expected *PSPError, got %T", err)
	}
	if pspErr.Category != "psp_timeout" {
		t.Errorf("expected psp_timeout, got %s", pspErr.Category)
	}
}

// TestPSPErrorString verifies the PSPError.Error() format.
func TestPSPErrorString(t *testing.T) {
	t.Parallel()
	e := &PSPError{Category: "psp_error", Message: "upstream failure"}
	want := "psp_error: upstream failure"
	if got := e.Error(); got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}
