package ratelimit

import (
	"context"
	"testing"
	"time"
)

// TestRateEnforcement verifies that a 10 RPS limiter serializes 15 requests
// such that total elapsed time is at least 400 ms (5 additional tokens beyond
// burst=10 require at least 5×100ms = 500ms, but we use 400ms as a safe floor).
func TestRateEnforcement(t *testing.T) {
	t.Parallel()
	lim := New(10)
	ctx := context.Background()
	const n = 15

	start := time.Now()
	for i := 0; i < n; i++ {
		if err := lim.Wait(ctx); err != nil {
			t.Fatalf("Wait %d: %v", i, err)
		}
	}
	elapsed := time.Since(start)

	// With burst=10, the first 10 are instant; the next 5 each cost 100ms.
	// We check >= 400ms to give headroom for scheduling jitter.
	if elapsed < 400*time.Millisecond {
		t.Errorf("expected >= 400ms for 15 requests at 10 RPS, got %v", elapsed)
	}
}

// TestContextCancellation verifies that Wait returns an error quickly when
// the context deadline has already passed.
func TestContextCancellation(t *testing.T) {
	t.Parallel()
	// 1 RPS limiter — after first token each wait would take ~1s.
	lim := New(1)

	// Drain the initial burst token.
	if err := lim.Wait(context.Background()); err != nil {
		t.Fatalf("drain: %v", err)
	}

	// Now try with a very short deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := lim.Wait(ctx)
	elapsed := time.Since(start)

	if err == nil {
		t.Error("expected error from context deadline, got nil")
	}
	if elapsed > 200*time.Millisecond {
		t.Errorf("Wait did not return quickly on context deadline: %v", elapsed)
	}
}

// TestBurst verifies that with 10 RPS (burst=10), the first 10 Waits complete
// near-instantly, while the 11th takes approximately 100ms.
func TestBurst(t *testing.T) {
	t.Parallel()
	lim := New(10) // burst = 10
	ctx := context.Background()

	// First 10 should drain the burst bucket immediately.
	burstStart := time.Now()
	for i := 0; i < 10; i++ {
		if err := lim.Wait(ctx); err != nil {
			t.Fatalf("burst Wait %d: %v", i, err)
		}
	}
	burstElapsed := time.Since(burstStart)
	if burstElapsed > 100*time.Millisecond {
		t.Errorf("first 10 (burst) took too long: %v", burstElapsed)
	}

	// 11th should block for roughly one token period (~100ms at 10 RPS).
	eleventhStart := time.Now()
	if err := lim.Wait(ctx); err != nil {
		t.Fatalf("11th Wait: %v", err)
	}
	eleventhElapsed := time.Since(eleventhStart)
	if eleventhElapsed < 50*time.Millisecond {
		t.Errorf("11th Wait returned too quickly (%v); expected ~100ms", eleventhElapsed)
	}
}
