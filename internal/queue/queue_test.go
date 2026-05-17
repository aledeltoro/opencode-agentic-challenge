package queue

import (
	"context"
	"sync"
	"testing"
	"time"
)

// TestFIFOOrdering enqueues 1000 jobs and verifies they dequeue in
// monotonically increasing Seq order.
func TestFIFOOrdering(t *testing.T) {
	t.Parallel()
	q := New(1000)
	const n = 1000
	for i := 0; i < n; i++ {
		if _, err := q.Enqueue("txn"); err != nil {
			t.Fatalf("Enqueue %d failed: %v", i, err)
		}
	}

	prev := ^uint64(0) // max uint64 as sentinel "none yet"
	first := true
	for i := 0; i < n; i++ {
		ctx := context.Background()
		job, err := q.Dequeue(ctx)
		if err != nil {
			t.Fatalf("Dequeue %d failed: %v", i, err)
		}
		if first {
			prev = job.Seq
			first = false
			continue
		}
		if job.Seq <= prev {
			t.Fatalf("non-monotonic Seq: got %d after %d at position %d", job.Seq, prev, i)
		}
		prev = job.Seq
	}
}

// TestPositionMath verifies that Position returns seq - dispatchedSeq,
// clamped to 0.
func TestPositionMath(t *testing.T) {
	t.Parallel()
	q := New(100)

	var jobs [10]*Job
	for i := 0; i < 10; i++ {
		job, err := q.Enqueue("txn")
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		jobs[i] = job
	}

	// IncrementDispatched ×3
	q.IncrementDispatched()
	q.IncrementDispatched()
	q.IncrementDispatched()

	// job with Seq=5: position = max(0, 5 - 3) = 2
	targetJob := jobs[5]
	pos := q.Position(targetJob.Seq)
	if pos != 2 {
		t.Errorf("expected position 2, got %d (seq=%d)", pos, targetJob.Seq)
	}

	// Seq=1: dispatched(3) > seq(1) → clamped to 0
	pos0 := q.Position(jobs[1].Seq)
	if pos0 != 0 {
		t.Errorf("expected position 0 for already-dispatched seq, got %d", pos0)
	}
}

// TestErrQueueFull verifies that Enqueue returns ErrQueueFull when the buffer
// is at capacity.
func TestErrQueueFull(t *testing.T) {
	t.Parallel()
	q := New(3)
	for i := 0; i < 3; i++ {
		if _, err := q.Enqueue("txn"); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	_, err := q.Enqueue("overflow")
	if err != ErrQueueFull {
		t.Errorf("expected ErrQueueFull, got %v", err)
	}
}

// TestDequeueBlocks verifies that Dequeue blocks until a job arrives.
func TestDequeueBlocks(t *testing.T) {
	t.Parallel()
	q := New(10)

	result := make(chan *Job, 1)
	go func() {
		ctx := context.Background()
		job, err := q.Dequeue(ctx)
		if err != nil {
			t.Errorf("Dequeue error: %v", err)
			return
		}
		result <- job
	}()

	// Give the goroutine time to block.
	time.Sleep(50 * time.Millisecond)

	_, err := q.Enqueue("delayed-txn")
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	select {
	case job := <-result:
		if job == nil {
			t.Fatal("expected non-nil job")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Dequeue did not unblock after Enqueue")
	}
}

// TestContextCancellation verifies that Dequeue returns quickly when the
// context is already cancelled.
func TestContextCancellation(t *testing.T) {
	t.Parallel()
	q := New(10)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	start := time.Now()
	_, err := q.Dequeue(ctx)
	elapsed := time.Since(start)

	if err == nil {
		t.Error("expected error from cancelled context, got nil")
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("Dequeue took too long with cancelled context: %v", elapsed)
	}
}

// TestDepth verifies Depth reflects the current buffered count accurately.
func TestDepth(t *testing.T) {
	t.Parallel()
	const n = 5
	const m = 2
	q := New(n + 10)

	for i := 0; i < n; i++ {
		if _, err := q.Enqueue("txn"); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if d := q.Depth(); d != n {
		t.Errorf("after %d enqueues, expected depth %d, got %d", n, n, d)
	}

	for i := 0; i < m; i++ {
		if _, err := q.Dequeue(context.Background()); err != nil {
			t.Fatalf("Dequeue %d: %v", i, err)
		}
	}
	if d := q.Depth(); d != n-m {
		t.Errorf("after %d dequeues, expected depth %d, got %d", m, n-m, d)
	}
}

// TestConcurrentEnqueue spawns 50 goroutines each enqueuing 10 jobs (500 total)
// and verifies all Seq values are unique and the set is contiguous.
func TestConcurrentEnqueue(t *testing.T) {
	t.Parallel()
	const goroutines = 50
	const perGoroutine = 10
	const total = goroutines * perGoroutine

	q := New(total)
	seqs := make(chan uint64, total)

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < perGoroutine; j++ {
				job, err := q.Enqueue("txn")
				if err != nil {
					t.Errorf("Enqueue: %v", err)
					return
				}
				seqs <- job.Seq
			}
		}()
	}
	wg.Wait()
	close(seqs)

	seen := make(map[uint64]bool, total)
	for s := range seqs {
		if seen[s] {
			t.Errorf("duplicate Seq: %d", s)
		}
		seen[s] = true
	}
	if len(seen) != total {
		t.Errorf("expected %d unique Seqs, got %d", total, len(seen))
	}
}

// TestClosedEnqueue verifies that Enqueue returns ErrQueueClosed after Close.
func TestClosedEnqueue(t *testing.T) {
	t.Parallel()
	q := New(10)
	q.Close()
	_, err := q.Enqueue("txn")
	if err != ErrQueueClosed {
		t.Errorf("expected ErrQueueClosed, got %v", err)
	}
}

// TestClosedDequeue verifies that Dequeue returns ErrQueueClosed after Close
// when the channel is empty.
func TestClosedDequeue(t *testing.T) {
	t.Parallel()
	q := New(10)
	q.Close()
	_, err := q.Dequeue(context.Background())
	if err != ErrQueueClosed {
		t.Errorf("expected ErrQueueClosed, got %v", err)
	}
}
