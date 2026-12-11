package webhook

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"payment-service/internal/id"
	"payment-service/internal/security"
)

const maxCapturedResponseBytes = 2048

// Dispatcher manages background delivery workers for durable webhook outbox events.
type Dispatcher struct {
	repo       Repository
	keyRing    *security.KeyRing
	validator  *Validator
	httpClient *http.Client
	cfg        DispatcherConfig
	logger     *slog.Logger
	instanceID string
	notifyCh   chan struct{}
}

// NewDispatcher constructs a dispatcher using a single SecretCipher at key version 1.
func NewDispatcher(
	repo Repository,
	cipher *security.SecretCipher,
	validator *Validator,
	cfg DispatcherConfig,
	logger *slog.Logger,
) *Dispatcher {
	return NewDispatcherWithKeyRing(repo, security.NewSingleKeyRing(cipher), validator, cfg, logger)
}

// NewDispatcherWithKeyRing constructs an SSRF-safe, HMAC-signing webhook dispatcher supporting key rotation.
func NewDispatcherWithKeyRing(
	repo Repository,
	keyRing *security.KeyRing,
	validator *Validator,
	cfg DispatcherConfig,
	logger *slog.Logger,
) *Dispatcher {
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
	if cfg.HTTPTimeout <= 0 {
		cfg.HTTPTimeout = 5 * time.Second
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 5
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = 1 * time.Second
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 60 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}

	return &Dispatcher{
		repo:       repo,
		keyRing:    keyRing,
		validator:  validator,
		httpClient: validator.NewHTTPClient(cfg.HTTPTimeout),
		cfg:        cfg,
		logger:     logger,
		instanceID: buildDispatcherInstanceID(),
		notifyCh:   make(chan struct{}, 1),
	}
}

func buildDispatcherInstanceID() string {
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

// Notify wakes an idle dispatcher worker immediately when a new outbox event is committed.
func (d *Dispatcher) Notify() {
	select {
	case d.notifyCh <- struct{}{}:
	default:
	}
}

// Run starts lease recovery and dispatcher goroutines until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context) {
	d.RunWithDrain(ctx, ctx)
}

// RunWithDrain stops claiming new webhook events when intakeCtx cancels while letting
// active HTTP callback requests finish up to drainCtx's deadline.
func (d *Dispatcher) RunWithDrain(intakeCtx, drainCtx context.Context) {
	d.runRecoverySweep(intakeCtx)

	var wg sync.WaitGroup
	wg.Add(d.cfg.WorkerCount + 1)

	go func() {
		defer wg.Done()
		d.recoveryLoop(intakeCtx)
	}()

	for i := 0; i < d.cfg.WorkerCount; i++ {
		workerID := fmt.Sprintf("%s-wh-%d", d.instanceID, i+1)
		go func(id string) {
			defer wg.Done()
			d.workerLoop(intakeCtx, drainCtx, id)
		}(workerID)
	}

	wg.Wait()
}

func (d *Dispatcher) recoveryLoop(ctx context.Context) {
	ticker := time.NewTicker(d.cfg.RecoveryInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.runRecoverySweep(ctx)
		}
	}
}

func (d *Dispatcher) runRecoverySweep(ctx context.Context) {
	sweepCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	recovered, err := d.repo.RecoverExpiredEvents(sweepCtx, d.cfg.MaxAttempts)
	if err != nil {
		if ctx.Err() == nil {
			d.logger.Error("recover expired webhook events failed", slog.String("error", err.Error()))
		}
		return
	}
	if recovered > 0 {
		d.logger.Warn("marked exhausted expired webhook events as failed", slog.Int64("count", recovered))
	}
}

