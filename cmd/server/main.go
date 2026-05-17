// Command server is the main payment-queueing service binary.
// It loads configuration from environment variables, starts an HTTP server,
// and performs a graceful shutdown on SIGINT or SIGTERM.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/alejodeltoro/yuno-paygate/internal/api"
	"github.com/alejodeltoro/yuno-paygate/internal/breaker"
	"github.com/alejodeltoro/yuno-paygate/internal/config"
	"github.com/alejodeltoro/yuno-paygate/internal/idempotency"
	"github.com/alejodeltoro/yuno-paygate/internal/psp"
	"github.com/alejodeltoro/yuno-paygate/internal/queue"
	"github.com/alejodeltoro/yuno-paygate/internal/ratelimit"
)

func main() {
	startTime := time.Now()

	cfg := config.Load()

	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	slog.Info("starting payment queueing service", "port", cfg.Port)

	// Wire dependencies.
	registry := idempotency.NewRegistry(time.Duration(cfg.IdempotencyTTLSeconds) * time.Second)
	q := queue.New(cfg.QueueCapacity)
	pspClient := psp.NewClient(cfg.PSPURL, cfg.PSPTimeoutMS)
	limiter := ratelimit.New(cfg.RateRPS)

	// Circuit breaker: use configured threshold and cooldown.
	b := breaker.New(cfg.BreakerThreshold, time.Duration(cfg.BreakerCooldownSeconds)*time.Second)

	pool := queue.NewWorkerPoolWithBreaker(q, registry, limiter, pspClient, cfg.WorkerConcurrency, b)

	router := api.NewRouter(&cfg, registry, q, b, startTime)

	srv := &http.Server{
		Addr:    ":" + cfg.Port,
		Handler: router,
	}

	// Signal context: cancelled on SIGINT or SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Start worker pool. Workers run until workerCtx is cancelled.
	workerCtx, workerCancel := context.WithCancel(context.Background())
	pool.Start(workerCtx)

	// Start TTL sweep goroutine (60s interval).
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				registry.Sweep()
			case <-workerCtx.Done():
				return
			}
		}
	}()

	go func() {
		slog.Info("server starting", "port", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "err", err)
			os.Exit(1)
		}
	}()

	// Block until signal received.
	<-ctx.Done()
	slog.Info("shutdown signal received")

	// Give in-flight requests up to DrainTimeoutSeconds to finish.
	shutdownCtx, cancel := context.WithTimeout(
		context.Background(),
		time.Duration(cfg.DrainTimeoutSeconds)*time.Second,
	)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("graceful shutdown failed", "err", err)
	}

	// Cancel workers after HTTP server drains, then wait for all in-flight
	// jobs to call SetTerminal before the process exits.
	workerCancel()
	pool.Wait()
	slog.Info("all workers drained")
	slog.Info("server stopped")
}
