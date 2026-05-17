package queue

import (
	"context"
	"sync"
	"time"

	"github.com/alejodeltoro/yuno-paygate/internal/idempotency"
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
	wg          sync.WaitGroup
}

// NewWorkerPool creates a WorkerPool. Start must be called to launch goroutines.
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
			return
		}

		// Read payment details from registry.
		rec := p.registry.Get(job.TxnID)
		if rec == nil {
			// Record was rolled back or expired; skip.
			continue
		}

		// Call the PSP.
		resp, pspErr := p.pspClient.Authorize(ctx, psp.AuthRequest{
			TransactionID:     job.TxnID,
			Amount:            rec.Amount,
			Currency:          rec.Currency,
			CustomerReference: rec.CustomerID,
		})

		result := buildPSPResult(resp, pspErr)
		p.registry.SetTerminal(job.TxnID, result)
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
