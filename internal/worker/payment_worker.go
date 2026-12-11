package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"payment-service/internal/id"
	"payment-service/internal/metrics"
	"payment-service/internal/payment"
)

// Config controls background payment worker pool concurrency, outbox defaults, and SLA monitoring.
type Config struct {
	WorkerCount         int
	PollInterval        time.Duration
	RecoveryInterval    time.Duration
	LeaseDuration       time.Duration
	ProcessorTimeout    time.Duration
	MinExpectedDuration time.Duration
	MaxExpectedDuration time.Duration
	WebhookMaxAttempts  int
	Metrics             *metrics.Registry
}

// Pool coordinates durable PostgreSQL-backed payment processing workers and lease recovery.
type Pool struct {
	repo       payment.Repository
	processor  payment.PaymentProcessor
	cfg        Config
	logger     *slog.Logger
	instanceID string
	notifyCh   chan struct{}
	onOutbox   func()
}

// NewPool constructs a payment worker pool with a globally unique process instance prefix.
func NewPool(repo payment.Repository, processor payment.PaymentProcessor, cfg Config, logger *slog.Logger) *Pool {
	if cfg.WorkerCount <= 0 {
		cfg.WorkerCount = 4
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 100 * time.Millisecond
	}
	if cfg.RecoveryInterval <= 0 {
		cfg.RecoveryInterval = 5 * time.Second
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = 30 * time.Second
	}
	if cfg.ProcessorTimeout <= 0 {
		cfg.ProcessorTimeout = 12 * time.Second
	}
	if cfg.MinExpectedDuration <= 0 {
		cfg.MinExpectedDuration = 4000 * time.Millisecond
	}
	if cfg.MaxExpectedDuration <= 0 {
		cfg.MaxExpectedDuration = 5000 * time.Millisecond
	}
	if cfg.WebhookMaxAttempts <= 0 {
		cfg.WebhookMaxAttempts = 5
	}
	if logger == nil {
		logger = slog.Default()
	}

	return &Pool{
		repo:       repo,
		processor:  processor,
		cfg:        cfg,
		logger:     logger,
		instanceID: buildWorkerInstanceID(),
		notifyCh:   make(chan struct{}, 1),
	}
}

func buildWorkerInstanceID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "node"
	}
	if len(host) > 24 {
		host = host[:24]
	}
	uid, err := id.New()
	if err != nil {
		return host
	}
	return fmt.Sprintf("%s-%s", host, uid[:8])
}

// SetOutboxNotifier registers a non-blocking callback invoked whenever a final payment
// commits an outbox webhook event.
func (p *Pool) SetOutboxNotifier(fn func()) {
	p.onOutbox = fn
}

// Notify wakes an idle worker to check for newly queued jobs without waiting for PollInterval.
func (p *Pool) Notify() {
	select {
	case p.notifyCh <- struct{}{}:
	default:
	}
}

// Run starts lease recovery and worker goroutines using a single lifecycle context.
func (p *Pool) Run(ctx context.Context) {
	p.RunWithDrain(ctx, ctx)
}

// RunWithDrain stops claiming new jobs when intakeCtx cancels while allowing already
// executing payments to finish cleanly up to drainCtx's deadline.
func (p *Pool) RunWithDrain(intakeCtx, drainCtx context.Context) {
	p.runRecoverySweep(intakeCtx)

	var wg sync.WaitGroup
	wg.Add(p.cfg.WorkerCount + 1)

	go func() {
		defer wg.Done()
		p.recoveryLoop(intakeCtx)
	}()

	for i := 0; i < p.cfg.WorkerCount; i++ {
		workerID := fmt.Sprintf("%s-pay-%d", p.instanceID, i+1)
		go func(id string) {
			defer wg.Done()
			p.workerLoop(intakeCtx, drainCtx, id)
		}(workerID)
	}

	wg.Wait()
}

func (p *Pool) recoveryLoop(ctx context.Context) {
	ticker := time.NewTicker(p.cfg.RecoveryInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.runRecoverySweep(ctx)
		}
	}
}

