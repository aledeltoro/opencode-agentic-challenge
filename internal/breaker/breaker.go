// Package breaker implements a hand-rolled three-state circuit breaker:
// Closed → Open → HalfOpen → Closed.
//
// In the Closed state all calls are allowed through. Once consecutive failures
// reach the configured threshold the breaker trips to Open and all calls are
// short-circuited immediately with ErrCircuitOpen. After the cooldown duration
// has elapsed the breaker moves to HalfOpen and permits a single probe call.
// A successful probe closes the breaker; a failed probe re-opens it.
package breaker

import (
	"errors"
	"sync"
	"time"

	"github.com/alejodeltoro/yuno-paygate/internal/metrics"
)

// ErrCircuitOpen is returned when the breaker is in the Open state and the
// cooldown period has not yet elapsed.
var ErrCircuitOpen = errors.New("circuit breaker open")

// State represents the current state of the circuit breaker.
type State int

const (
	// StateClosed is the normal operating state — calls pass through.
	StateClosed State = iota
	// StateOpen means the breaker has tripped — calls are short-circuited.
	StateOpen
	// StateHalfOpen means the cooldown elapsed — a single probe call is allowed.
	StateHalfOpen
)

// String returns the human-readable, lowercase name of s.
func (s State) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateOpen:
		return "open"
	case StateHalfOpen:
		return "half_open"
	default:
		return "unknown"
	}
}

// Breaker is a thread-safe circuit breaker. The zero value is not useful;
// use New or newWithClock to construct one.
type Breaker struct {
	mu                  sync.Mutex
	state               State
	consecutiveFailures int
	threshold           int           // failures needed to open the breaker
	cooldown            time.Duration // how long to stay Open before moving to HalfOpen
	openedAt            time.Time     // when the breaker last entered the Open state
	now                 func() time.Time
}

// New creates a Breaker with the given failure threshold and cooldown duration.
// It uses the real wall clock.
func New(threshold int, cooldown time.Duration) *Breaker {
	return newWithClock(threshold, cooldown, time.Now)
}

// newWithClock creates a Breaker with an injected clock function, enabling
// deterministic unit tests that do not require real time.Sleep calls.
func newWithClock(threshold int, cooldown time.Duration, now func() time.Time) *Breaker {
	return &Breaker{
		threshold: threshold,
		cooldown:  cooldown,
		now:       now,
	}
}

// Execute runs fn if the breaker permits it.
//
//   - StateClosed: fn is always called. A success resets consecutiveFailures.
//     A failure increments consecutiveFailures; if the threshold is reached the
//     breaker transitions to Open (openedAt recorded, metrics.Global.CircuitOpens
//     incremented).
//
//   - StateOpen: if the cooldown has not elapsed, ErrCircuitOpen is returned
//     without calling fn. If the cooldown has elapsed the breaker moves to
//     HalfOpen and the probe call proceeds (same logic as HalfOpen below).
//
//   - StateHalfOpen: fn is called exactly once. Success → Closed, reset
//     consecutiveFailures. Failure → Open (new openedAt, metrics incremented).
//
// fn receives no arguments and returns an error. nil = success.
func (b *Breaker) Execute(fn func() error) error {
	b.mu.Lock()

	switch b.state {
	case StateOpen:
		if b.now().Before(b.openedAt.Add(b.cooldown)) {
			// Cooldown not elapsed — short-circuit.
			b.mu.Unlock()
			return ErrCircuitOpen
		}
		// Cooldown elapsed — probe with a half-open attempt.
		b.state = StateHalfOpen
		fallthrough

	case StateHalfOpen:
		b.mu.Unlock()
		err := fn()
		b.mu.Lock()
		if err == nil {
			b.state = StateClosed
			b.consecutiveFailures = 0
		} else {
			b.state = StateOpen
			b.openedAt = b.now()
			metrics.Global.CircuitOpens.Add(1)
		}
		b.mu.Unlock()
		return err

	default: // StateClosed
		b.mu.Unlock()
		err := fn()
		b.mu.Lock()
		if err == nil {
			b.consecutiveFailures = 0
		} else {
			b.consecutiveFailures++
			if b.consecutiveFailures >= b.threshold {
				b.state = StateOpen
				b.openedAt = b.now()
				metrics.Global.CircuitOpens.Add(1)
			}
		}
		b.mu.Unlock()
		return err
	}
}

// State returns the current state of the breaker. Safe for concurrent access.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// StateString returns the current state as a string. Suitable for embedding in
// the metrics snapshot.
func (b *Breaker) StateString() string {
	return b.State().String()
}
