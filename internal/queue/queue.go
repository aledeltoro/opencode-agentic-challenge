// Package queue provides a bounded, thread-safe FIFO job queue backed by a
// buffered channel. Jobs are assigned monotonically increasing sequence numbers
// so callers can track queue position.
package queue

import (
	"context"
	"errors"
	"sync/atomic"
)

// ErrQueueFull is returned by Enqueue when the channel buffer is at capacity.
var ErrQueueFull = errors.New("queue full")

// ErrQueueClosed is returned by Dequeue (and Enqueue) after Close is called.
var ErrQueueClosed = errors.New("queue closed")

// Job is a unit of work pulled off the queue by a worker.
type Job struct {
	// TxnID is the payment transaction identifier.
	TxnID string
	// Seq is the monotonically increasing sequence number assigned at enqueue time.
	Seq uint64
}

// Queue is a bounded, thread-safe FIFO queue of payment jobs.
type Queue struct {
	ch            chan *Job
	nextSeq       atomic.Uint64
	dispatchedSeq atomic.Uint64
	closed        atomic.Bool
}

// New creates a Queue with the given channel buffer capacity.
func New(capacity int) *Queue {
	return &Queue{
		ch: make(chan *Job, capacity),
	}
}

// Enqueue adds a new job for txnID. It assigns a monotonically increasing Seq.
// Returns ErrQueueFull if the channel buffer is at capacity (non-blocking).
// Returns ErrQueueClosed if the queue has been closed.
func (q *Queue) Enqueue(txnID string) (*Job, error) {
	if q.closed.Load() {
		return nil, ErrQueueClosed
	}

	seq := q.nextSeq.Add(1) - 1 // 0-based: first job gets seq=0
	job := &Job{TxnID: txnID, Seq: seq}

	select {
	case q.ch <- job:
		return job, nil
	default:
		return nil, ErrQueueFull
	}
}

// Dequeue blocks until a job is available or ctx is cancelled.
// Returns ErrQueueClosed if the queue has been closed and the channel is drained.
func (q *Queue) Dequeue(ctx context.Context) (*Job, error) {
	select {
	case job, ok := <-q.ch:
		if !ok {
			return nil, ErrQueueClosed
		}
		return job, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Position returns the estimated position of a job in the queue.
// position = max(0, job.Seq - dispatchedSeq)
// Workers call IncrementDispatched immediately before limiter.Wait so that
// position 0 means "being processed right now".
func (q *Queue) Position(seq uint64) int {
	dispatched := q.dispatchedSeq.Load()
	if seq <= dispatched {
		return 0
	}
	return int(seq - dispatched)
}

// IncrementDispatched is called by a worker just before it calls limiter.Wait.
// This advances the dispatched counter so position queries reflect the new state.
func (q *Queue) IncrementDispatched() {
	q.dispatchedSeq.Add(1)
}

// Depth returns the current number of items buffered in the channel.
func (q *Queue) Depth() int {
	return len(q.ch)
}

// Close closes the queue channel. Blocked Dequeue calls will drain remaining
// jobs and then return ErrQueueClosed for subsequent calls.
func (q *Queue) Close() {
	if q.closed.CompareAndSwap(false, true) {
		close(q.ch)
	}
}
