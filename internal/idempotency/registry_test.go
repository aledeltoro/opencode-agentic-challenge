package idempotency

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// makeRecord is a test helper that builds a Record with a pre-computed fingerprint.
func makeRecord(txnID, customerID string, amount int64, currency string) *Record {
	fp := Fingerprint(txnID, customerID, amount, currency)
	return &Record{
		TxnID:       txnID,
		CustomerID:  customerID,
		Amount:      amount,
		Currency:    currency,
		Fingerprint: fp,
		State:       StateQueued,
		EnqueuedAt:  time.Now(),
	}
}

// TestNewInsert verifies that inserting a fresh record returns InsertOK and
// that the record is stored with StateQueued.
func TestNewInsert(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(10 * time.Minute)
	rec := makeRecord("txn-001", "cust-1", 10000, "IDR")

	result, existing := reg.InsertIfAbsent(rec)

	if result != InsertOK {
		t.Fatalf("expected InsertOK, got %d", result)
	}
	if existing != nil {
		t.Fatalf("expected nil existing, got %+v", existing)
	}
	got := reg.Get("txn-001")
	if got == nil {
		t.Fatal("expected record to exist after insert")
	}
	if got.State != StateQueued {
		t.Errorf("expected StateQueued, got %s", got.State)
	}
}

// TestInFlightDuplicateQueued verifies that inserting the same txn_id twice
// while Queued returns InsertDuplicateInFlight.
func TestInFlightDuplicateQueued(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(10 * time.Minute)
	rec := makeRecord("txn-002", "cust-2", 5000, "USD")

	res1, _ := reg.InsertIfAbsent(rec)
	if res1 != InsertOK {
		t.Fatalf("first insert: expected InsertOK, got %d", res1)
	}

	rec2 := makeRecord("txn-002", "cust-2", 5000, "USD")
	res2, existing := reg.InsertIfAbsent(rec2)

	if res2 != InsertDuplicateInFlight {
		t.Errorf("expected InsertDuplicateInFlight, got %d", res2)
	}
	if existing == nil {
		t.Fatal("expected existing record to be returned")
	}
	if existing.State != StateQueued {
		t.Errorf("expected existing state=queued, got %s", existing.State)
	}
}

// TestInFlightDuplicateProcessing verifies that inserting a txn_id that has
// been transitioned to Processing returns InsertDuplicateInFlight.
func TestInFlightDuplicateProcessing(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(10 * time.Minute)
	rec := makeRecord("txn-003", "cust-3", 1500, "SGD")

	reg.InsertIfAbsent(rec)
	reg.SetProcessing("txn-003", time.Now())

	rec2 := makeRecord("txn-003", "cust-3", 1500, "SGD")
	res, existing := reg.InsertIfAbsent(rec2)

	if res != InsertDuplicateInFlight {
		t.Errorf("expected InsertDuplicateInFlight for Processing state, got %d", res)
	}
	if existing == nil || existing.State != StateProcessing {
		t.Errorf("expected existing record with StateProcessing, got %v", existing)
	}
}

// TestCachedCompleted verifies that re-inserting within TTL after an approved
// terminal result returns InsertCachedTerminal.
func TestCachedCompleted(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(10 * time.Minute)
	rec := makeRecord("txn-004", "cust-4", 20000, "IDR")

	reg.InsertIfAbsent(rec)
	reg.SetProcessing("txn-004", time.Now())
	reg.SetTerminal("txn-004", &PSPResult{
		Status:       "approved",
		PSPReference: "psp_ref_001",
		CompletedAt:  time.Now(),
	})

	rec2 := makeRecord("txn-004", "cust-4", 20000, "IDR")
	res, existing := reg.InsertIfAbsent(rec2)

	if res != InsertCachedTerminal {
		t.Errorf("expected InsertCachedTerminal, got %d", res)
	}
	if existing == nil {
		t.Fatal("expected existing terminal record to be returned")
	}
	if existing.State != StateCompleted {
		t.Errorf("expected StateCompleted, got %s", existing.State)
	}
	if existing.Result.Status != "approved" {
		t.Errorf("expected approved, got %s", existing.Result.Status)
	}
}

