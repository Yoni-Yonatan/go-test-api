package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"server/auth"
	"server/models"
	"server/routes"
	"server/store"
	"server/webhook"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	store := store.NewMemoryStore()
	webhookDispatcher := webhook.NewDispatcher()
	merchantStore := auth.NewMerchantStore()

	// Create default merchant for testing
	defaultMerchant := &models.Merchant{
		ID:          "merchant_001",
		Name:        "Test Merchant",
		APITokenHash: "chapa_test_token_12345", // This will be hashed
		CallbackURL: "http://localhost:8081/webhook",
		Active:      true,
	}
	merchantStore.Create(defaultMerchant)

	mux := routes.NewRouter(store, webhookDispatcher, merchantStore, logger)

	srv := &http.Server{
		Addr:              ":8080",
		Handler:           loggingMiddleware(logger, mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		logger.Info("starting payment API server", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server error", "error", err)
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown error", "error", err)
	}
	logger.Info("server stopped")
}

func loggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		logger.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status   int
	wroteHdr bool
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.wroteHdr = true
	r.ResponseWriter.WriteHeader(code)
}