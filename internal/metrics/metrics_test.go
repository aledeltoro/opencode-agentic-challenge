package metrics

import (
	"sync"
	"testing"
	"time"
)

// TestCountersZeroValue verifies that the zero value of Counters has all
// counters at 0 and that Snapshot reflects those zeros.
func TestCountersZeroValue(t *testing.T) {
	t.Parallel()
	var c Counters

	if got := c.TotalReceived.Load(); got != 0 {
		t.Errorf("TotalReceived zero value = %d, want 0", got)
	}
	if got := c.Completed.Load(); got != 0 {
		t.Errorf("Completed zero value = %d, want 0", got)
	}
	if got := c.Failed.Load(); got != 0 {
		t.Errorf("Failed zero value = %d, want 0", got)
	}
	if got := c.DuplicatesInFlight.Load(); got != 0 {
		t.Errorf("DuplicatesInFlight zero value = %d, want 0", got)
	}
	if got := c.DuplicatesCached.Load(); got != 0 {
		t.Errorf("DuplicatesCached zero value = %d, want 0", got)
	}
	if got := c.QueueFullRejected.Load(); got != 0 {
		t.Errorf("QueueFullRejected zero value = %d, want 0", got)
	}
	if got := c.CircuitOpens.Load(); got != 0 {
		t.Errorf("CircuitOpens zero value = %d, want 0", got)
	}

	snap := c.Snapshot(0, "disabled", time.Now())
	if snap.TotalReceived != 0 {
		t.Errorf("Snapshot.TotalReceived = %d, want 0", snap.TotalReceived)
	}
	if snap.Completed != 0 {
		t.Errorf("Snapshot.Completed = %d, want 0", snap.Completed)
	}
	if snap.Failed != 0 {
		t.Errorf("Snapshot.Failed = %d, want 0", snap.Failed)
	}
	if snap.PSPSuccessRate != 0.0 {
		t.Errorf("Snapshot.PSPSuccessRate = %v, want 0.0 when no data", snap.PSPSuccessRate)
	}
	if snap.QueueDepth != 0 {
		t.Errorf("Snapshot.QueueDepth = %d, want 0", snap.QueueDepth)
	}
	if snap.CircuitState != "disabled" {
		t.Errorf("Snapshot.CircuitState = %q, want %q", snap.CircuitState, "disabled")
	}
}

// TestCountersIncrement verifies that incrementing each counter is reflected
// correctly in the Snapshot.
func TestCountersIncrement(t *testing.T) {
	t.Parallel()
	var c Counters

	c.TotalReceived.Add(10)
	c.Completed.Add(7)
	c.Failed.Add(3)
	c.DuplicatesInFlight.Add(2)
	c.DuplicatesCached.Add(5)
	c.QueueFullRejected.Add(1)
	c.CircuitOpens.Add(4)

	snap := c.Snapshot(42, "open", time.Now())

	if snap.TotalReceived != 10 {
		t.Errorf("TotalReceived = %d, want 10", snap.TotalReceived)
	}
	if snap.Completed != 7 {
		t.Errorf("Completed = %d, want 7", snap.Completed)
	}
	if snap.Failed != 3 {
		t.Errorf("Failed = %d, want 3", snap.Failed)
	}
	if snap.DuplicatesInFlight != 2 {
		t.Errorf("DuplicatesInFlight = %d, want 2", snap.DuplicatesInFlight)
	}
	if snap.DuplicatesCached != 5 {
		t.Errorf("DuplicatesCached = %d, want 5", snap.DuplicatesCached)
	}
	if snap.QueueFullRejected != 1 {
		t.Errorf("QueueFullRejected = %d, want 1", snap.QueueFullRejected)
	}
	if snap.CircuitOpens != 4 {
		t.Errorf("CircuitOpens = %d, want 4", snap.CircuitOpens)
	}
	if snap.QueueDepth != 42 {
		t.Errorf("QueueDepth = %d, want 42", snap.QueueDepth)
	}
	if snap.CircuitState != "open" {
		t.Errorf("CircuitState = %q, want %q", snap.CircuitState, "open")
	}
}

// TestPSPSuccessRate verifies the PSPSuccessRate calculation across edge cases.
func TestPSPSuccessRate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		comp     int64
		fail     int64
		wantRate float64
	}{
		{name: "no data", comp: 0, fail: 0, wantRate: 0.0},
		{name: "all success", comp: 10, fail: 0, wantRate: 1.0},
		{name: "mixed", comp: 8, fail: 2, wantRate: 0.8},
		{name: "all failed", comp: 0, fail: 5, wantRate: 0.0},
		{name: "one of each", comp: 1, fail: 1, wantRate: 0.5},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var c Counters
			c.Completed.Add(tt.comp)
			c.Failed.Add(tt.fail)

			snap := c.Snapshot(0, "closed", time.Now())
			if snap.PSPSuccessRate != tt.wantRate {
				t.Errorf("PSPSuccessRate = %v, want %v (comp=%d, fail=%d)",
					snap.PSPSuccessRate, tt.wantRate, tt.comp, tt.fail)
			}
		})
	}
}

// TestConcurrentIncrements verifies that 100 goroutines each adding 1 to
// TotalReceived produce a final count of 100 (no races).
func TestConcurrentIncrements(t *testing.T) {
	t.Parallel()

	// Use Global to exercise the singleton; reset state by using a fresh
	// local Counters so we don't pollute Global across tests.
	var c Counters

	const goroutines = 100
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			c.TotalReceived.Add(1)
		}()
	}
	wg.Wait()

	got := c.TotalReceived.Load()
	if got != goroutines {
		t.Errorf("TotalReceived after %d concurrent increments = %d, want %d", goroutines, got, goroutines)
	}
}

// TestUptimeSeconds verifies that UptimeSeconds >= 2 when the start time is
// at least 2 seconds in the past.
func TestUptimeSeconds(t *testing.T) {
	t.Parallel()
	var c Counters

	startTime := time.Now().Add(-2 * time.Second)
	snap := c.Snapshot(0, "closed", startTime)

	if snap.UptimeSeconds < 2 {
		t.Errorf("UptimeSeconds = %d, want >= 2 (start was 2s ago)", snap.UptimeSeconds)
	}
}