func (d *Dispatcher) workerLoop(intakeCtx, drainCtx context.Context, workerID string) {
	ticker := time.NewTicker(d.cfg.PollInterval)
	defer ticker.Stop()

	for {
		if intakeCtx.Err() != nil {
			return
		}
		processed, err := d.DispatchOneWithDrain(intakeCtx, drainCtx, workerID)
		if err != nil && intakeCtx.Err() == nil {
			d.logger.Error("webhook dispatch iteration failed",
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
		case <-d.notifyCh:
		case <-ticker.C:
		}
	}
}

// DispatchOne claims and executes at most one due webhook event delivery attempt.
func (d *Dispatcher) DispatchOne(ctx context.Context, workerID string) (bool, error) {
	return d.DispatchOneWithDrain(ctx, ctx, workerID)
}

// DispatchOneWithDrain claims using intakeCtx and performs HTTP delivery under drainCtx.
func (d *Dispatcher) DispatchOneWithDrain(intakeCtx, drainCtx context.Context, workerID string) (bool, error) {
	if intakeCtx.Err() != nil {
		return false, nil
	}

	claimed, err := d.repo.ClaimNextEvent(intakeCtx, workerID, d.cfg.LeaseDuration, d.cfg.MaxAttempts)
	if err != nil {
		return false, err
	}
	if claimed == nil {
		return false, nil
	}

	deliveryID, err := id.New()
	if err != nil {
		return true, fmt.Errorf("generate delivery_id: %w", err)
	}

	d.logger.Info("webhook delivery attempted",
		slog.String("event_id", claimed.ID),
		slog.String("payment_id", claimed.PaymentID),
		slog.String("client_id", claimed.ClientID),
		slog.String("delivery_id", deliveryID),
		slog.Int("attempt_number", claimed.AttemptCount),
		slog.String("worker_id", workerID),
	)

	attemptedAt := time.Now().UTC()
	var (
		httpStatus   *int16
		respBody     *string
		errMsg       *string
		retryable    bool
		attemptState DeliveryStatus
	)

	if valErr := d.validator.ValidateCallbackURL(drainCtx, claimed.CallbackURL, claimed.AllowedCallbackHosts); valErr != nil {
		msg := valErr.Error()
		errMsg = &msg
		retryable = false
		attemptState = StatusFailed
	} else {
		secret, decErr := d.keyRing.Decrypt(claimed.WebhookSecretVersion, claimed.WebhookSecretEncrypted)
		if decErr != nil {
			msg := "failed to decrypt client webhook signing secret"
			errMsg = &msg
			retryable = false
			attemptState = StatusFailed
		} else {
			statusCode, bodyText, sendErr := d.sendSignedPOST(drainCtx, claimed, secret, attemptedAt)
			httpStatus = statusCode
			respBody = bodyText
			if sendErr != nil {
				msg := sendErr.Error()
				errMsg = &msg
			}
			attemptState, retryable = classifyDeliveryOutcome(statusCode, sendErr)
		}
	}

	duration := time.Since(attemptedAt)
	if duration < 0 {
		duration = 0
	}
	durationMs := duration.Milliseconds()
	completedAt := attemptedAt.Add(duration).UTC()

	effectiveMax := claimed.MaxAttempts
	if effectiveMax <= 0 {
		effectiveMax = d.cfg.MaxAttempts
	}

	eventState := attemptState
	nextAttemptAt := completedAt
	scheduledRetry := false
	if attemptState == StatusRetrying {
		if !retryable || claimed.AttemptCount >= effectiveMax {
			eventState = StatusFailed
			attemptState = StatusFailed
		} else {
			scheduledRetry = true
			backoff := CalculateBackoff(d.cfg.BaseBackoff, d.cfg.MaxBackoff, claimed.AttemptCount, cryptoRandUnit)
			nextAttemptAt = completedAt.Add(backoff)
		}
	}

	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err = d.repo.RecordAttemptAndUpdateEvent(persistCtx, RecordAttemptParams{
		DeliveryID:     deliveryID,
		EventID:        claimed.ID,
		WorkerID:       workerID,
		LeaseToken:     claimed.LeaseToken,
		CallbackURL:    claimed.CallbackURL,
		AttemptNumber:  claimed.AttemptCount,
		HTTPStatusCode: httpStatus,
		AttemptStatus:  attemptState,
		EventStatus:    eventState,
		NextAttemptAt:  nextAttemptAt,
		AttemptedAt:    attemptedAt,
		CompletedAt:    completedAt,
		DurationMs:     durationMs,
		ResponseBody:   respBody,
		ErrorMessage:   errMsg,
	})
	if err != nil {
		if errors.Is(err, ErrStaleWebhookLease) {
			d.logger.Warn("discarded stale webhook delivery lease",
				slog.String("event_id", claimed.ID),
				slog.String("payment_id", claimed.PaymentID),
				slog.String("client_id", claimed.ClientID),
				slog.String("worker_id", workerID),
			)
			return true, nil
		}
		return true, err
	}

	d.cfg.Metrics.ObserveWebhookAttempt(string(eventState), scheduledRetry, duration)

	switch eventState {
	case StatusDelivered:
		d.logger.Info("webhook delivery succeeded",
			slog.String("event_id", claimed.ID),
			slog.String("payment_id", claimed.PaymentID),
			slog.String("client_id", claimed.ClientID),
			slog.String("delivery_id", deliveryID),
			slog.Int("attempt_number", claimed.AttemptCount),
			slog.Int64("delivery_duration_ms", durationMs),
		)
	case StatusRetrying:
		d.logger.Warn("webhook delivery failed; scheduled retry",
			slog.String("event_id", claimed.ID),
			slog.String("payment_id", claimed.PaymentID),
			slog.String("client_id", claimed.ClientID),
			slog.String("delivery_id", deliveryID),
			slog.Int("attempt_number", claimed.AttemptCount),
			slog.Time("next_attempt_at", nextAttemptAt),
			slog.Int64("delivery_duration_ms", durationMs),
		)
	default:
		d.logger.Error("webhook delivery failed permanently",
			slog.String("event_id", claimed.ID),
			slog.String("payment_id", claimed.PaymentID),
			slog.String("client_id", claimed.ClientID),
			slog.String("delivery_id", deliveryID),
			slog.Int("attempt_number", claimed.AttemptCount),
			slog.Int64("delivery_duration_ms", durationMs),
		)
	}
	return true, nil
}

func (d *Dispatcher) sendSignedPOST(ctx context.Context, ev *ClaimedEvent, secret []byte, ts time.Time) (*int16, *string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, d.cfg.HTTPTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, ev.CallbackURL, bytes.NewReader(ev.PayloadJSON))
	if err != nil {
		return nil, nil, fmt.Errorf("build webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "payment-service-webhook/1.0")
	req.Header.Set(HeaderWebhookID, ev.ID)
	req.Header.Set(HeaderWebhookTimestamp, strconv.FormatInt(ts.UTC().Unix(), 10))
	req.Header.Set(HeaderWebhookSignature, Sign(secret, ts, ev.PayloadJSON))

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	limited := io.LimitReader(resp.Body, maxCapturedResponseBytes)
	bodyBytes, readErr := io.ReadAll(limited)
	status16 := int16(resp.StatusCode)

	var bodyPtr *string
	if d.cfg.CaptureResponseBody && len(bodyBytes) > 0 {
		sanitized := sanitizeResponseBody(bodyBytes)
		if sanitized != "" {
			bodyPtr = &sanitized
		}
	}

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return &status16, bodyPtr, fmt.Errorf("unexpected redirect HTTP %d (redirects disabled)", resp.StatusCode)
	}
	if readErr != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return &status16, bodyPtr, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &status16, bodyPtr, fmt.Errorf("callback responded with HTTP %d", resp.StatusCode)
	}
	return &status16, bodyPtr, nil
}

