package payment

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"payment-service/internal/id"
	"payment-service/internal/metrics"
)

var currencyRegexp = regexp.MustCompile(`^[A-Z]{3}$`)

// ServiceOptions configures validation policy, outbox defaults, and metrics.
type ServiceOptions struct {
	RequireIdempotencyKey bool
	WebhookMaxAttempts    int
	Metrics               *metrics.Registry
}

// Service coordinates payment validation, idempotency, creation, inspection, and reconciliation.
type Service struct {
	repo              Repository
	callbackValidator CallbackURLValidator
	logger            *slog.Logger
	opts              ServiceOptions
	onQueued          func()
}

// NewService constructs a Payment Service with default options.
func NewService(repo Repository, callbackValidator CallbackURLValidator, logger *slog.Logger) *Service {
	return NewServiceWithOptions(repo, callbackValidator, logger, ServiceOptions{WebhookMaxAttempts: 5})
}

// NewServiceWithOptions constructs a Payment Service with explicit operational settings.
func NewServiceWithOptions(repo Repository, callbackValidator CallbackURLValidator, logger *slog.Logger, opts ServiceOptions) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	if opts.WebhookMaxAttempts <= 0 {
		opts.WebhookMaxAttempts = 5
	}
	return &Service{
		repo:              repo,
		callbackValidator: callbackValidator,
		logger:            logger,
		opts:              opts,
	}
}

// SetOnQueuedCallback registers an optional non-blocking hook (e.g., to wake workers promptly).
func (s *Service) SetOnQueuedCallback(fn func()) {
	s.onQueued = fn
}

type canonicalPaymentPayload struct {
	Amount          int64  `json:"amount"`
	Currency        string `json:"currency"`
	ClientReference string `json:"client_reference"`
	CallbackURL     string `json:"callback_url"`
}

// CreatePayment validates input, computes canonical payload hash, atomically persists
// the payment + durable job (respecting idempotency), and returns immediately.
func (s *Service) CreatePayment(ctx context.Context, in CreatePaymentInput) (CreatePaymentResult, error) {
	s.logger.Info("payment request received",
		slog.String("request_id", in.RequestID),
		slog.String("client_id", in.Client.ID),
		slog.String("client_reference", strings.TrimSpace(in.ClientReference)),
		slog.Int64("amount", in.Amount),
		slog.String("currency", strings.TrimSpace(in.Currency)),
	)

	clientRef := strings.TrimSpace(in.ClientReference)
	currency := strings.TrimSpace(in.Currency)
	callbackURL := strings.TrimSpace(in.CallbackURL)

	if in.Amount <= 0 {
		s.opts.Metrics.IncPaymentCreated("validation_error")
		return CreatePaymentResult{}, &ValidationError{Field: "amount", Message: "must be a positive integer in minor units"}
	}
	if !currencyRegexp.MatchString(currency) {
		s.opts.Metrics.IncPaymentCreated("validation_error")
		return CreatePaymentResult{}, &ValidationError{Field: "currency", Message: "must be a 3-letter uppercase ISO 4217 code"}
	}
	if clientRef == "" || len(clientRef) > 128 {
		s.opts.Metrics.IncPaymentCreated("validation_error")
		return CreatePaymentResult{}, &ValidationError{Field: "client_reference", Message: "must be between 1 and 128 characters"}
	}

	var idemKey *string
	if in.IdempotencyKey != nil {
		trimmed := strings.TrimSpace(*in.IdempotencyKey)
		if trimmed == "" || len(trimmed) > 128 {
			s.opts.Metrics.IncPaymentCreated("validation_error")
			return CreatePaymentResult{}, &ValidationError{Field: "idempotency_key", Message: "must be between 1 and 128 characters when provided"}
		}
		idemKey = &trimmed
	} else if s.opts.RequireIdempotencyKey {
		s.opts.Metrics.IncPaymentCreated("validation_error")
		return CreatePaymentResult{}, &ValidationError{Field: "idempotency_key", Message: "Idempotency-Key header is required"}
	}

	if s.callbackValidator != nil {
		if err := s.callbackValidator.ValidateCallbackURL(ctx, callbackURL, in.Client.AllowedCallbackHosts); err != nil {
			s.opts.Metrics.IncPaymentCreated("validation_error")
			return CreatePaymentResult{}, fmt.Errorf("%w: %v", ErrInvalidCallbackURL, err)
		}
	}

	reqHash, err := computeRequestHash(in.Amount, currency, clientRef, callbackURL)
	if err != nil {
		return CreatePaymentResult{}, fmt.Errorf("hash payment payload: %w", err)
	}

	paymentID, err := id.New()
	if err != nil {
		return CreatePaymentResult{}, fmt.Errorf("generate payment_id: %w", err)
	}
	jobID, err := id.New()
	if err != nil {
		return CreatePaymentResult{}, fmt.Errorf("generate job_id: %w", err)
	}

	receivedAt := in.RequestReceivedAt.UTC()
	if receivedAt.IsZero() {
		receivedAt = time.Now().UTC()
	}
	acceptedAt := time.Now().UTC()
	if acceptedAt.Before(receivedAt) {
		acceptedAt = receivedAt
	}

	p := Payment{
		ID:                paymentID,
		RequestID:         in.RequestID,
		ClientID:          in.Client.ID,
		ClientReference:   clientRef,
		IdempotencyKey:    idemKey,
		RequestHash:       reqHash,
		Amount:            in.Amount,
		Currency:          currency,
		CallbackURL:       callbackURL,
		Status:            StatusPending,
		RequestReceivedAt: receivedAt,
		AcceptedAt:        acceptedAt,
	}
	job := PaymentJob{
		ID:          jobID,
		PaymentID:   paymentID,
		Status:      JobPending,
		MaxAttempts: 3,
	}

	res, err := s.repo.CreatePaymentAndJob(ctx, p, job)
	if err != nil {
		if err == ErrIdempotencyConflict {
			s.opts.Metrics.IncPaymentCreated("conflict")
			s.logger.Warn("payment idempotency conflict",
				slog.String("request_id", in.RequestID),
				slog.String("client_id", in.Client.ID),
			)
		} else {
			s.opts.Metrics.IncPaymentCreated("error")
			s.logger.Error("payment persistence failed",
				slog.String("request_id", in.RequestID),
				slog.String("client_id", in.Client.ID),
				slog.String("error", err.Error()),
			)
		}
		return CreatePaymentResult{}, err
	}

	if res.IdempotentReplay {
		s.opts.Metrics.IncPaymentCreated("replayed")
		s.logger.Info("payment idempotent replay returned",
			slog.String("request_id", in.RequestID),
			slog.String("payment_id", res.Payment.ID),
			slog.String("client_id", in.Client.ID),
			slog.String("status", string(res.Payment.Status)),
		)
	} else {
		s.opts.Metrics.IncPaymentCreated("created")
		s.logger.Info("payment accepted",
			slog.String("request_id", in.RequestID),
			slog.String("payment_id", res.Payment.ID),
			slog.String("client_id", in.Client.ID),
			slog.String("status", string(res.Payment.Status)),
		)
		if s.onQueued != nil {
			s.onQueued()
		}
	}
	return res, nil
}

