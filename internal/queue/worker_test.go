package queue

import (
	"context"
	"testing"
	"time"

	"github.com/alejodeltoro/yuno-paygate/internal/idempotency"
	"github.com/alejodeltoro/yuno-paygate/internal/psp"
	"github.com/alejodeltoro/yuno-paygate/internal/ratelimit"
)

// newTestPool creates a WorkerPool wired with real (but minimal) dependencies
// suitable for unit tests. The PSP client points at an empty URL; workers exit
// via context cancellation before reaching it in these tests.
func newTestPool(t *testing.T, q *Queue, concurrency int) *WorkerPool {
	t.Helper()
	reg := idempotency.NewRegistry(10 * time.Minute)
	lim := ratelimit.New(1000) // high rate so limiter never blocks in tests
	client := psp.NewClient("http://127.0.0.1:0/authorize", 100)
	return NewWorkerPool(q, reg, lim, client, concurrency)
}

// TestWorkerPoolWaitDrainsOnCancel verifies that cancelling the worker context
// causes all goroutines to exit and pool.Wait() returns promptly.
func TestWorkerPoolWaitDrainsOnCancel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		concurrency int
	}{
		{"single worker drains", 1},
		{"multiple workers drain", 4},
		{"many workers drain", 16},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			q := New(100)
			pool := newTestPool(t, q, tt.concurrency)

			ctx, cancel := context.WithCancel(context.Background())

			pool.Start(ctx)

			// Cancel immediately — workers should exit from Dequeue's ctx.Done path.
			cancel()

			// Wait must return within a reasonable timeout; otherwise workers leaked.
			done := make(chan struct{})
			go func() {
				pool.Wait()
				close(done)
			}()

			select {
			case <-done:
				// success
			case <-time.After(2 * time.Second):
				t.Errorf("pool.Wait() did not return after context cancellation (concurrency=%d)", tt.concurrency)
			}
		})
	}
}

// TestWorkerPoolWaitBlocksUntilDone verifies that Wait blocks while workers are
// active (queue has a job and ctx is not yet cancelled) and returns only after
// cancellation.
func TestWorkerPoolWaitBlocksUntilDone(t *testing.T) {
	t.Parallel()

	q := New(10)
	pool := newTestPool(t, q, 2)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	pool.Start(ctx)

	// Wait should not have returned yet (workers are blocking on Dequeue).
	waitReturned := make(chan struct{})
	go func() {
		pool.Wait()
		close(waitReturned)
	}()

	// Give the goroutine a moment to potentially (incorrectly) return early.
	select {
	case <-waitReturned:
		t.Fatal("pool.Wait() returned before context was cancelled")
	case <-time.After(50 * time.Millisecond):
		// expected: Wait is still blocking
	}

	// Now cancel and expect Wait to finish.
	cancel()
	select {
	case <-waitReturned:
		// success
	case <-time.After(2 * time.Second):
		t.Fatal("pool.Wait() did not return after cancel")
	}
}
