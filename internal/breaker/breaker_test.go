package breaker

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alejodeltoro/yuno-paygate/internal/metrics"
)

// errTest is a sentinel used throughout tests to represent a PSP failure.
var errTest = errors.New("test error")

// successFn is a fn that always succeeds.
func successFn() error { return nil }

// failFn is a fn that always fails with errTest.
func failFn() error { return errTest }

// advanceClock returns a now function whose time starts at base and can be
// fast-forwarded by calling advance(d). This lets tests exercise time-based
// state transitions without real sleep.
func advanceClock(base time.Time) (now func() time.Time, advance func(time.Duration)) {
	var mu sync.Mutex
	t := base
	return func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return t
		}, func(d time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			t = t.Add(d)
		}
}

// TestBreakerClosedSuccess verifies that 5 consecutive successes in Closed
// state leave the breaker Closed.
func TestBreakerClosedSuccess(t *testing.T) {
	t.Parallel()
	now, _ := advanceClock(time.Now())
	b := newWithClock(3, time.Second, now)

	for i := 0; i < 5; i++ {
		if err := b.Execute(successFn); err != nil {
			t.Fatalf("Execute[%d] unexpected error: %v", i, err)
		}
	}
	if got := b.State(); got != StateClosed {
		t.Errorf("state = %v, want Closed", got)
	}
}

// TestBreakerClosedToOpen verifies that threshold=3 consecutive failures
// transition the breaker to Open.
func TestBreakerClosedToOpen(t *testing.T) {
	t.Parallel()
	now, _ := advanceClock(time.Now())
	b := newWithClock(3, time.Second, now)

	for i := 0; i < 3; i++ {
		_ = b.Execute(failFn)
	}
	if got := b.State(); got != StateOpen {
		t.Errorf("after 3 failures: state = %v, want Open", got)
	}
}

// TestBreakerOpenShortCircuits verifies that once Open, Execute returns
// ErrCircuitOpen without calling fn.
func TestBreakerOpenShortCircuits(t *testing.T) {
	t.Parallel()
	now, _ := advanceClock(time.Now())
	b := newWithClock(3, 30*time.Second, now)

	// Trip the breaker.
	for i := 0; i < 3; i++ {
		_ = b.Execute(failFn)
	}

	called := false
	err := b.Execute(func() error {
		called = true
		return nil
	})

	if !errors.Is(err, ErrCircuitOpen) {
		t.Errorf("Execute in Open state: got error %v, want ErrCircuitOpen", err)
	}
	if called {
		t.Error("fn was called when breaker was Open — it should be short-circuited")
	}
}

// TestBreakerOpenToCooldownHalfOpen verifies that after the cooldown elapses
// (via injected clock), the next Execute transitions the breaker to HalfOpen
// and runs fn.
func TestBreakerOpenToCooldownHalfOpen(t *testing.T) {
	t.Parallel()
	now, advance := advanceClock(time.Now())
	cooldown := 30 * time.Second
	b := newWithClock(3, cooldown, now)

	// Trip the breaker.
	for i := 0; i < 3; i++ {
		_ = b.Execute(failFn)
	}

	// Advance past the cooldown.
	advance(cooldown + time.Millisecond)

	called := false
	err := b.Execute(func() error {
		called = true
		return nil // succeed so we can check state
	})

	if err != nil {
		t.Errorf("Execute after cooldown: unexpected error %v", err)
	}
	if !called {
		t.Error("fn was not called after cooldown elapsed")
	}
	// After a successful probe the breaker should be Closed.
	if got := b.State(); got != StateClosed {
		t.Errorf("after successful probe: state = %v, want Closed", got)
	}
}

