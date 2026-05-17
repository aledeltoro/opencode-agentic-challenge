package queue

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/alejodeltoro/yuno-paygate/internal/breaker"
	"github.com/alejodeltoro/yuno-paygate/internal/idempotency"
	"github.com/alejodeltoro/yuno-paygate/internal/metrics"
	"github.com/alejodeltoro/yuno-paygate/internal/psp"
	"github.com/alejodeltoro/yuno-paygate/internal/ratelimit"
)

// WorkerPool manages a fixed number of goroutines that drain the queue,
// apply rate-limiting, and call the PSP for each job.
type WorkerPool struct {
	queue       *Queue
	registry    *idempotency.Registry
	limiter     *ratelimit.Limiter
	pspClient   *psp.Client
	concurrency int
	breaker     *breaker.Breaker // nil = no circuit breaker
	wg          sync.WaitGroup
}

// NewWorkerPool creates a WorkerPool without a circuit breaker. Start must be
// called to launch goroutines.
func NewWorkerPool(
	q *Queue,
	reg *idempotency.Registry,
	lim *ratelimit.Limiter,
	pspClient *psp.Client,
	concurrency int,
) *WorkerPool {
	return &WorkerPool{
		queue:       q,
		registry:    reg,
		limiter:     lim,
		pspClient:   pspClient,
		concurrency: concurrency,
	}
}

// NewWorkerPoolWithBreaker creates a WorkerPool with a circuit breaker. Start
// must be called to launch goroutines.
func NewWorkerPoolWithBreaker(
	q *Queue,
	reg *idempotency.Registry,
	lim *ratelimit.Limiter,
	pspClient *psp.Client,
	concurrency int,
	b *breaker.Breaker,
) *WorkerPool {
	return &WorkerPool{
		queue:       q,
		registry:    reg,
		limiter:     lim,
		pspClient:   pspClient,
		concurrency: concurrency,
		breaker:     b,
	}
}

// Start launches concurrency worker goroutines. Each goroutine runs until ctx
// is cancelled or the queue is closed. The WaitGroup is incremented before
// launching so that Wait() blocks until all workers have exited.
func (p *WorkerPool) Start(ctx context.Context) {
	p.wg.Add(p.concurrency)
	for i := 0; i < p.concurrency; i++ {
		go p.runWorker(ctx)
	}
}

// Wait blocks until all worker goroutines launched by Start have returned.
// Call this after cancelling the worker context to drain in-flight jobs before
// exiting the process.
func (p *WorkerPool) Wait() {
	p.wg.Wait()
}

// runWorker is the inner loop executed by each goroutine.
func (p *WorkerPool) runWorker(ctx context.Context) {
	defer p.wg.Done()
	for {
		job, err := p.queue.Dequeue(ctx)
		if err != nil {
			// ctx cancelled or queue closed — exit cleanly.
			return
		}

		// Count every dequeued job as received by the worker.
		metrics.Global.TotalReceived.Add(1)

		p.queue.IncrementDispatched()
		p.registry.SetProcessing(job.TxnID, time.Now())

		// Apply rate limit before calling PSP.
		if err := p.limiter.Wait(ctx); err != nil {
			// Shutdown mid-wait: mark the job as failed with "shutdown" category.
			p.registry.SetTerminal(job.TxnID, &idempotency.PSPResult{
				Status:        "error",
				ErrorCategory: "shutdown",
				CompletedAt:   time.Now(),
			})
			metrics.Global.Failed.Add(1)
			return
		}

		// Read payment details from registry.
		rec := p.registry.Get(job.TxnID)
		if rec == nil {
			// Record was rolled back or expired; skip.
			continue
		}

		authReq := psp.AuthRequest{
			TransactionID:     job.TxnID,
			Amount:            rec.Amount,
			Currency:          rec.Currency,
			CustomerReference: rec.CustomerID,
		}

		// Call the PSP, optionally protected by the circuit breaker.
		var resp psp.AuthResponse
		var pspErr error

		if p.breaker != nil {
			breakerErr := p.breaker.Execute(func() error {
				resp, pspErr = p.pspClient.Authorize(ctx, authReq)
				return pspErr
			})
			if errors.Is(breakerErr, breaker.ErrCircuitOpen) {
				// Circuit is open: mark job failed without attempting a PSP call.
				p.registry.SetTerminal(job.TxnID, &idempotency.PSPResult{
					Status:        "error",
					ErrorCategory: "circuit_open",
					CompletedAt:   time.Now(),
				})
				metrics.Global.Failed.Add(1)
				continue
			}
			// pspErr is set by the closure; fall through to normal result handling.
		} else {
			resp, pspErr = p.pspClient.Authorize(ctx, authReq)
		}

		result := buildPSPResult(resp, pspErr)
		p.registry.SetTerminal(job.TxnID, result)

		// Update metrics based on terminal result.
		if result.Status == "approved" || result.Status == "declined" {
			metrics.Global.Completed.Add(1)
		} else {
			metrics.Global.Failed.Add(1)
		}
	}
}

// buildPSPResult converts an (AuthResponse, error) pair from the PSP client
// into an idempotency.PSPResult suitable for registry.SetTerminal.
//
//   - err == nil → approved or declined (StateCompleted in registry)
//   - *psp.PSPError → error with category (StateFailed in registry)
func buildPSPResult(resp psp.AuthResponse, err error) *idempotency.PSPResult {
	if err == nil {
		return &idempotency.PSPResult{
			Status:        resp.Status,
			PSPReference:  resp.PSPReference,
			DeclineReason: resp.DeclineReason,
			CompletedAt:   resp.ProcessedAt,
		}
	}

	pspErr, ok := err.(*psp.PSPError)
	if ok {
		return &idempotency.PSPResult{
			Status:        "error",
			ErrorCategory: pspErr.Category,
			CompletedAt:   time.Now(),
		}
	}

	// Unexpected error type — treat as generic psp_error.
	return &idempotency.PSPResult{
		Status:        "error",
		ErrorCategory: "psp_error",
		CompletedAt:   time.Now(),
	}
}
