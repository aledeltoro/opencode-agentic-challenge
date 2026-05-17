// Package idempotency provides the single source of truth for both idempotency
// checks and transaction state tracking throughout the payment pipeline.
package idempotency

import (
	"crypto/sha256"
	"fmt"
	"sync"
	"time"
)

// State represents the lifecycle state of a payment transaction.
type State int

const (
	// StateQueued means the transaction has been accepted and is waiting to be processed.
	StateQueued State = iota
	// StateProcessing means a worker has picked up the transaction and is calling the PSP.
	StateProcessing
	// StateCompleted means the PSP returned an approved or declined response.
	StateCompleted
	// StateFailed means the transaction failed due to an infrastructure error.
	StateFailed
)

// String returns the snake_case string representation of s.
func (s State) String() string {
	switch s {
	case StateQueued:
		return "queued"
	case StateProcessing:
		return "processing"
	case StateCompleted:
		return "completed"
	case StateFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// PSPResult holds the outcome of a PSP authorization attempt.
type PSPResult struct {
	// Status is "approved", "declined", "error", or "timeout".
	Status string `json:"status"`
	// PSPReference is the reference ID returned by the PSP (empty on error/timeout).
	PSPReference string `json:"psp_reference"`
	// DeclineReason is populated when Status == "declined".
	DeclineReason string `json:"decline_reason,omitempty"`
	// ErrorCategory is populated when Status is "error" or "timeout".
	// Values: "psp_timeout" | "psp_error" | "circuit_open" | "shutdown".
	ErrorCategory string `json:"error_category,omitempty"`
	// CompletedAt is when the terminal state was reached.
	CompletedAt time.Time `json:"completed_at"`
}

// Record is the canonical state for a single transaction in the registry.
type Record struct {
	TxnID       string
	CustomerID  string
	Amount      int64
	Currency    string
	Fingerprint string
	State       State
	Seq         uint64
	EnqueuedAt  time.Time
	StartedAt   time.Time // set when transitioning to Processing
	UpdatedAt   time.Time
	Result      *PSPResult // nil until terminal state is reached
}

// InsertResult is the outcome of an InsertIfAbsent call.
type InsertResult int

const (
	// InsertOK means a new record was created successfully.
	InsertOK InsertResult = iota
	// InsertDuplicateInFlight means an existing record is Queued or Processing.
	InsertDuplicateInFlight
	// InsertCachedTerminal means an existing record is terminal and within TTL.
	InsertCachedTerminal
	// InsertFingerprintConflict means the same txn_id was submitted with different fields.
	InsertFingerprintConflict
)

// Registry is the in-memory store for transaction records.
// It is the single source of truth for idempotency and state.
type Registry struct {
	mu      sync.RWMutex
	records map[string]*Record
	ttl     time.Duration
}

// NewRegistry creates a Registry with the given TTL for terminal records.
func NewRegistry(ttl time.Duration) *Registry {
	return &Registry{
		records: make(map[string]*Record),
		ttl:     ttl,
	}
}

// Fingerprint computes a stable SHA-256 hash over txnID+customerID+amount+currency.
// This is used to detect idempotency key reuse with different payment parameters.
func Fingerprint(txnID, customerID string, amount int64, currency string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%d|%s", txnID, customerID, amount, currency)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// InsertIfAbsent atomically checks for a duplicate record and inserts if new.
// It returns (InsertResult, existing *Record or nil).
//
// Ordering of checks is deliberate:
//  1. Expiry check first: an expired terminal record is deleted and treated as
//     a brand-new submission. This means a second request with a different
//     fingerprint on an *expired* record gets InsertOK (not InsertFingerprintConflict),
//     which is intentional — expired records are effectively tombstoned.
//  2. Fingerprint conflict is only checked for *live* (non-expired) records.
//
// The caller MUST enqueue after a successful InsertOK. If enqueue fails,
// call Rollback(txnID) to remove the record and keep the registry consistent.
func (r *Registry) InsertIfAbsent(rec *Record) (InsertResult, *Record) {
	r.mu.Lock()
	defer r.mu.Unlock()

	existing, found := r.records[rec.TxnID]
	if found {
		// Check if the terminal record has expired. If so, treat as non-existent.
		if isTerminal(existing.State) && r.isExpired(existing) {
			delete(r.records, rec.TxnID)
			// Fall through to insert the new record.
		} else if existing.Fingerprint != rec.Fingerprint {
			// Same txn_id but different payment parameters — conflict.
			return InsertFingerprintConflict, existing
		} else if isTerminal(existing.State) {
			// Within TTL and terminal — return cached result.
			return InsertCachedTerminal, existing
		} else {
			// Queued or Processing — in-flight duplicate.
			return InsertDuplicateInFlight, existing
		}
	}

	// Insert the new record.
	now := time.Now()
	rec.UpdatedAt = now
	r.records[rec.TxnID] = rec
	return InsertOK, nil
}

// Rollback removes a record. Called if enqueue fails after InsertOK.
func (r *Registry) Rollback(txnID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.records, txnID)
}

// SetProcessing transitions a record from Queued to Processing.
// It is a no-op if the record does not exist.
func (r *Registry) SetProcessing(txnID string, startedAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.records[txnID]
	if !ok {
		return
	}
	rec.State = StateProcessing
	rec.StartedAt = startedAt
	rec.UpdatedAt = time.Now()
}

// SetTerminal transitions a record to Completed or Failed with the PSP result.
// "approved" and "declined" map to StateCompleted; infrastructure errors map
// to StateFailed.
func (r *Registry) SetTerminal(txnID string, result *PSPResult) {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.records[txnID]
	if !ok {
		return
	}

	if result.Status == "approved" || result.Status == "declined" {
		rec.State = StateCompleted
	} else {
		rec.State = StateFailed
	}

	rec.Result = result
	rec.UpdatedAt = time.Now()
}

// UpdateSeq updates the Seq field of an existing record after enqueueing.
// This is called by the API handler after a successful Enqueue so that
// position queries work correctly.
func (r *Registry) UpdateSeq(txnID string, seq uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.records[txnID]
	if !ok {
		return
	}
	rec.Seq = seq
}

// Get returns a copy of the record for txnID, or nil if not found or expired.
// It does NOT perform lazy expiry — Sweep handles cleanup.
func (r *Registry) Get(txnID string) *Record {
	r.mu.RLock()
	defer r.mu.RUnlock()

	rec, ok := r.records[txnID]
	if !ok {
		return nil
	}
	// Return nil for expired terminal records (don't delete lazily).
	if isTerminal(rec.State) && r.isExpired(rec) {
		return nil
	}
	// Return a shallow copy to avoid data races on the caller side.
	copy := *rec
	return &copy
}

// Sweep deletes expired terminal records. Safe to call from a background goroutine.
func (r *Registry) Sweep() {
	r.mu.Lock()
	defer r.mu.Unlock()

	for txnID, rec := range r.records {
		if isTerminal(rec.State) && r.isExpired(rec) {
			delete(r.records, txnID)
		}
	}
}

// Len returns the current number of records (for metrics). Acquires a read lock.
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.records)
}

// isTerminal returns true if s is a terminal state (Completed or Failed).
func isTerminal(s State) bool {
	return s == StateCompleted || s == StateFailed
}

// isExpired returns true if the terminal record has lived past its TTL.
// Caller must hold at least a read lock.
func (r *Registry) isExpired(rec *Record) bool {
	return rec.UpdatedAt.Add(r.ttl).Before(time.Now())
}
