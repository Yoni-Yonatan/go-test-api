package payment

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PaymentResult holds the authoritative outcome returned by a PaymentProcessor.
type PaymentResult struct {
	Status            Status
	ProviderReference string
	FailureCode       string
	FailureReason     string
}

// PaymentProcessor defines the replaceable boundary for executing payment charges.
type PaymentProcessor interface {
	Process(ctx context.Context, payment Payment) (PaymentResult, error)
}

// PaymentReconciler defines an optional boundary for verifying ambiguous (unknown) payments.
type PaymentReconciler interface {
	Reconcile(ctx context.Context, payment Payment) (PaymentResult, error)
}

// MockProcessorConfig configures ConfigurableMockProcessor for development and testing.
type MockProcessorConfig struct {
	// MinDuration and MaxDuration bound the simulated processing time (e.g., 4100ms..4800ms).
	MinDuration time.Duration
	MaxDuration time.Duration
	// EnableReferenceDirectives allows test payloads prefixed with "FAIL-" or "TIMEOUT-"
	// or "AMBIGUOUS-" in client_reference to exercise error paths in dev/Docker environments.
	EnableReferenceDirectives bool
	// ScriptedFunc overrides default mock behavior when supplied in tests.
	ScriptedFunc func(ctx context.Context, payment Payment) (PaymentResult, error)
}

// ConfigurableMockProcessor simulates multi-step payment processing (validation,
// risk scoring, clearing wait) with context-aware timing for development and tests.
type ConfigurableMockProcessor struct {
	cfg MockProcessorConfig
}

// NewConfigurableMockProcessor constructs a mock processor enforcing sensible bounds.
func NewConfigurableMockProcessor(cfg MockProcessorConfig) (*ConfigurableMockProcessor, error) {
	if cfg.MinDuration <= 0 {
		return nil, errors.New("mock processor MinDuration must be positive")
	}
	if cfg.MaxDuration < cfg.MinDuration {
		return nil, errors.New("mock processor MaxDuration cannot be less than MinDuration")
	}
	return &ConfigurableMockProcessor{cfg: cfg}, nil
}

// Process executes deterministic multi-stage simulated payment work within [MinDuration, MaxDuration]
// while respecting context cancellation and deadlines immediately.
func (m *ConfigurableMockProcessor) Process(ctx context.Context, p Payment) (PaymentResult, error) {
	if m.cfg.ScriptedFunc != nil {
		return m.cfg.ScriptedFunc(ctx, p)
	}

	target := m.durationForPayment(p)
	// Execute staged processing work across the target window while remaining responsive to ctx.
	stage1 := target / 4
	stage2 := target - stage1

	// Stage 1: Deterministic payload validation and risk fingerprint computation.
	digest := computeRiskFingerprint(p)
	if err := waitWithContext(ctx, stage1); err != nil {
		return PaymentResult{
			Status:        StatusUnknown,
			FailureCode:   "processor_timeout",
			FailureReason: err.Error(),
		}, err
	}

	// Stage 2: Simulated clearing network round-trip.
	if err := waitWithContext(ctx, stage2); err != nil {
		return PaymentResult{
			Status:        StatusUnknown,
			FailureCode:   "processor_timeout",
			FailureReason: err.Error(),
		}, err
	}

	provRef := fmt.Sprintf("mock_tx_%x", digest[:8])
	if m.cfg.EnableReferenceDirectives {
		upperRef := strings.ToUpper(p.ClientReference)
		switch {
		case strings.HasPrefix(upperRef, "FAIL-"):
			return PaymentResult{
				Status:            StatusFailed,
				ProviderReference: provRef,
				FailureCode:       "insufficient_funds",
				FailureReason:     "simulated processor decline",
			}, ErrProcessorDeclined
		case strings.HasPrefix(upperRef, "AMBIGUOUS-"):
			return PaymentResult{
				Status:            StatusUnknown,
				ProviderReference: provRef,
				FailureCode:       "ambiguous_gateway_response",
				FailureReason:     "simulated ambiguous gateway outcome",
			}, ErrAmbiguousPaymentResult
		case strings.HasPrefix(upperRef, "TIMEOUT-"):
			return PaymentResult{
				Status:        StatusUnknown,
				FailureCode:   "gateway_timeout",
				FailureReason: "simulated upstream gateway timeout",
			}, context.DeadlineExceeded
		}
	}

	return PaymentResult{
		Status:            StatusSucceeded,
		ProviderReference: provRef,
	}, nil
}

func (m *ConfigurableMockProcessor) durationForPayment(p Payment) time.Duration {
	span := m.cfg.MaxDuration - m.cfg.MinDuration
	if span <= 0 {
		return m.cfg.MinDuration
	}
	sum := sha256.Sum256([]byte(p.ID))
	offset := binary.BigEndian.Uint64(sum[:8]) % uint64(span+1)
	return m.cfg.MinDuration + time.Duration(offset)
}

func computeRiskFingerprint(p Payment) [32]byte {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%d|%s", p.ID, p.ClientReference, p.Amount, p.Currency)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func waitWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// UnconfiguredRealProcessor refuses to fake payment outcomes when real mode is
// selected without an external payment gateway adapter.
type UnconfiguredRealProcessor struct{}

// Process returns an explicit ambiguous error so payments are safely routed to unknown.
func (UnconfiguredRealProcessor) Process(ctx context.Context, _ Payment) (PaymentResult, error) {
	if err := ctx.Err(); err != nil {
		return PaymentResult{
			Status:        StatusUnknown,
			FailureCode:   "processor_context_cancelled",
			FailureReason: err.Error(),
		}, err
	}
	return PaymentResult{
		Status:        StatusUnknown,
		FailureCode:   "provider_not_configured",
		FailureReason: ErrProcessorUnconfigured.Error(),
	}, fmt.Errorf("%w: %w", ErrAmbiguousPaymentResult, ErrProcessorUnconfigured)
}