func (p *Pool) runRecoverySweep(ctx context.Context) {
	recoverCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	recovered, err := p.repo.RecoverExpiredJobs(recoverCtx, time.Now().UTC())
	if err != nil {
		if ctx.Err() == nil {
			p.cfg.Metrics.IncPaymentWorkerError()
			p.logger.Error("recover expired payment jobs failed", slog.String("error", err.Error()))
		}
		return
	}
	if recovered > 0 {
		p.cfg.Metrics.AddExpiredPaymentLeases(recovered)
		p.logger.Warn("worker lease expired; moved in-flight payments to unknown", slog.Int64("count", recovered))
	}
}

func (p *Pool) workerLoop(intakeCtx, drainCtx context.Context, workerID string) {
	ticker := time.NewTicker(p.cfg.PollInterval)
	defer ticker.Stop()

	for {
		if intakeCtx.Err() != nil {
			return
		}

		processed, err := p.ProcessOneWithDrain(intakeCtx, drainCtx, workerID)
		if err != nil && intakeCtx.Err() == nil {
			p.cfg.Metrics.IncPaymentWorkerError()
			p.logger.Error("payment worker iteration failed",
				slog.String("worker_id", workerID),
				slog.String("error", err.Error()),
			)
		}
		if processed {
			continue
		}

		select {
		case <-intakeCtx.Done():
			return
		case <-p.notifyCh:
		case <-ticker.C:
		}
	}
}

// ProcessOne claims and processes at most one pending job under ctx.
func (p *Pool) ProcessOne(ctx context.Context, workerID string) (bool, error) {
	return p.ProcessOneWithDrain(ctx, ctx, workerID)
}

// ProcessOneWithDrain claims using intakeCtx (stopping new claims on shutdown) and
// runs PaymentProcessor under drainCtx so in-flight payments finish within grace period.
func (p *Pool) ProcessOneWithDrain(intakeCtx, drainCtx context.Context, workerID string) (bool, error) {
	if intakeCtx.Err() != nil {
		return false, nil
	}

	startedAt := time.Now().UTC()
	claimed, err := p.repo.ClaimNextJob(intakeCtx, workerID, p.cfg.LeaseDuration, startedAt)
	if err != nil {
		return false, err
	}
	if claimed == nil {
		return false, nil
	}

	p.cfg.Metrics.AddActivePaymentWorker(1)
	defer p.cfg.Metrics.AddActivePaymentWorker(-1)

	queueWait := startedAt.Sub(claimed.Payment.AcceptedAt)
	p.logger.Info("payment processing started",
		slog.String("payment_id", claimed.Payment.ID),
		slog.String("request_id", claimed.Payment.RequestID),
		slog.String("client_id", claimed.Payment.ClientID),
		slog.String("worker_id", workerID),
		slog.String("from_status", string(payment.StatusPending)),
		slog.String("to_status", string(payment.StatusProcessing)),
		slog.Int64("queue_wait_ms", queueWait.Milliseconds()),
	)

	procCtx, cancel := context.WithTimeout(drainCtx, p.cfg.ProcessorTimeout)
	res, procErr := p.processor.Process(procCtx, claimed.Payment)
	cancel()

	duration := time.Since(startedAt)
	if duration < 0 {
		duration = 0
	}
	durationMs := duration.Milliseconds()
	completedAt := startedAt.Add(duration).UTC()

	outcome, failCode, failReason := classifyOutcome(res, procErr)

	if outcome == payment.StatusSucceeded || outcome == payment.StatusFailed {
		if duration < p.cfg.MinExpectedDuration || duration > p.cfg.MaxExpectedDuration {
			p.logger.Warn("payment processing duration outside required 4000-5000ms window",
				slog.String("payment_id", claimed.Payment.ID),
				slog.String("request_id", claimed.Payment.RequestID),
				slog.String("client_id", claimed.Payment.ClientID),
				slog.Int64("processing_duration_ms", durationMs),
				slog.Int64("min_expected_ms", p.cfg.MinExpectedDuration.Milliseconds()),
				slog.Int64("max_expected_ms", p.cfg.MaxExpectedDuration.Milliseconds()),
				slog.String("outcome", string(outcome)),
			)
		}
	}

	var provRef *string
	if res.ProviderReference != "" {
		ref := res.ProviderReference
		provRef = &ref
	}

	var eventID string
	if outcome == payment.StatusSucceeded || outcome == payment.StatusFailed {
		var idErr error
		eventID, idErr = id.New()
		if idErr != nil {
			return true, fmt.Errorf("generate webhook event_id: %w", idErr)
		}
	}

	finalizeCtx, finalizeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer finalizeCancel()

	err = p.repo.FinalizePaymentWithOutbox(finalizeCtx, payment.FinalizeParams{
		PaymentID:             claimed.Payment.ID,
		WorkerID:              workerID,
		LeaseToken:            claimed.Job.LeaseToken,
		Outcome:               outcome,
		ProviderReference:     provRef,
		FailureCode:           failCode,
		FailureReason:         failReason,
		ProcessingCompletedAt: completedAt,
		ProcessingDurationMs:  durationMs,
		EventID:               eventID,
		EventCreatedAt:        completedAt,
		WebhookMaxAttempts:    p.cfg.WebhookMaxAttempts,
	})
	if err != nil {
		if errors.Is(err, payment.ErrStaleWorkerLease) {
			p.cfg.Metrics.IncPaymentWorkerError()
			p.logger.Warn("discarded stale worker completion after lease recovery",
				slog.String("payment_id", claimed.Payment.ID),
				slog.String("request_id", claimed.Payment.RequestID),
				slog.String("client_id", claimed.Payment.ClientID),
				slog.String("worker_id", workerID),
			)
			return true, nil
		}
		return true, err
	}

	p.cfg.Metrics.ObservePaymentCompleted(string(outcome), duration, queueWait)
	p.logger.Info("payment processing completed",
		slog.String("payment_id", claimed.Payment.ID),
		slog.String("request_id", claimed.Payment.RequestID),
		slog.String("client_id", claimed.Payment.ClientID),
		slog.String("worker_id", workerID),
		slog.String("from_status", string(payment.StatusProcessing)),
		slog.String("to_status", string(outcome)),
		slog.Int64("processing_duration_ms", durationMs),
	)

	if outcome == payment.StatusSucceeded || outcome == payment.StatusFailed {
		evType := payment.EventPaymentSucceeded
		if outcome == payment.StatusFailed {
			evType = payment.EventPaymentFailed
		}
		p.cfg.Metrics.IncWebhookEventCreated(string(evType))
		p.logger.Info("webhook event created",
			slog.String("event_id", eventID),
			slog.String("event_type", string(evType)),
			slog.String("payment_id", claimed.Payment.ID),
			slog.String("client_id", claimed.Payment.ClientID),
			slog.String("request_id", claimed.Payment.RequestID),
		)
		if p.onOutbox != nil {
			p.onOutbox()
		}
	}
	return true, nil
}