// TestCachedFailed verifies that re-inserting within TTL after an error
// terminal result returns InsertCachedTerminal with StateFailed.
func TestCachedFailed(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(10 * time.Minute)
	rec := makeRecord("txn-005", "cust-5", 3000, "USD")

	reg.InsertIfAbsent(rec)
	reg.SetProcessing("txn-005", time.Now())
	reg.SetTerminal("txn-005", &PSPResult{
		Status:        "error",
		ErrorCategory: "psp_error",
		CompletedAt:   time.Now(),
	})

	rec2 := makeRecord("txn-005", "cust-5", 3000, "USD")
	res, existing := reg.InsertIfAbsent(rec2)

	if res != InsertCachedTerminal {
		t.Errorf("expected InsertCachedTerminal, got %d", res)
	}
	if existing == nil || existing.State != StateFailed {
		t.Errorf("expected StateFailed existing, got %v", existing)
	}
}

// TestTTLExpiry verifies that after TTL expires, a new insert for the same
// txn_id returns InsertOK (expired record treated as non-existent).
func TestTTLExpiry(t *testing.T) {
	t.Parallel()
	// Use a very short TTL so the record expires quickly.
	reg := NewRegistry(1 * time.Millisecond)
	rec := makeRecord("txn-006", "cust-6", 7500, "SGD")

	reg.InsertIfAbsent(rec)
	reg.SetProcessing("txn-006", time.Now())
	reg.SetTerminal("txn-006", &PSPResult{
		Status:       "approved",
		PSPReference: "psp_ref_006",
		CompletedAt:  time.Now(),
	})

	// Wait for TTL to expire.
	time.Sleep(5 * time.Millisecond)

	rec2 := makeRecord("txn-006", "cust-6", 7500, "SGD")
	res, existing := reg.InsertIfAbsent(rec2)

	if res != InsertOK {
		t.Errorf("expected InsertOK after TTL expiry, got %d (existing=%v)", res, existing)
	}
}

// TestFingerprintConflict verifies that inserting the same txn_id with
// different payment parameters returns InsertFingerprintConflict.
func TestFingerprintConflict(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(10 * time.Minute)
	rec := makeRecord("txn-007", "cust-7", 100, "USD")
	reg.InsertIfAbsent(rec)

	// Same txn_id but different amount.
	recConflict := makeRecord("txn-007", "cust-7", 999, "USD")
	res, _ := reg.InsertIfAbsent(recConflict)

	if res != InsertFingerprintConflict {
		t.Errorf("expected InsertFingerprintConflict, got %d", res)
	}
}

// TestRollback verifies that after InsertOK, calling Rollback removes the
// record so Get returns nil.
func TestRollback(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(10 * time.Minute)
	rec := makeRecord("txn-008", "cust-8", 500, "IDR")

	res, _ := reg.InsertIfAbsent(rec)
	if res != InsertOK {
		t.Fatalf("expected InsertOK, got %d", res)
	}

	reg.Rollback("txn-008")

	if got := reg.Get("txn-008"); got != nil {
		t.Errorf("expected nil after rollback, got %+v", got)
	}
}

// TestSetProcessing verifies that SetProcessing transitions State and sets
// StartedAt correctly.
func TestSetProcessing(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(10 * time.Minute)
	rec := makeRecord("txn-009", "cust-9", 2500, "SGD")
	reg.InsertIfAbsent(rec)

	startedAt := time.Now()
	reg.SetProcessing("txn-009", startedAt)

	got := reg.Get("txn-009")
	if got == nil {
		t.Fatal("record not found")
	}
	if got.State != StateProcessing {
		t.Errorf("expected StateProcessing, got %s", got.State)
	}
	if !got.StartedAt.Equal(startedAt) {
		t.Errorf("expected StartedAt=%v, got %v", startedAt, got.StartedAt)
	}
}

