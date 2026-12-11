package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/api"
	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/btcpay"
	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/config"
	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/metrics"
	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/storage"
)

func main() {
	// Setup structured logging
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	slog.Info("starting cloistr-me")

	// Load configuration
	cfg, err := config.Load()
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	// Initialize storage backend
	store, err := storage.New(cfg.Database)
	if err != nil {
		slog.Error("failed to initialize storage", "error", err)
		os.Exit(1)
	}
	// Closing the pool on the way out has nothing to report to: the process is
	// exiting either way.
	defer func() { _ = store.Close() }()

	// Initialize metrics
	metrics.Init()

	// Initialize HTTP API handler
	handler := api.NewHandler(cfg, store)

	// Return the credit of orders that never got an invoice (the process
	// stopped in between), once that invoice would have expired.
	go sweepAbandonedOrders(store)

	// Used NIP-98 events are kept a few minutes; drop the expired ones.
	go func() {
		for ; ; time.Sleep(10 * time.Minute) {
			if n, err := store.PruneNIP98Events(context.Background()); err != nil {
				slog.Warn("prune used NIP-98 events failed", "error", err)
			} else if n > 0 {
				slog.Debug("pruned used NIP-98 events", "count", n)
			}
		}
	}()

	// Create router
	router := handler.Router()

	// Create HTTP server
	server := &http.Server{
		Addr:         cfg.Server.Address,
		Handler:      router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Start HTTP server in goroutine
	go func() {
		slog.Info("starting HTTP server", "address", cfg.Server.Address)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("HTTP server error", "error", err)
			os.Exit(1)
		}
	}()

	// Wait for shutdown signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	slog.Info("shutting down...")

	// Graceful shutdown with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		slog.Error("server shutdown error", "error", err)
	}

	slog.Info("shutdown complete")
}

// abandonedOrderAge is how long an order may go without an invoice before its
// credit is returned: the invoice lifetime, plus a margin.
const abandonedOrderAge = btcpay.InvoiceExpirationMinutes*time.Minute + 15*time.Minute

// sweepAbandonedOrders runs ReturnAbandonedOrderCredits at start and every
// 10 minutes. The process exits without stopping it.
func sweepAbandonedOrders(store *storage.Storage) {
	sweep := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		n, sats, err := store.ReturnAbandonedOrderCredits(ctx, abandonedOrderAge)
		if n > 0 {
			slog.Info("returned credit of orders with no invoice", "orders", n, "amount_sats", sats)
		}
		if err != nil {
			slog.Error("failed to return credit of orders with no invoice", "error", err)
		}
	}
	sweep()
	for range time.Tick(10 * time.Minute) {
		sweep()
	}
}
