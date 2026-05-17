// Package psp provides an HTTP client for the Payment Service Provider (PSP)
// authorization endpoint. It does not implement retries — failed calls are
// immediately terminal, keeping the effective PSP RPS predictable.
package psp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// AuthRequest is the payload sent to the PSP /authorize endpoint.
type AuthRequest struct {
	TransactionID     string `json:"transaction_id"`
	Amount            int64  `json:"amount"`
	Currency          string `json:"currency"`
	CustomerReference string `json:"customer_reference"`
}

// AuthResponse is the successful response from the PSP.
type AuthResponse struct {
	PSPReference  string    `json:"psp_reference"`
	Status        string    `json:"status"`           // "approved" | "declined"
	DeclineReason string    `json:"decline_reason"`
	ProcessedAt   time.Time `json:"processed_at"`
}

// PSPError carries a category that the worker uses to distinguish failure types.
type PSPError struct {
	// Category is one of: "psp_timeout" | "psp_error" | "psp_rejected"
	Category string
	Message  string
}

func (e *PSPError) Error() string {
	return fmt.Sprintf("%s: %s", e.Category, e.Message)
}

// Client is a PSP HTTP client. It holds a shared http.Client configured with
// connection pooling and a per-request timeout.
type Client struct {
	httpClient *http.Client
	pspURL     string
}

// NewClient creates a Client targeting pspURL. Each request is given a
// deadline of timeoutMS milliseconds. The underlying transport is configured
// with connection pooling suitable for high-throughput workloads.
func NewClient(pspURL string, timeoutMS int) *Client {
	transport := &http.Transport{
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Client{
		httpClient: &http.Client{
			Timeout:   time.Duration(timeoutMS) * time.Millisecond,
			Transport: transport,
		},
		pspURL: pspURL,
	}
}

// Authorize sends a payment authorization request to the PSP.
//
// Error mapping:
//   - Context deadline exceeded or request timeout → *PSPError{Category: "psp_timeout"}
//   - HTTP 5xx → *PSPError{Category: "psp_error"}
//   - HTTP 4xx → *PSPError{Category: "psp_rejected"}
//   - HTTP 200 (approved or declined) → (AuthResponse, nil)
func (c *Client) Authorize(ctx context.Context, req AuthRequest) (AuthResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return AuthResponse{}, &PSPError{Category: "psp_error", Message: "failed to marshal request: " + err.Error()}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.pspURL, bytes.NewReader(body))
	if err != nil {
		return AuthResponse{}, &PSPError{Category: "psp_error", Message: "failed to build request: " + err.Error()}
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		// Check whether the error is due to context cancellation/deadline.
		if ctx.Err() != nil {
			return AuthResponse{}, &PSPError{Category: "psp_timeout", Message: ctx.Err().Error()}
		}
		// Otherwise it's a network/timeout error at the HTTP client level.
		return AuthResponse{}, &PSPError{Category: "psp_timeout", Message: err.Error()}
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode >= 500:
		return AuthResponse{}, &PSPError{
			Category: "psp_error",
			Message:  fmt.Sprintf("PSP returned HTTP %d", resp.StatusCode),
		}
	case resp.StatusCode >= 400:
		return AuthResponse{}, &PSPError{
			Category: "psp_rejected",
			Message:  fmt.Sprintf("PSP returned HTTP %d", resp.StatusCode),
		}
	}

	var authResp AuthResponse
	if err := json.NewDecoder(resp.Body).Decode(&authResp); err != nil {
		return AuthResponse{}, &PSPError{
			Category: "psp_error",
			Message:  "failed to decode PSP response: " + err.Error(),
		}
	}
	return authResp, nil
}
