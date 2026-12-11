package payment

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Status represents the controlled lifecycle state of a payment.
type Status string

const (
	StatusPending    Status = "pending"
	StatusProcessing Status = "processing"
	StatusSucceeded  Status = "succeeded"
	StatusFailed     Status = "failed"
	StatusUnknown    Status = "unknown"
)

// JobStatus represents the durable processing queue state in payment_jobs.
type JobStatus string

const (
	JobPending           JobStatus = "pending"
	JobProcessing        JobStatus = "processing"
	JobCompleted         JobStatus = "completed"
	JobReconcileRequired JobStatus = "reconcile_required"
	JobFailed            JobStatus = "failed"
)

// WebhookEventType defines supported outbound webhook event types.
type WebhookEventType string

const (
	EventPaymentSucceeded WebhookEventType = "payment.succeeded"
	EventPaymentFailed    WebhookEventType = "payment.failed"
)

// Domain errors mapped consistently by HTTP and worker layers.
var (
	ErrValidation             = errors.New("validation failed")
	ErrInvalidCallbackURL     = errors.New("invalid or disallowed callback URL")
	ErrUnauthorizedClient     = errors.New("unauthorized client")
	ErrPaymentNotFound        = errors.New("payment not found")
	ErrIdempotencyConflict    = errors.New("idempotency key reused with a different payload")
	ErrInvalidTransition      = errors.New("invalid payment state transition")
	ErrStaleWorkerLease       = errors.New("stale worker lease")
	ErrAmbiguousPaymentResult = errors.New("ambiguous payment processor result")
	ErrProcessorDeclined      = errors.New("payment declined by processor")
	ErrProcessorUnconfigured  = errors.New("real payment processor adapter is not configured")
	ErrKeyNotFound            = errors.New("client API key not found")
)

// ValidationError wraps ErrValidation with a clear client-safe message.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	if e.Field == "" {
		return e.Message
	}
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

func (e *ValidationError) Unwrap() error {
	return ErrValidation
}

// CanTransition enforces the controlled payment state machine.
// Note: unknown -> processing is explicitly forbidden so ambiguous charges are
// never blindly re-attempted without reconciliation.
func CanTransition(from, to Status) bool {
	switch from {
	case StatusPending:
		return to == StatusProcessing
	case StatusProcessing:
		return to == StatusSucceeded || to == StatusFailed || to == StatusUnknown
	case StatusUnknown:
		return to == StatusSucceeded || to == StatusFailed
	case StatusSucceeded, StatusFailed:
		return false
	default:
		return false
	}
}

