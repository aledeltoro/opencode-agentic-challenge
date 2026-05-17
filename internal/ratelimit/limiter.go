// Package ratelimit provides a thin wrapper around golang.org/x/time/rate
// implementing a token-bucket rate limiter for PSP request throttling.
package ratelimit

import (
	"context"
	"math"
	"time"

	"golang.org/x/time/rate"
)

// Limiter wraps a token-bucket rate.Limiter.
type Limiter struct {
	l *rate.Limiter
}

// New creates a Limiter that allows up to rps requests per second.
// Burst is set equal to rps (rounded up, minimum 1) so the limiter
// can absorb a small burst equal to the per-second rate.
func New(rps float64) *Limiter {
	burst := int(math.Ceil(rps))
	if burst < 1 {
		burst = 1
	}
	return &Limiter{
		l: rate.NewLimiter(rate.Limit(rps), burst),
	}
}

// Wait blocks until the limiter grants a token or ctx is cancelled.
// Returns ctx.Err() if the context expires or is cancelled before a
// token becomes available.
func (l *Limiter) Wait(ctx context.Context) error {
	return l.l.Wait(ctx)
}

// SetRate updates the rate limit at runtime. Burst is recalculated as
// ceil(rps), minimum 1, matching the construction invariant.
func (l *Limiter) SetRate(rps float64) {
	burst := int(math.Ceil(rps))
	if burst < 1 {
		burst = 1
	}
	l.l.SetLimitAt(time.Now(), rate.Limit(rps))
	l.l.SetBurst(burst)
}