// classifyOutcome enforces safety: timeouts and ambiguous errors MUST NOT be treated
// as declined failures; they map to StatusUnknown for safe reconciliation.
func classifyOutcome(res payment.PaymentResult, err error) (status payment.Status, failureCode *string, failureReason *string) {
	strPtr := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}

	if err == nil {
		switch res.Status {
		case payment.StatusSucceeded:
			return payment.StatusSucceeded, nil, nil
		case payment.StatusFailed:
			code := res.FailureCode
			if code == "" {
				code = "payment_declined"
			}
			return payment.StatusFailed, strPtr(code), strPtr(res.FailureReason)
		default:
			code := res.FailureCode
			if code == "" {
				code = "ambiguous_result"
			}
			reason := res.FailureReason
			if reason == "" {
				reason = "processor did not return authoritative confirmation"
			}
			return payment.StatusUnknown, strPtr(code), strPtr(reason)
		}
	}

	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		code := res.FailureCode
		if code == "" {
			code = "processing_timeout"
		}
		reason := res.FailureReason
		if reason == "" {
			reason = err.Error()
		}
		return payment.StatusUnknown, strPtr(code), strPtr(reason)
	}

	if errors.Is(err, payment.ErrProcessorDeclined) || res.Status == payment.StatusFailed {
		code := res.FailureCode
		if code == "" {
			code = "payment_declined"
		}
		reason := res.FailureReason
		if reason == "" {
			reason = err.Error()
		}
		return payment.StatusFailed, strPtr(code), strPtr(reason)
	}

	// Any other transport/unexpected processor error is ambiguous and requires reconciliation.
	code := res.FailureCode
	if code == "" {
		code = "ambiguous_processor_error"
	}
	reason := res.FailureReason
	if reason == "" {
		reason = err.Error()
	}
	return payment.StatusUnknown, strPtr(code), strPtr(reason)
}