// Client represents a registered API consumer.
type Client struct {
	ID                     string
	Name                   string
	APIKeyPrefix           string
	APIKeyHash             []byte
	WebhookSecretEncrypted []byte
	WebhookSecretVersion   int16
	AllowedCallbackHosts   []string
	IsActive               bool
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// Payment represents the authoritative payment record stored in PostgreSQL.
type Payment struct {
	ID                    string     `json:"payment_id"`
	RequestID             string     `json:"request_id"`
	ClientID              string     `json:"-"`
	ClientReference       string     `json:"client_reference"`
	IdempotencyKey        *string    `json:"idempotency_key,omitempty"`
	RequestHash           []byte     `json:"-"`
	Amount                int64      `json:"amount"`
	Currency              string     `json:"currency"`
	CallbackURL           string     `json:"callback_url"`
	Status                Status     `json:"status"`
	ProviderReference     *string    `json:"provider_reference,omitempty"`
	FailureCode           *string    `json:"failure_code,omitempty"`
	FailureReason         *string    `json:"failure_reason,omitempty"`
	RequestReceivedAt     time.Time  `json:"request_received_at"`
	AcceptedAt            time.Time  `json:"accepted_at"`
	ProcessingStartedAt   *time.Time `json:"processing_started_at,omitempty"`
	ProcessingCompletedAt *time.Time `json:"processing_completed_at,omitempty"`
	ProcessingDurationMs  *int64     `json:"processing_duration_ms,omitempty"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

// PaymentJob represents a persistent background job in payment_jobs.
type PaymentJob struct {
	ID           string
	PaymentID    string
	Status       JobStatus
	AttemptCount int
	MaxAttempts  int
	AvailableAt  time.Time
	LockedUntil  *time.Time
	WorkerID     *string
	LeaseToken   string
	LastError    *string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// ClaimedJob combines the leased job metadata with the payment to process.
type ClaimedJob struct {
	Job     PaymentJob
	Payment Payment
}

// CreatePaymentInput carries validated request attributes from the HTTP handler.
type CreatePaymentInput struct {
	RequestID         string
	Client            Client
	ClientReference   string
	IdempotencyKey    *string
	Amount            int64
	Currency          string
	CallbackURL       string
	RequestReceivedAt time.Time
}

// CreatePaymentResult distinguishes freshly queued payments from idempotent replays.
type CreatePaymentResult struct {
	Payment          Payment
	IdempotentReplay bool
}

// FinalizeParams captures the outcome of processing a payment in a worker.
type FinalizeParams struct {
	PaymentID             string
	WorkerID              string
	LeaseToken            string
	Outcome               Status
	ProviderReference     *string
	FailureCode           *string
	FailureReason         *string
	ProcessingCompletedAt time.Time
	ProcessingDurationMs  int64
	EventID               string
	EventCreatedAt        time.Time
	WebhookMaxAttempts    int
}

// ReconcileParams captures an authoritative reconciliation resolution for an unknown payment.
type ReconcileParams struct {
	PaymentID          string
	Outcome            Status
	ProviderReference  *string
	FailureCode        *string
	FailureReason      *string
	EventID            string
	EventCreatedAt     time.Time
	WebhookMaxAttempts int
	OperatorID         string
	AuditReason        string
}

// TimelineEvent describes a single chronological milestone in a payment's lifecycle.
type TimelineEvent struct {
	Stage       string    `json:"stage"`
	Timestamp   time.Time `json:"timestamp"`
	Description string    `json:"description"`
	Details     any       `json:"details,omitempty"`
}

// WebhookEventView summarizes an outbox event for status/timeline endpoints.
type WebhookEventView struct {
	EventID      string     `json:"event_id"`
	EventType    string     `json:"event_type"`
	Status       string     `json:"status"`
	AttemptCount int        `json:"attempt_count"`
	CreatedAt    time.Time  `json:"webhook_event_created_at"`
	DeliveredAt  *time.Time `json:"delivered_at,omitempty"`
	LastError    *string    `json:"last_error,omitempty"`
}

// WebhookDeliveryView summarizes an individual outbound webhook attempt.
type WebhookDeliveryView struct {
	DeliveryID     string     `json:"delivery_id"`
	EventID        string     `json:"event_id"`
	CallbackURL    string     `json:"callback_url"`
	AttemptNumber  int        `json:"attempt_number"`
	HTTPStatusCode *int16     `json:"http_status_code,omitempty"`
	DeliveryStatus string     `json:"delivery_status"`
	AttemptedAt    time.Time  `json:"delivery_attempted_at"`
	CompletedAt    *time.Time `json:"delivery_completed_at,omitempty"`
	DurationMs     *int64     `json:"delivery_duration_ms,omitempty"`
	ErrorMessage   *string    `json:"error_message,omitempty"`
}

// PaymentTimeline provides complete end-to-end observability for one payment.
type PaymentTimeline struct {
	Payment           Payment               `json:"payment"`
	WebhookEvents     []WebhookEventView    `json:"webhook_events"`
	WebhookDeliveries []WebhookDeliveryView `json:"webhook_deliveries"`
	Milestones        []TimelineEvent       `json:"milestones"`
}

// UnknownPaymentSummary supports operator inspection of ambiguous payments.
type UnknownPaymentSummary struct {
	PaymentID             string     `json:"payment_id"`
	ClientID              string     `json:"client_id"`
	ClientReference       string     `json:"client_reference"`
	Amount                int64      `json:"amount"`
	Currency              string     `json:"currency"`
	FailureCode           *string    `json:"failure_code,omitempty"`
	FailureReason         *string    `json:"failure_reason,omitempty"`
	ProcessingStartedAt   *time.Time `json:"processing_started_at,omitempty"`
	ProcessingCompletedAt *time.Time `json:"processing_completed_at,omitempty"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

// ExpiredJobSummary supports operator inspection of expired/stalled processing leases.
type ExpiredJobSummary struct {
	JobID        string     `json:"job_id"`
	PaymentID    string     `json:"payment_id"`
	Status       JobStatus  `json:"status"`
	AttemptCount int        `json:"attempt_count"`
	WorkerID     *string    `json:"worker_id,omitempty"`
	LockedUntil  *time.Time `json:"locked_until,omitempty"`
	LastError    *string    `json:"last_error,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// CallbackURLValidator decouples payment validation from SSRF transport details.
type CallbackURLValidator interface {
	ValidateCallbackURL(ctx context.Context, rawURL string, allowedHosts []string) error
}
