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
	"github.com/alejodeltoro/yuno-paygate/internal/config"
)

func main() {
	cfg := config.Load()

	// Use structured JSON logging for easy parsing in production/CI.
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	router := api.NewRouter(&cfg)

	srv := &http.Server{
		Addr:    ":" + cfg.Port,
		Handler: router,
	}

	// Signal context: cancelled on SIGINT or SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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
	slog.Info("server stopped")
}