// GetPayment retrieves a payment owned by the authenticated client.
func (s *Service) GetPayment(ctx context.Context, clientID, paymentID string) (Payment, error) {
	normalized, err := id.Parse(paymentID)
	if err != nil {
		return Payment{}, &ValidationError{Field: "payment_id", Message: "must be a valid UUID"}
	}
	return s.repo.GetPaymentByID(ctx, clientID, normalized)
}

// GetTimeline retrieves the complete lifecycle timestamps and webhook deliveries for a payment.
func (s *Service) GetTimeline(ctx context.Context, clientID, paymentID string) (PaymentTimeline, error) {
	normalized, err := id.Parse(paymentID)
	if err != nil {
		return PaymentTimeline{}, &ValidationError{Field: "payment_id", Message: "must be a valid UUID"}
	}
	return s.repo.GetPaymentTimeline(ctx, clientID, normalized)
}

// ReconcileUnknown resolves a payment currently in the unknown state once
// authoritative provider verification confirms whether it succeeded or failed.
func (s *Service) ReconcileUnknown(ctx context.Context, paymentID string, outcome Status, providerRef, failureCode, failureReason *string) error {
	return s.ReconcileUnknownAudited(ctx, paymentID, outcome, providerRef, failureCode, failureReason, "", "")
}

// ReconcileUnknownAudited resolves an unknown payment and records an immutable operator audit log entry.
func (s *Service) ReconcileUnknownAudited(ctx context.Context, paymentID string, outcome Status, providerRef, failureCode, failureReason *string, operatorID, auditReason string) error {
	normalized, err := id.Parse(paymentID)
	if err != nil {
		return &ValidationError{Field: "payment_id", Message: "must be a valid UUID"}
	}
	if !CanTransition(StatusUnknown, outcome) {
		return fmt.Errorf("%w: unknown -> %s", ErrInvalidTransition, outcome)
	}
	eventID, err := id.New()
	if err != nil {
		return fmt.Errorf("generate webhook event_id: %w", err)
	}
	err = s.repo.ReconcileUnknownPayment(ctx, ReconcileParams{
		PaymentID:          normalized,
		Outcome:            outcome,
		ProviderReference:  providerRef,
		FailureCode:        failureCode,
		FailureReason:      failureReason,
		EventID:            eventID,
		EventCreatedAt:     time.Now().UTC(),
		WebhookMaxAttempts: s.opts.WebhookMaxAttempts,
		OperatorID:         operatorID,
		AuditReason:        auditReason,
	})
	if err != nil {
		return err
	}

	s.opts.Metrics.IncPaymentReconciliation(string(outcome))
	eventType := EventPaymentSucceeded
	if outcome == StatusFailed {
		eventType = EventPaymentFailed
	}
	s.opts.Metrics.IncWebhookEventCreated(string(eventType))

	s.logger.Info("payment reconciled",
		slog.String("payment_id", normalized),
		slog.String("from_status", string(StatusUnknown)),
		slog.String("to_status", string(outcome)),
		slog.String("event_id", eventID),
		slog.String("operator_id", operatorID),
	)
	return nil
}

func computeRequestHash(amount int64, currency, clientRef, callbackURL string) ([]byte, error) {
	b, err := json.Marshal(canonicalPaymentPayload{
		Amount:          amount,
		Currency:        currency,
		ClientReference: clientRef,
		CallbackURL:     callbackURL,
	})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}