// TestSetTerminal verifies that SetTerminal stores the PSPResult and
// transitions State correctly for all terminal outcome branches:
//   - "approved" → StateCompleted
//   - "declined" → StateCompleted
//   - "error" (with ErrorCategory) → StateFailed
func TestSetTerminal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		txnID         string
		result        *PSPResult
		wantState     State
		wantCategory  string
		wantReference string
	}{
		{
			name:  "approved maps to StateCompleted",
			txnID: "txn-terminal-approved",
			result: &PSPResult{
				Status:       "approved",
				PSPReference: "psp_ref_approved",
				CompletedAt:  time.Now(),
			},
			wantState:     StateCompleted,
			wantReference: "psp_ref_approved",
		},
		{
			name:  "declined maps to StateCompleted",
			txnID: "txn-terminal-declined",
			result: &PSPResult{
				Status:        "declined",
				PSPReference:  "psp_ref_declined",
				DeclineReason: "insufficient_funds",
				CompletedAt:   time.Now(),
			},
			wantState:     StateCompleted,
			wantReference: "psp_ref_declined",
		},
		{
			name:  "error with ErrorCategory maps to StateFailed",
			txnID: "txn-terminal-error",
			result: &PSPResult{
				Status:        "error",
				ErrorCategory: "psp_timeout",
				CompletedAt:   time.Now(),
			},
			wantState:    StateFailed,
			wantCategory: "psp_timeout",
		},
	}

	for _, tt := range tests {
		tt := tt // capture loop variable for parallel subtests
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reg := NewRegistry(10 * time.Minute)
			rec := makeRecord(tt.txnID, "cust-terminal", 8000, "IDR")
			reg.InsertIfAbsent(rec)
			reg.SetProcessing(tt.txnID, time.Now())
			reg.SetTerminal(tt.txnID, tt.result)

			got := reg.Get(tt.txnID)
			if got == nil {
				t.Fatal("record not found after SetTerminal")
			}
			if got.State != tt.wantState {
				t.Errorf("State = %s, want %s", got.State, tt.wantState)
			}
			if got.Result == nil {
				t.Fatal("Result is nil after SetTerminal")
			}
			if tt.wantReference != "" && got.Result.PSPReference != tt.wantReference {
				t.Errorf("PSPReference = %q, want %q", got.Result.PSPReference, tt.wantReference)
			}
			if tt.wantCategory != "" && got.Result.ErrorCategory != tt.wantCategory {
				t.Errorf("ErrorCategory = %q, want %q", got.Result.ErrorCategory, tt.wantCategory)
			}
		})
	}
}

// TestConcurrentInserts verifies that when 100 goroutines simultaneously insert
// the same txn_id, exactly one gets InsertOK. Run with -race.
func TestConcurrentInserts(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(10 * time.Minute)

	var (
		wg      sync.WaitGroup
		okCount atomic.Int32
	)

	const goroutines = 100
	wg.Add(goroutines)

	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			rec := makeRecord("txn-concurrent", "cust-c", 1000, "USD")
			res, _ := reg.InsertIfAbsent(rec)
			if res == InsertOK {
				okCount.Add(1)
			}
		}()
	}

	wg.Wait()

	if n := okCount.Load(); n != 1 {
		t.Errorf("expected exactly 1 InsertOK, got %d", n)
	}
}

// TestSweep verifies that after TTL expires and Sweep is called, Get returns nil.
func TestSweep(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(1 * time.Millisecond)

	records := make([]*Record, 5)
	for i := 0; i < 5; i++ {
		txnID := fmt.Sprintf("txn-sweep-%d", i)
		rec := makeRecord(txnID, "cust-sweep", int64(i+1)*100, "USD")
		reg.InsertIfAbsent(rec)
		reg.SetProcessing(txnID, time.Now())
		reg.SetTerminal(txnID, &PSPResult{
			Status:      "approved",
			CompletedAt: time.Now(),
		})
		records[i] = rec
	}

	// Verify all 5 exist before sweep.
	if reg.Len() != 5 {
		t.Fatalf("expected 5 records before sweep, got %d", reg.Len())
	}

	// Wait for TTL to expire.
	time.Sleep(10 * time.Millisecond)
	reg.Sweep()

	if reg.Len() != 0 {
		t.Errorf("expected 0 records after sweep, got %d", reg.Len())
	}

	// Verify Get also returns nil.
	for _, rec := range records {
		if got := reg.Get(rec.TxnID); got != nil {
			t.Errorf("expected nil for %s after sweep, got %+v", rec.TxnID, got)
		}
	}
}

// TestStateString verifies the String() method of State.
func TestStateString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		state State
		want  string
	}{
		{StateQueued, "queued"},
		{StateProcessing, "processing"},
		{StateCompleted, "completed"},
		{StateFailed, "failed"},
	}
	for _, tt := range tests {
		if got := tt.state.String(); got != tt.want {
			t.Errorf("State(%d).String() = %q, want %q", tt.state, got, tt.want)
		}
	}
}

// TestFingerprint verifies that the same inputs always produce the same hash
// and different inputs produce different hashes.
func TestFingerprint(t *testing.T) {
	t.Parallel()
	fp1 := Fingerprint("txn-fp", "cust-1", 1000, "USD")
	fp2 := Fingerprint("txn-fp", "cust-1", 1000, "USD")
	fp3 := Fingerprint("txn-fp", "cust-1", 1001, "USD")

	if fp1 != fp2 {
		t.Error("same inputs should produce same fingerprint")
	}
	if fp1 == fp3 {
		t.Error("different inputs should produce different fingerprints")
	}
	if len(fp1) != 64 {
		t.Errorf("expected 64-char hex fingerprint, got %d chars", len(fp1))
	}
}