// sanitizeResponseBody ensures valid UTF-8 and removes NUL/control bytes before DB persistence.
func sanitizeResponseBody(raw []byte) string {
	valid := strings.ToValidUTF8(string(raw), "")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, valid)
}

func classifyDeliveryOutcome(statusCode *int16, sendErr error) (DeliveryStatus, bool) {
	if statusCode == nil {
		if errors.Is(sendErr, ErrUnsafeCallbackURL) {
			return StatusFailed, false
		}
		return StatusRetrying, true
	}

	code := int(*statusCode)
	if code >= 200 && code < 300 {
		return StatusDelivered, false
	}
	if ShouldRetryHTTPStatus(code) {
		return StatusRetrying, true
	}
	return StatusFailed, false
}

// ShouldRetryHTTPStatus returns true for transient HTTP responses (408, 429, 5xx).
func ShouldRetryHTTPStatus(code int) bool {
	return code == http.StatusRequestTimeout ||
		code == http.StatusTooManyRequests ||
		(code >= 500 && code <= 599)
}

// CalculateBackoff computes exponential backoff with +/-25% jitter bounded by maxBackoff.
func CalculateBackoff(base, maxBackoff time.Duration, attempt int, randUnit func() float64) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := base
	for i := 1; i < attempt; i++ {
		if delay >= maxBackoff/2 {
			delay = maxBackoff
			break
		}
		delay *= 2
	}
	if delay > maxBackoff {
		delay = maxBackoff
	}

	u := 0.5
	if randUnit != nil {
		u = randUnit()
		if u < 0 {
			u = 0
		} else if u > 1 {
			u = 1
		}
	}
	factor := 0.75 + 0.5*u
	jittered := time.Duration(float64(delay) * factor)
	if jittered < base/2 {
		return base / 2
	}
	return jittered
}

func cryptoRandUnit() float64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0.5
	}
	v := binary.BigEndian.Uint64(b[:])
	return float64(v) / float64(^uint64(0))
}
