package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"payment-service/internal/config"
	"payment-service/internal/database"
	httpapi "payment-service/internal/http"
	"payment-service/internal/http/middleware"
	"payment-service/internal/metrics"
	"payment-service/internal/payment"
	"payment-service/internal/security"
	"payment-service/internal/webhook"
	"payment-service/internal/worker"
	"payment-service/migrations"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	cfg, err := config.LoadFromEnv()
	if err != nil {
		logger.Error("failed to load configuration", slog.String("error", err.Error()))
		os.Exit(1)
	}

	keyRing, err := security.NewKeyRing(cfg.WebhookEncryptionKeys, cfg.WebhookEncryptionKeyVersion)
	if err != nil {
		logger.Error("failed to initialize encryption keyring", slog.String("error", err.Error()))
		os.Exit(1)
	}

	intakeCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	pool, err := database.NewPoolWithConfig(intakeCtx, database.PoolConfig{
		DatabaseURL:      cfg.DatabaseURL,
		MaxConns:         cfg.DBMaxConns,
		MinConns:         cfg.DBMinConns,
		AcquireTimeout:   cfg.DBAcquireTimeout,
		StatementTimeout: cfg.DBStatementTimeout,
		LockTimeout:      cfg.DBLockTimeout,
	})
	if err != nil {
		logger.Error("failed to connect to PostgreSQL", slog.String("error", err.Error()))
		os.Exit(1)
	}
	defer pool.Close()

	if err := database.RunMigrations(intakeCtx, pool, migrations.FS); err != nil {
		logger.Error("failed to run database migrations", slog.String("error", err.Error()))
		os.Exit(1)
	}

	reg := metrics.NewRegistry()
	paymentRepo := payment.NewPostgresRepositoryWithTimeout(pool, cfg.DBQueryTimeout)
	webhookRepo := webhook.NewPostgresRepositoryWithTimeout(pool, cfg.DBQueryTimeout)

	ssrfValidator := webhook.NewValidator(webhook.SSRFConfig{
		AllowInsecureHTTP: cfg.WebhookAllowInsecureHTTP,
		AllowPrivateIPs:   cfg.WebhookAllowPrivateIPs,
	})

	var processor payment.PaymentProcessor
	if cfg.PaymentProcessorMode == config.ProcessorModeMock {
		mockProc, procErr := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
			MinDuration:               cfg.PaymentMockMinDuration,
			MaxDuration:               cfg.PaymentMockMaxDuration,
			EnableReferenceDirectives: true,
		})
		if procErr != nil {
			logger.Error("failed to configure mock processor", slog.String("error", procErr.Error()))
			os.Exit(1)
		}
		processor = mockProc
	} else {
		processor = payment.UnconfiguredRealProcessor{}
	}

	paymentSvc := payment.NewServiceWithOptions(paymentRepo, ssrfValidator, logger, payment.ServiceOptions{
		RequireIdempotencyKey: cfg.RequireIdempotencyKey,
		WebhookMaxAttempts:    cfg.WebhookMaxAttempts,
		Metrics:               reg,
	})
	paymentPool := worker.NewPool(paymentRepo, processor, worker.Config{
		WorkerCount:         cfg.PaymentWorkerCount,
		PollInterval:        cfg.PaymentPollInterval,
		RecoveryInterval:    5 * time.Second,
		LeaseDuration:       cfg.PaymentJobLease,
		ProcessorTimeout:    cfg.PaymentProcessorTimeout,
		MinExpectedDuration: 4000 * time.Millisecond,
		MaxExpectedDuration: 5000 * time.Millisecond,
		WebhookMaxAttempts:  cfg.WebhookMaxAttempts,
		Metrics:             reg,
	}, logger)

	dispatcher := webhook.NewDispatcherWithKeyRing(webhookRepo, keyRing, ssrfValidator, webhook.DispatcherConfig{
		WorkerCount:         cfg.WebhookWorkerCount,
		PollInterval:        cfg.WebhookPollInterval,
		RecoveryInterval:    5 * time.Second,
		LeaseDuration:       cfg.WebhookJobLease,
		HTTPTimeout:         cfg.WebhookHTTPTimeout,
		MaxAttempts:         cfg.WebhookMaxAttempts,
		BaseBackoff:         cfg.WebhookBaseBackoff,
		MaxBackoff:          cfg.WebhookMaxBackoff,
		AllowInsecureHTTP:   cfg.WebhookAllowInsecureHTTP,
		AllowPrivateIPs:     cfg.WebhookAllowPrivateIPs,
		CaptureResponseBody: cfg.WebhookCaptureResponseBody,
		Metrics:             reg,
	}, logger)

	paymentSvc.SetOnQueuedCallback(paymentPool.Notify)
	paymentPool.SetOutboxNotifier(dispatcher.Notify)

	rateLimiter := middleware.NewRateLimiter(middleware.RateLimitConfig{
		UnauthRPS:      cfg.RateLimitUnauthRPS,
		UnauthBurst:    cfg.RateLimitUnauthBurst,
		ClientRPS:      cfg.RateLimitClientRPS,
		ClientBurst:    cfg.RateLimitClientBurst,
		TrustedProxies: cfg.TrustedProxies,
		Metrics:        reg,
	})

	router := httpapi.NewRouterWithOptions(logger, paymentRepo, paymentSvc, webhookRepo, pool, httpapi.RouterOptions{
		MaxPaymentBodyBytes: cfg.MaxPaymentBodyBytes,
		RateLimiter:         rateLimiter,
		Metrics:             reg,
		MetricsEnabled:      cfg.MetricsEnabled,
		MetricsBearerToken:  cfg.MetricsBearerToken,
		Pool:                pool,
	})
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	drainCtx, cancelDrain := context.WithCancel(context.Background())
	defer cancelDrain()

	var bgWG sync.WaitGroup
	bgWG.Add(2)
	go func() {
		defer bgWG.Done()
		paymentPool.RunWithDrain(intakeCtx, drainCtx)
	}()
	go func() {
		defer bgWG.Done()
		dispatcher.RunWithDrain(intakeCtx, drainCtx)
	}()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("starting payment API server",
			slog.String("addr", cfg.HTTPAddr),
			slog.String("env", cfg.AppEnv),
			slog.String("processor_mode", cfg.PaymentProcessorMode),
			slog.Int("active_key_version", int(cfg.WebhookEncryptionKeyVersion)),
			slog.Int("db_max_conns", int(cfg.DBMaxConns)),
		)
		if listenErr := srv.ListenAndServe(); listenErr != nil && !errors.Is(listenErr, http.ErrServerClosed) {
			errCh <- listenErr
		}
		close(errCh)
	}()

	select {
	case <-intakeCtx.Done():
		logger.Info("shutdown signal received; stopping new intake and draining active work",
			slog.Duration("shutdown_timeout", cfg.ShutdownTimeout),
		)
	case listenErr := <-errCh:
		if listenErr != nil {
			logger.Error("http server terminated unexpectedly", slog.String("error", listenErr.Error()))
		}
		stopSignals()
	}

	// Allow active payments and webhooks up to ShutdownTimeout to finish cleanly before cancelling drainCtx.
	drainTimer := time.AfterFunc(cfg.ShutdownTimeout, func() {
		logger.Warn("graceful drain timeout reached; cancelling remaining in-flight operations")
		cancelDrain()
	})
	defer drainTimer.Stop()

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancelShutdown()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("http server shutdown error", slog.String("error", err.Error()))
	}

	waitDone := make(chan struct{})
	go func() {
		bgWG.Wait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
		logger.Info("all background workers drained cleanly")
	case <-time.After(cfg.ShutdownTimeout + 2*time.Second):
		logger.Error("timed out waiting for background worker goroutines to exit")
	}

	logger.Info("payment service stopped cleanly")
}
