package webhook

import (
	"time"

	"payment-service/internal/metrics"
	"payment-service/internal/payment"
)

// DeliveryStatus mirrors PostgreSQL webhook_events.status and webhook_deliveries.delivery_status.
type DeliveryStatus string

const (
	StatusPending   DeliveryStatus = "pending"
	StatusRetrying  DeliveryStatus = "retrying"
	StatusDelivered DeliveryStatus = "delivered"
	StatusFailed    DeliveryStatus = "failed"
)

// ClaimedEvent represents a leased outbox webhook event ready for outbound HTTP dispatch.
type ClaimedEvent struct {
	ID                     string
	PaymentID              string
	ClientID               string
	EventType              string
	PayloadJSON            []byte
	Status                 DeliveryStatus
	AttemptCount           int
	MaxAttempts            int
	CreatedAt              time.Time
	CallbackURL            string
	WebhookSecretEncrypted []byte
	WebhookSecretVersion   int16
	AllowedCallbackHosts   []string
	WorkerID               string
	LeaseToken             string
}

// RecordAttemptParams captures the outcome of one HTTP POST delivery attempt.
type RecordAttemptParams struct {
	DeliveryID     string
	EventID        string
	WorkerID       string
	LeaseToken     string
	CallbackURL    string
	AttemptNumber  int
	HTTPStatusCode *int16
	AttemptStatus  DeliveryStatus
	EventStatus    DeliveryStatus
	NextAttemptAt  time.Time
	AttemptedAt    time.Time
	CompletedAt    time.Time
	DurationMs     int64
	ResponseBody   *string
	ErrorMessage   *string
}

// DispatcherConfig tunes webhook concurrency, timeouts, SSRF rules, retries, and metrics.
type DispatcherConfig struct {
	WorkerCount         int
	PollInterval        time.Duration
	RecoveryInterval    time.Duration
	LeaseDuration       time.Duration
	HTTPTimeout         time.Duration
	MaxAttempts         int
	BaseBackoff         time.Duration
	MaxBackoff          time.Duration
	AllowInsecureHTTP   bool
	AllowPrivateIPs     bool
	CaptureResponseBody bool
	Metrics             *metrics.Registry
}

// DeliveryHistoryResponse wraps webhook metadata and delivery attempts for a payment.
type DeliveryHistoryResponse struct {
	PaymentID  string                        `json:"payment_id"`
	Events     []payment.WebhookEventView    `json:"events"`
	Deliveries []payment.WebhookDeliveryView `json:"deliveries"`
}

// FailedEventSummary supports operator inspection of exhausted webhook events.
type FailedEventSummary struct {
	EventID      string    `json:"event_id"`
	PaymentID    string    `json:"payment_id"`
	ClientID     string    `json:"client_id"`
	EventType    string    `json:"event_type"`
	AttemptCount int       `json:"attempt_count"`
	MaxAttempts  int       `json:"max_attempts"`
	LastError    *string   `json:"last_error,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}