// TestBreakerHalfOpenSuccessClosing verifies that a successful call in
// HalfOpen state transitions the breaker to Closed and resets
// consecutiveFailures.
func TestBreakerHalfOpenSuccessClosing(t *testing.T) {
	t.Parallel()
	now, advance := advanceClock(time.Now())
	cooldown := 10 * time.Second
	b := newWithClock(2, cooldown, now)

	// Trip the breaker.
	_ = b.Execute(failFn)
	_ = b.Execute(failFn)

	// Advance past cooldown — next Execute will probe in HalfOpen.
	advance(cooldown + time.Millisecond)
	_ = b.Execute(successFn) // probe succeeds

	if got := b.State(); got != StateClosed {
		t.Errorf("after half-open success: state = %v, want Closed", got)
	}

	// Verify the breaker is genuinely healed by sending another success.
	if err := b.Execute(successFn); err != nil {
		t.Errorf("post-heal Execute: unexpected error %v", err)
	}
}

// TestBreakerHalfOpenFailureReopens verifies that a failing probe in HalfOpen
// transitions the breaker back to Open.
func TestBreakerHalfOpenFailureReopens(t *testing.T) {
	t.Parallel()
	now, advance := advanceClock(time.Now())
	cooldown := 10 * time.Second
	b := newWithClock(2, cooldown, now)

	// Trip the breaker.
	_ = b.Execute(failFn)
	_ = b.Execute(failFn)

	// Advance past cooldown — probe, and fail.
	advance(cooldown + time.Millisecond)
	err := b.Execute(failFn)
	if err != errTest {
		t.Errorf("probe error = %v, want errTest", err)
	}

	if got := b.State(); got != StateOpen {
		t.Errorf("after half-open failure: state = %v, want Open", got)
	}

	// The breaker should short-circuit the next call (clock is still past first
	// openedAt, but the breaker recorded a new openedAt just now).
	err2 := b.Execute(successFn)
	if !errors.Is(err2, ErrCircuitOpen) {
		t.Errorf("second Execute after re-open: got %v, want ErrCircuitOpen", err2)
	}
}

// TestBreakerResetsOnSuccess verifies that 2 failures followed by 1 success
// resets consecutiveFailures to 0 and keeps the breaker Closed.
func TestBreakerResetsOnSuccess(t *testing.T) {
	t.Parallel()
	now, _ := advanceClock(time.Now())
	b := newWithClock(5, time.Second, now) // threshold=5 so 2 failures won't open it

	_ = b.Execute(failFn)
	_ = b.Execute(failFn)
	_ = b.Execute(successFn) // resets counter

	if got := b.State(); got != StateClosed {
		t.Errorf("after 2-fail 1-success: state = %v, want Closed", got)
	}

	// Even another 2 failures should not trip the breaker (counter was reset).
	_ = b.Execute(failFn)
	_ = b.Execute(failFn)
	if got := b.State(); got != StateClosed {
		t.Errorf("should still be Closed after 2 new failures (threshold=5): state = %v", got)
	}
}

// TestBreakerConcurrentExecute verifies that 50 concurrent goroutines calling
// Execute with a failing fn leave the breaker in Open state with no race
// conditions. Run with -race.
func TestBreakerConcurrentExecute(t *testing.T) {
	t.Parallel()
	now, _ := advanceClock(time.Now())
	b := newWithClock(5, 30*time.Second, now)

	const goroutines = 50
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			_ = b.Execute(failFn)
		}()
	}
	wg.Wait()

	// After >=5 failures the breaker must be Open.
	if got := b.State(); got != StateOpen {
		t.Errorf("after %d concurrent failing executions: state = %v, want Open", goroutines, got)
	}
}

// TestBreakerCircuitOpensMetric verifies that metrics.Global.CircuitOpens is
// incremented when the breaker transitions from Closed to Open.
func TestBreakerCircuitOpensMetric(t *testing.T) {
	t.Parallel()

	// Record the counter before so we measure the delta (other tests may have
	// incremented Global.CircuitOpens as well).
	before := metrics.Global.CircuitOpens.Load()

	now, _ := advanceClock(time.Now())
	b := newWithClock(3, time.Second, now)

	// Trip the breaker once (Closed → Open).
	for i := 0; i < 3; i++ {
		_ = b.Execute(failFn)
	}

	after := metrics.Global.CircuitOpens.Load()
	if after <= before {
		t.Errorf("CircuitOpens: before=%d after=%d; expected increment on Closed→Open transition",
			before, after)
	}
}
