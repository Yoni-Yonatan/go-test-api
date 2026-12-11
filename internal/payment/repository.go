package payment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-service/internal/database"
)

// Repository encapsulates all PostgreSQL persistence for clients, payments, jobs, and operator operations.
type Repository interface {
	FindClientByAPIKeyPrefix(ctx context.Context, prefix string) (Client, error)
	CreateClient(ctx context.Context, client Client) error
	CreatePaymentAndJob(ctx context.Context, p Payment, job PaymentJob) (CreatePaymentResult, error)
	GetPaymentByID(ctx context.Context, clientID, paymentID string) (Payment, error)
	GetPaymentTimeline(ctx context.Context, clientID, paymentID string) (PaymentTimeline, error)
	ClaimNextJob(ctx context.Context, workerID string, lease time.Duration, startedAt time.Time) (*ClaimedJob, error)
	FinalizePaymentWithOutbox(ctx context.Context, params FinalizeParams) error
	RecoverExpiredJobs(ctx context.Context, now time.Time) (int64, error)
	ReconcileUnknownPayment(ctx context.Context, params ReconcileParams) error

	// Operational inspection & key management
	GetPaymentByIDAdmin(ctx context.Context, paymentID string) (PaymentTimeline, error)
	ListUnknownPayments(ctx context.Context, limit int) ([]UnknownPaymentSummary, error)
	ListExpiredJobs(ctx context.Context, limit int) ([]ExpiredJobSummary, error)
	AddClientAPIKey(ctx context.Context, clientID, prefix string, hash []byte, label string, expiresAt *time.Time, operatorID, reason string) error
	RevokeClientAPIKey(ctx context.Context, prefix, operatorID, reason string) error
	ListClientsForKeyRotation(ctx context.Context, targetVersion int16) ([]Client, error)
	UpdateClientEncryptedSecret(ctx context.Context, clientID string, newVersion int16, encrypted []byte, operatorID, reason string) error
}

// PostgresRepository implements Repository using pgxpool, bounded query timeouts, and deadlock retries.
type PostgresRepository struct {
	pool         *pgxpool.Pool
	queryTimeout time.Duration
}

// NewPostgresRepository creates a PostgreSQL-backed payment repository with default 5s query timeout.
func NewPostgresRepository(pool *pgxpool.Pool) *PostgresRepository {
	return NewPostgresRepositoryWithTimeout(pool, 5*time.Second)
}

// NewPostgresRepositoryWithTimeout creates a PostgreSQL-backed payment repository with explicit query timeout.
func NewPostgresRepositoryWithTimeout(pool *pgxpool.Pool, queryTimeout time.Duration) *PostgresRepository {
	if queryTimeout <= 0 {
		queryTimeout = 5 * time.Second
	}
	return &PostgresRepository{pool: pool, queryTimeout: queryTimeout}
}

func (r *PostgresRepository) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, r.queryTimeout)
}

func (r *PostgresRepository) FindClientByAPIKeyPrefix(ctx context.Context, prefix string) (Client, error) {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	// Look up active, non-revoked, non-expired keys from client_api_keys for zero-downtime key rotation.
	const q = `
		SELECT c.id::text, c.name, k.api_key_prefix, k.api_key_hash, c.webhook_secret_encrypted,
		       c.webhook_secret_version, c.allowed_callback_hosts, c.is_active, c.created_at, c.updated_at
		FROM client_api_keys k
		JOIN clients c ON c.id = k.client_id
		WHERE k.api_key_prefix = $1
		  AND k.revoked_at IS NULL
		  AND (k.expires_at IS NULL OR k.expires_at > NOW())
	`
	var c Client
	err := r.pool.QueryRow(qCtx, q, prefix).Scan(
		&c.ID,
		&c.Name,
		&c.APIKeyPrefix,
		&c.APIKeyHash,
		&c.WebhookSecretEncrypted,
		&c.WebhookSecretVersion,
		&c.AllowedCallbackHosts,
		&c.IsActive,
		&c.CreatedAt,
		&c.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Client{}, ErrUnauthorizedClient
	}
	if err != nil {
		return Client{}, fmt.Errorf("query client by api key prefix: %w", err)
	}
	return c, nil
}

func (r *PostgresRepository) CreateClient(ctx context.Context, c Client) error {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin create client tx: %w", err)
	}
	defer func() { _ = tx.Rollback(qCtx) }()

	const insertClientSQL = `
		INSERT INTO clients (
			id, name, api_key_prefix, api_key_hash, webhook_secret_encrypted,
			webhook_secret_version, allowed_callback_hosts, is_active
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`
	hosts := c.AllowedCallbackHosts
	if hosts == nil {
		hosts = []string{}
	}
	version := c.WebhookSecretVersion
	if version <= 0 {
		version = 1
	}
	if _, err := tx.Exec(qCtx, insertClientSQL,
		c.ID,
		c.Name,
		c.APIKeyPrefix,
		c.APIKeyHash,
		c.WebhookSecretEncrypted,
		version,
		hosts,
		c.IsActive,
	); err != nil {
		return fmt.Errorf("insert client: %w", err)
	}

	const insertKeySQL = `
		INSERT INTO client_api_keys (client_id, api_key_prefix, api_key_hash, label)
		VALUES ($1, $2, $3, 'initial')
	`
	if _, err := tx.Exec(qCtx, insertKeySQL, c.ID, c.APIKeyPrefix, c.APIKeyHash); err != nil {
		return fmt.Errorf("insert initial client api key: %w", err)
	}

	if err := tx.Commit(qCtx); err != nil {
		return fmt.Errorf("commit create client tx: %w", err)
	}
	return nil
}

func (r *PostgresRepository) CreatePaymentAndJob(ctx context.Context, p Payment, job PaymentJob) (CreatePaymentResult, error) {
	var result CreatePaymentResult
	err := database.RetryTx(ctx, 3, func() error {
		qCtx, cancel := r.withTimeout(ctx)
		defer cancel()

		tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{})
		if err != nil {
			return fmt.Errorf("begin create payment tx: %w", err)
		}
		defer func() { _ = tx.Rollback(qCtx) }()

		const insertPaymentSQL = `
			INSERT INTO payments (
				id, request_id, client_id, client_reference, idempotency_key, request_hash,
				amount, currency, callback_url, status, request_received_at, accepted_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (client_id, idempotency_key) DO NOTHING
			RETURNING created_at, updated_at
		`
		createdCopy := p
		err = tx.QueryRow(qCtx, insertPaymentSQL,
			createdCopy.ID,
			createdCopy.RequestID,
			createdCopy.ClientID,
			createdCopy.ClientReference,
			createdCopy.IdempotencyKey,
			createdCopy.RequestHash,
			createdCopy.Amount,
			createdCopy.Currency,
			createdCopy.CallbackURL,
			string(createdCopy.Status),
			createdCopy.RequestReceivedAt.UTC(),
			createdCopy.AcceptedAt.UTC(),
		).Scan(&createdCopy.CreatedAt, &createdCopy.UpdatedAt)

		if errors.Is(err, pgx.ErrNoRows) {
			if createdCopy.IdempotencyKey == nil {
				return errors.New("unexpected insert conflict without idempotency key")
			}
			existing, fetchErr := getPaymentByIdempotencyKeyTx(qCtx, tx, createdCopy.ClientID, *createdCopy.IdempotencyKey)
			if fetchErr != nil {
				return fetchErr
			}
			if !bytes.Equal(existing.RequestHash, createdCopy.RequestHash) {
				return ErrIdempotencyConflict
			}
			if commitErr := tx.Commit(qCtx); commitErr != nil {
				return fmt.Errorf("commit idempotent replay lookup: %w", commitErr)
			}
			result = CreatePaymentResult{
				Payment:          existing,
				IdempotentReplay: true,
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("insert payment: %w", err)
		}

		const insertJobSQL = `
			INSERT INTO payment_jobs (id, payment_id, status, attempt_count, max_attempts, available_at)
			VALUES ($1, $2, $3, 0, $4, NOW())
		`
		maxAttempts := job.MaxAttempts
		if maxAttempts <= 0 {
			maxAttempts = 3
		}
		if _, err := tx.Exec(qCtx, insertJobSQL, job.ID, createdCopy.ID, string(JobPending), maxAttempts); err != nil {
			return fmt.Errorf("insert payment job: %w", err)
		}

		if err := tx.Commit(qCtx); err != nil {
			return fmt.Errorf("commit payment and job tx: %w", err)
		}
		result = CreatePaymentResult{
			Payment:          createdCopy,
			IdempotentReplay: false,
		}
		return nil
	})
	return result, err
}

func getPaymentByIdempotencyKeyTx(ctx context.Context, tx pgx.Tx, clientID, key string) (Payment, error) {
	const q = `
		SELECT id::text, request_id::text, client_id::text, client_reference, idempotency_key,
		       request_hash, amount, currency, callback_url, status, provider_reference,
		       failure_code, failure_reason, request_received_at, accepted_at,
		       processing_started_at, processing_completed_at, processing_duration_ms,
		       created_at, updated_at
		FROM payments
		WHERE client_id = $1 AND idempotency_key = $2
	`
	p, err := scanPayment(tx.QueryRow(ctx, q, clientID, key))
	if err != nil {
		return Payment{}, fmt.Errorf("fetch existing idempotent payment: %w", err)
	}
	return p, nil
}

func (r *PostgresRepository) GetPaymentByID(ctx context.Context, clientID, paymentID string) (Payment, error) {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	const q = `
		SELECT id::text, request_id::text, client_id::text, client_reference, idempotency_key,
		       request_hash, amount, currency, callback_url, status, provider_reference,
		       failure_code, failure_reason, request_received_at, accepted_at,
		       processing_started_at, processing_completed_at, processing_duration_ms,
		       created_at, updated_at
		FROM payments
		WHERE id = $1 AND client_id = $2
	`
	p, err := scanPayment(r.pool.QueryRow(qCtx, q, paymentID, clientID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Payment{}, ErrPaymentNotFound
	}
	if err != nil {
		return Payment{}, fmt.Errorf("get payment by id: %w", err)
	}
	return p, nil
}

func (r *PostgresRepository) GetPaymentTimeline(ctx context.Context, clientID, paymentID string) (PaymentTimeline, error) {
	return r.getTimeline(ctx, &clientID, paymentID)
}

func (r *PostgresRepository) GetPaymentByIDAdmin(ctx context.Context, paymentID string) (PaymentTimeline, error) {
	return r.getTimeline(ctx, nil, paymentID)
}

func (r *PostgresRepository) getTimeline(ctx context.Context, clientID *string, paymentID string) (PaymentTimeline, error) {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return PaymentTimeline{}, fmt.Errorf("begin timeline read tx: %w", err)
	}
	defer func() { _ = tx.Rollback(qCtx) }()

	var p Payment
	if clientID != nil {
		const paymentSQL = `
			SELECT id::text, request_id::text, client_id::text, client_reference, idempotency_key,
			       request_hash, amount, currency, callback_url, status, provider_reference,
			       failure_code, failure_reason, request_received_at, accepted_at,
			       processing_started_at, processing_completed_at, processing_duration_ms,
			       created_at, updated_at
			FROM payments
			WHERE id = $1 AND client_id = $2
		`
		p, err = scanPayment(tx.QueryRow(qCtx, paymentSQL, paymentID, *clientID))
	} else {
		const paymentAdminSQL = `
			SELECT id::text, request_id::text, client_id::text, client_reference, idempotency_key,
			       request_hash, amount, currency, callback_url, status, provider_reference,
			       failure_code, failure_reason, request_received_at, accepted_at,
			       processing_started_at, processing_completed_at, processing_duration_ms,
			       created_at, updated_at
			FROM payments
			WHERE id = $1
		`
		p, err = scanPayment(tx.QueryRow(qCtx, paymentAdminSQL, paymentID))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return PaymentTimeline{}, ErrPaymentNotFound
	}
	if err != nil {
		return PaymentTimeline{}, fmt.Errorf("get payment for timeline: %w", err)
	}

	const eventsSQL = `
		SELECT id::text, event_type, status, attempt_count, created_at, delivered_at, last_error
		FROM webhook_events
		WHERE payment_id = $1 AND client_id = $2
		ORDER BY created_at ASC
	`
	eventRows, err := tx.Query(qCtx, eventsSQL, p.ID, p.ClientID)
	if err != nil {
		return PaymentTimeline{}, fmt.Errorf("query webhook events for timeline: %w", err)
	}
	var events []WebhookEventView
	for eventRows.Next() {
		var ev WebhookEventView
		if err := eventRows.Scan(
			&ev.EventID,
			&ev.EventType,
			&ev.Status,
			&ev.AttemptCount,
			&ev.CreatedAt,
			&ev.DeliveredAt,
			&ev.LastError,
		); err != nil {
			eventRows.Close()
			return PaymentTimeline{}, fmt.Errorf("scan webhook event view: %w", err)
		}
		events = append(events, ev)
	}
	if err := eventRows.Err(); err != nil {
		eventRows.Close()
		return PaymentTimeline{}, fmt.Errorf("iterate webhook events: %w", err)
	}
	eventRows.Close()

	const deliveriesSQL = `
		SELECT wd.id::text, wd.event_id::text, wd.callback_url, wd.attempt_number,
		       wd.http_status_code, wd.delivery_status, wd.attempted_at,
		       wd.completed_at, wd.duration_ms, wd.error_message
		FROM webhook_deliveries wd
		JOIN webhook_events we ON we.id = wd.event_id
		WHERE we.payment_id = $1 AND we.client_id = $2
		ORDER BY wd.attempted_at ASC, wd.attempt_number ASC
	`
	delRows, err := tx.Query(qCtx, deliveriesSQL, p.ID, p.ClientID)
	if err != nil {
		return PaymentTimeline{}, fmt.Errorf("query webhook deliveries for timeline: %w", err)
	}
	var deliveries []WebhookDeliveryView
	for delRows.Next() {
		var dv WebhookDeliveryView
		if err := delRows.Scan(
			&dv.DeliveryID,
			&dv.EventID,
			&dv.CallbackURL,
			&dv.AttemptNumber,
			&dv.HTTPStatusCode,
			&dv.DeliveryStatus,
			&dv.AttemptedAt,
			&dv.CompletedAt,
			&dv.DurationMs,
			&dv.ErrorMessage,
		); err != nil {
			delRows.Close()
			return PaymentTimeline{}, fmt.Errorf("scan webhook delivery view: %w", err)
		}
		deliveries = append(deliveries, dv)
	}
	if err := delRows.Err(); err != nil {
		delRows.Close()
		return PaymentTimeline{}, fmt.Errorf("iterate webhook deliveries: %w", err)
	}
	delRows.Close()

	if err := tx.Commit(qCtx); err != nil {
		return PaymentTimeline{}, fmt.Errorf("commit timeline read tx: %w", err)
	}

	milestones := buildTimelineMilestones(p, events, deliveries)
	return PaymentTimeline{
		Payment:           p,
		WebhookEvents:     events,
		WebhookDeliveries: deliveries,
		Milestones:        milestones,
	}, nil
}

func buildTimelineMilestones(p Payment, events []WebhookEventView, deliveries []WebhookDeliveryView) []TimelineEvent {
	var out []TimelineEvent
	out = append(out, TimelineEvent{
		Stage:       "request_received",
		Timestamp:   p.RequestReceivedAt,
		Description: "HTTP payment request received",
		Details:     map[string]any{"request_id": p.RequestID},
	})
	out = append(out, TimelineEvent{
		Stage:       "accepted",
		Timestamp:   p.AcceptedAt,
		Description: "Payment record and background job committed",
		Details:     map[string]any{"payment_id": p.ID},
	})
	if p.ProcessingStartedAt != nil {
		out = append(out, TimelineEvent{
			Stage:       "processing_started",
			Timestamp:   *p.ProcessingStartedAt,
			Description: "Background worker began payment processing",
		})
	}
	if p.ProcessingCompletedAt != nil {
		out = append(out, TimelineEvent{
			Stage:       "processing_completed",
			Timestamp:   *p.ProcessingCompletedAt,
			Description: fmt.Sprintf("Payment processing finished with status %s", p.Status),
			Details: map[string]any{
				"status":                 p.Status,
				"processing_duration_ms": p.ProcessingDurationMs,
			},
		})
	}
	for _, ev := range events {
		out = append(out, TimelineEvent{
			Stage:       "webhook_event_created",
			Timestamp:   ev.CreatedAt,
			Description: fmt.Sprintf("Outbox webhook event %s created", ev.EventType),
			Details:     map[string]any{"event_id": ev.EventID, "event_type": ev.EventType},
		})
	}
	for _, dv := range deliveries {
		out = append(out, TimelineEvent{
			Stage:       "webhook_delivery_attempted",
			Timestamp:   dv.AttemptedAt,
			Description: fmt.Sprintf("Outbound webhook delivery attempt #%d started", dv.AttemptNumber),
			Details:     map[string]any{"delivery_id": dv.DeliveryID, "event_id": dv.EventID},
		})
		if dv.CompletedAt != nil {
			out = append(out, TimelineEvent{
				Stage:       "webhook_delivery_completed",
				Timestamp:   *dv.CompletedAt,
				Description: fmt.Sprintf("Outbound webhook delivery attempt #%d finished (%s)", dv.AttemptNumber, dv.DeliveryStatus),
				Details: map[string]any{
					"delivery_id":      dv.DeliveryID,
					"http_status_code": dv.HTTPStatusCode,
					"duration_ms":      dv.DurationMs,
					"delivery_status":  dv.DeliveryStatus,
				},
			})
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Timestamp.Before(out[j].Timestamp)
	})
	return out
}

func (r *PostgresRepository) ClaimNextJob(ctx context.Context, workerID string, lease time.Duration, startedAt time.Time) (*ClaimedJob, error) {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("begin claim job tx: %w", err)
	}
	defer func() { _ = tx.Rollback(qCtx) }()

	const selectJobSQL = `
		SELECT pj.id::text, pj.payment_id::text, pj.status, pj.attempt_count, pj.max_attempts,
		       pj.available_at, pj.created_at, pj.updated_at,
		       p.request_id::text, p.client_id::text, p.client_reference, p.idempotency_key,
		       p.request_hash, p.amount, p.currency, p.callback_url, p.status,
		       p.provider_reference, p.failure_code, p.failure_reason,
		       p.request_received_at, p.accepted_at, p.processing_started_at,
		       p.processing_completed_at, p.processing_duration_ms,
		       p.created_at, p.updated_at
		FROM payment_jobs pj
		JOIN payments p ON p.id = pj.payment_id
		WHERE pj.status = 'pending'
		  AND pj.available_at <= NOW()
		  AND p.status = 'pending'
		ORDER BY pj.available_at ASC, pj.created_at ASC
		FOR UPDATE OF pj, p SKIP LOCKED
		LIMIT 1
	`

	var cj ClaimedJob
	var jobStatusStr, payStatusStr string
	err = tx.QueryRow(qCtx, selectJobSQL).Scan(
		&cj.Job.ID,
		&cj.Job.PaymentID,
		&jobStatusStr,
		&cj.Job.AttemptCount,
		&cj.Job.MaxAttempts,
		&cj.Job.AvailableAt,
		&cj.Job.CreatedAt,
		&cj.Job.UpdatedAt,
		&cj.Payment.RequestID,
		&cj.Payment.ClientID,
		&cj.Payment.ClientReference,
		&cj.Payment.IdempotencyKey,
		&cj.Payment.RequestHash,
		&cj.Payment.Amount,
		&cj.Payment.Currency,
		&cj.Payment.CallbackURL,
		&payStatusStr,
		&cj.Payment.ProviderReference,
		&cj.Payment.FailureCode,
		&cj.Payment.FailureReason,
		&cj.Payment.RequestReceivedAt,
		&cj.Payment.AcceptedAt,
		&cj.Payment.ProcessingStartedAt,
		&cj.Payment.ProcessingCompletedAt,
		&cj.Payment.ProcessingDurationMs,
		&cj.Payment.CreatedAt,
		&cj.Payment.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("select next claimable job: %w", err)
	}

	cj.Payment.ID = cj.Job.PaymentID
	if !CanTransition(Status(payStatusStr), StatusProcessing) {
		return nil, fmt.Errorf("%w: %s -> processing", ErrInvalidTransition, payStatusStr)
	}

	leaseMs := lease.Milliseconds()
	if leaseMs <= 0 {
		leaseMs = 30000
	}
	startedUTC := startedAt.UTC()

	const updateJobSQL = `
		UPDATE payment_jobs
		SET status = 'processing',
		    attempt_count = attempt_count + 1,
		    worker_id = $2,
		    lease_token = gen_random_uuid(),
		    locked_until = NOW() + ($3 * INTERVAL '1 millisecond')
		WHERE id = $1
		RETURNING attempt_count, locked_until, lease_token::text, updated_at
	`
	err = tx.QueryRow(qCtx, updateJobSQL, cj.Job.ID, workerID, leaseMs).Scan(
		&cj.Job.AttemptCount,
		&cj.Job.LockedUntil,
		&cj.Job.LeaseToken,
		&cj.Job.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("lease payment job: %w", err)
	}
	cj.Job.Status = JobProcessing
	cj.Job.WorkerID = &workerID

	const updatePaymentSQL = `
		UPDATE payments
		SET status = 'processing',
		    processing_started_at = $2
		WHERE id = $1
		RETURNING updated_at
	`
	if err := tx.QueryRow(qCtx, updatePaymentSQL, cj.Payment.ID, startedUTC).Scan(&cj.Payment.UpdatedAt); err != nil {
		return nil, fmt.Errorf("transition payment to processing: %w", err)
	}
	cj.Payment.Status = StatusProcessing
	cj.Payment.ProcessingStartedAt = &startedUTC

	if err := tx.Commit(qCtx); err != nil {
		return nil, fmt.Errorf("commit claim job tx: %w", err)
	}
	return &cj, nil
}

func (r *PostgresRepository) FinalizePaymentWithOutbox(ctx context.Context, params FinalizeParams) error {
	if !CanTransition(StatusProcessing, params.Outcome) {
		return fmt.Errorf("%w: processing -> %s", ErrInvalidTransition, params.Outcome)
	}

	return database.RetryTx(ctx, 3, func() error {
		qCtx, cancel := r.withTimeout(ctx)
		defer cancel()

		tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{})
		if err != nil {
			return fmt.Errorf("begin finalize payment tx: %w", err)
		}
		defer func() { _ = tx.Rollback(qCtx) }()

		// Fence strictly on BOTH worker_id and per-claim lease_token so a stalled worker
		// can never overwrite a recovered or newer state transition even across restarts.
		const updatePaymentSQL = `
			UPDATE payments p
			SET status = $2,
			    provider_reference = COALESCE($3, p.provider_reference),
			    failure_code = $4,
			    failure_reason = $5,
			    processing_completed_at = $6,
			    processing_duration_ms = $7
			FROM payment_jobs pj
			WHERE p.id = $1
			  AND p.status = 'processing'
			  AND pj.payment_id = p.id
			  AND pj.status = 'processing'
			  AND pj.worker_id = $8
			  AND pj.lease_token = $9::uuid
			RETURNING p.client_id::text, p.client_reference, p.amount, p.currency
		`
		var clientID, clientRef, currency string
		var amount int64
		err = tx.QueryRow(qCtx, updatePaymentSQL,
			params.PaymentID,
			string(params.Outcome),
			params.ProviderReference,
			params.FailureCode,
			params.FailureReason,
			params.ProcessingCompletedAt.UTC(),
			params.ProcessingDurationMs,
			params.WorkerID,
			params.LeaseToken,
		).Scan(&clientID, &clientRef, &amount, &currency)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleWorkerLease
		}
		if err != nil {
			return fmt.Errorf("update payment outcome: %w", err)
		}

		jobStatus := JobCompleted
		if params.Outcome == StatusUnknown {
			jobStatus = JobReconcileRequired
		}
		const updateJobSQL = `
			UPDATE payment_jobs
			SET status = $2,
			    locked_until = NULL,
			    worker_id = NULL,
			    lease_token = NULL,
			    last_error = $3
			WHERE payment_id = $1
		`
		if _, err := tx.Exec(qCtx, updateJobSQL, params.PaymentID, string(jobStatus), params.FailureReason); err != nil {
			return fmt.Errorf("finalize payment job: %w", err)
		}

		if params.Outcome == StatusSucceeded || params.Outcome == StatusFailed {
			if err := insertOutboxEventTx(qCtx, tx, outboxInsert{
				EventID:         params.EventID,
				PaymentID:       params.PaymentID,
				ClientID:        clientID,
				ClientReference: clientRef,
				Amount:          amount,
				Currency:        currency,
				Status:          params.Outcome,
				MaxAttempts:     params.WebhookMaxAttempts,
				CreatedAt:       params.EventCreatedAt.UTC(),
			}); err != nil {
				return err
			}
		}

		if err := tx.Commit(qCtx); err != nil {
			return fmt.Errorf("commit finalize payment tx: %w", err)
		}
		return nil
	})
}

func (r *PostgresRepository) RecoverExpiredJobs(ctx context.Context, _ time.Time) (int64, error) {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{})
	if err != nil {
		return 0, fmt.Errorf("begin recover expired jobs tx: %w", err)
	}
	defer func() { _ = tx.Rollback(qCtx) }()

	// When a worker crashes after starting processing (p.status = 'processing'),
	// move the payment safely to 'unknown' (never blindly re-charge) and clear lease_token.
	const recoverSQL = `
		WITH expired AS (
			SELECT pj.id AS job_id, pj.payment_id, p.status AS payment_status, p.processing_started_at
			FROM payment_jobs pj
			JOIN payments p ON p.id = pj.payment_id
			WHERE pj.status = 'processing'
			  AND pj.locked_until < NOW()
			FOR UPDATE OF pj, p SKIP LOCKED
		),
		mark_unknown AS (
			UPDATE payments p
			SET status = 'unknown',
			    failure_code = 'worker_lease_expired',
			    failure_reason = 'worker crashed or lease expired during processing; reconciliation required',
			    processing_completed_at = GREATEST(NOW(), e.processing_started_at),
			    processing_duration_ms = GREATEST(
			        0,
			        FLOOR(EXTRACT(EPOCH FROM (GREATEST(NOW(), e.processing_started_at) - e.processing_started_at)) * 1000)::BIGINT
			    )
			FROM expired e
			WHERE p.id = e.payment_id
			  AND e.payment_status = 'processing'
			RETURNING p.id
		),
		update_jobs AS (
			UPDATE payment_jobs pj
			SET status = CASE
			        WHEN e.payment_status IN ('processing', 'unknown') THEN 'reconcile_required'
			        WHEN e.payment_status IN ('succeeded', 'failed') THEN 'completed'
			        ELSE 'pending'
			    END,
			    locked_until = NULL,
			    worker_id = NULL,
			    lease_token = NULL,
			    last_error = CASE
			        WHEN e.payment_status = 'processing' THEN 'worker lease expired during processing'
			        ELSE pj.last_error
			    END
			FROM expired e
			WHERE pj.id = e.job_id
			RETURNING pj.id
		)
		SELECT COUNT(*) FROM update_jobs
	`

	var recovered int64
	if err := tx.QueryRow(qCtx, recoverSQL).Scan(&recovered); err != nil {
		return 0, fmt.Errorf("recover expired payment jobs: %w", err)
	}

	if err := tx.Commit(qCtx); err != nil {
		return 0, fmt.Errorf("commit recover expired jobs tx: %w", err)
	}
	return recovered, nil
}

func (r *PostgresRepository) ReconcileUnknownPayment(ctx context.Context, params ReconcileParams) error {
	if !CanTransition(StatusUnknown, params.Outcome) {
		return fmt.Errorf("%w: unknown -> %s", ErrInvalidTransition, params.Outcome)
	}

	return database.RetryTx(ctx, 3, func() error {
		qCtx, cancel := r.withTimeout(ctx)
		defer cancel()

		tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{})
		if err != nil {
			return fmt.Errorf("begin reconcile tx: %w", err)
		}
		defer func() { _ = tx.Rollback(qCtx) }()

		const updateSQL = `
			UPDATE payments
			SET status = $2,
			    provider_reference = COALESCE($3, provider_reference),
			    failure_code = $4,
			    failure_reason = $5
			WHERE id = $1 AND status = 'unknown'
			RETURNING client_id::text, client_reference, amount, currency
		`
		var clientID, clientRef, currency string
		var amount int64
		err = tx.QueryRow(qCtx, updateSQL,
			params.PaymentID,
			string(params.Outcome),
			params.ProviderReference,
			params.FailureCode,
			params.FailureReason,
		).Scan(&clientID, &clientRef, &amount, &currency)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidTransition
		}
		if err != nil {
			return fmt.Errorf("reconcile payment update: %w", err)
		}

		if _, err := tx.Exec(qCtx, `
			UPDATE payment_jobs
			SET status = 'completed',
			    locked_until = NULL,
			    worker_id = NULL,
			    lease_token = NULL,
			    last_error = $2
			WHERE payment_id = $1
		`, params.PaymentID, params.FailureReason); err != nil {
			return fmt.Errorf("update job after reconciliation: %w", err)
		}

		if err := insertOutboxEventTx(qCtx, tx, outboxInsert{
			EventID:         params.EventID,
			PaymentID:       params.PaymentID,
			ClientID:        clientID,
			ClientReference: clientRef,
			Amount:          amount,
			Currency:        currency,
			Status:          params.Outcome,
			MaxAttempts:     params.WebhookMaxAttempts,
			CreatedAt:       params.EventCreatedAt.UTC(),
		}); err != nil {
			return err
		}

		if params.OperatorID != "" {
			reason := params.AuditReason
			if reason == "" {
				reason = fmt.Sprintf("reconciled unknown payment to %s", params.Outcome)
			}
			meta, _ := json.Marshal(map[string]any{
				"outcome":            params.Outcome,
				"provider_reference": params.ProviderReference,
				"event_id":           params.EventID,
			})
			if err := insertOperatorAuditTx(qCtx, tx, params.OperatorID, "reconcile_payment", "payment", params.PaymentID, reason, meta); err != nil {
				return err
			}
		}

		if err := tx.Commit(qCtx); err != nil {
			return fmt.Errorf("commit reconcile tx: %w", err)
		}
		return nil
	})
}

func (r *PostgresRepository) ListUnknownPayments(ctx context.Context, limit int) ([]UnknownPaymentSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	rows, err := r.pool.Query(qCtx, `
		SELECT id::text, client_id::text, client_reference, amount, currency,
		       failure_code, failure_reason, processing_started_at, processing_completed_at, updated_at
		FROM payments
		WHERE status = 'unknown'
		ORDER BY updated_at ASC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list unknown payments: %w", err)
	}
	defer rows.Close()

	out := make([]UnknownPaymentSummary, 0)
	for rows.Next() {
		var item UnknownPaymentSummary
		if err := rows.Scan(
			&item.PaymentID,
			&item.ClientID,
			&item.ClientReference,
			&item.Amount,
			&item.Currency,
			&item.FailureCode,
			&item.FailureReason,
			&item.ProcessingStartedAt,
			&item.ProcessingCompletedAt,
			&item.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan unknown payment: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (r *PostgresRepository) ListExpiredJobs(ctx context.Context, limit int) ([]ExpiredJobSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	rows, err := r.pool.Query(qCtx, `
		SELECT id::text, payment_id::text, status, attempt_count, worker_id, locked_until, last_error, updated_at
		FROM payment_jobs
		WHERE (status = 'processing' AND locked_until < NOW())
		   OR status = 'reconcile_required'
		ORDER BY updated_at ASC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list expired jobs: %w", err)
	}
	defer rows.Close()

	out := make([]ExpiredJobSummary, 0)
	for rows.Next() {
		var item ExpiredJobSummary
		var statusStr string
		if err := rows.Scan(
			&item.JobID,
			&item.PaymentID,
			&statusStr,
			&item.AttemptCount,
			&item.WorkerID,
			&item.LockedUntil,
			&item.LastError,
			&item.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan expired job: %w", err)
		}
		item.Status = JobStatus(statusStr)
		out = append(out, item)
	}
	return out, rows.Err()
}

func (r *PostgresRepository) AddClientAPIKey(ctx context.Context, clientID, prefix string, hash []byte, label string, expiresAt *time.Time, operatorID, reason string) error {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin add client api key tx: %w", err)
	}
	defer func() { _ = tx.Rollback(qCtx) }()

	if label == "" {
		label = "rotated"
	}
	if _, err := tx.Exec(qCtx, `
		INSERT INTO client_api_keys (client_id, api_key_prefix, api_key_hash, label, expires_at)
		VALUES ($1, $2, $3, $4, $5)
	`, clientID, prefix, hash, label, expiresAt); err != nil {
		return fmt.Errorf("insert client api key: %w", err)
	}

	if operatorID != "" {
		meta, _ := json.Marshal(map[string]any{"api_key_prefix": prefix, "label": label})
		if err := insertOperatorAuditTx(qCtx, tx, operatorID, "add_client_api_key", "client", clientID, reason, meta); err != nil {
			return err
		}
	}
	return tx.Commit(qCtx)
}

func (r *PostgresRepository) RevokeClientAPIKey(ctx context.Context, prefix, operatorID, reason string) error {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin revoke client api key tx: %w", err)
	}
	defer func() { _ = tx.Rollback(qCtx) }()

	var clientID string
	err = tx.QueryRow(qCtx, `
		UPDATE client_api_keys
		SET revoked_at = NOW()
		WHERE api_key_prefix = $1 AND revoked_at IS NULL
		RETURNING client_id::text
	`, prefix).Scan(&clientID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrKeyNotFound
	}
	if err != nil {
		return fmt.Errorf("revoke client api key: %w", err)
	}

	if operatorID != "" {
		meta, _ := json.Marshal(map[string]any{"api_key_prefix": prefix})
		if err := insertOperatorAuditTx(qCtx, tx, operatorID, "revoke_client_api_key", "client", clientID, reason, meta); err != nil {
			return err
		}
	}
	return tx.Commit(qCtx)
}

func (r *PostgresRepository) ListClientsForKeyRotation(ctx context.Context, targetVersion int16) ([]Client, error) {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	rows, err := r.pool.Query(qCtx, `
		SELECT id::text, name, api_key_prefix, api_key_hash, webhook_secret_encrypted,
		       webhook_secret_version, allowed_callback_hosts, is_active, created_at, updated_at
		FROM clients
		WHERE webhook_secret_version <> $1
	`, targetVersion)
	if err != nil {
		return nil, fmt.Errorf("list clients for key rotation: %w", err)
	}
	defer rows.Close()

	var out []Client
	for rows.Next() {
		var c Client
		if err := rows.Scan(
			&c.ID,
			&c.Name,
			&c.APIKeyPrefix,
			&c.APIKeyHash,
			&c.WebhookSecretEncrypted,
			&c.WebhookSecretVersion,
			&c.AllowedCallbackHosts,
			&c.IsActive,
			&c.CreatedAt,
			&c.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan client for rotation: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *PostgresRepository) UpdateClientEncryptedSecret(ctx context.Context, clientID string, newVersion int16, encrypted []byte, operatorID, reason string) error {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin rotate client secret tx: %w", err)
	}
	defer func() { _ = tx.Rollback(qCtx) }()

	tag, err := tx.Exec(qCtx, `
		UPDATE clients
		SET webhook_secret_encrypted = $2,
		    webhook_secret_version = $3
		WHERE id = $1
	`, clientID, encrypted, newVersion)
	if err != nil {
		return fmt.Errorf("update encrypted webhook secret: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errors.New("client not found")
	}

	if operatorID != "" {
		meta, _ := json.Marshal(map[string]any{"new_secret_version": newVersion})
		if err := insertOperatorAuditTx(qCtx, tx, operatorID, "rotate_webhook_encryption_key", "client", clientID, reason, meta); err != nil {
			return err
		}
	}
	return tx.Commit(qCtx)
}

func insertOperatorAuditTx(ctx context.Context, tx pgx.Tx, operatorID, action, targetType, targetID, reason string, metadata []byte) error {
	if len(metadata) == 0 {
		metadata = []byte("{}")
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO operator_audit_logs (operator_id, action, target_type, target_id, reason, metadata)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb)
	`, operatorID, action, targetType, targetID, reason, string(metadata))
	if err != nil {
		return fmt.Errorf("insert operator audit log: %w", err)
	}
	return nil
}

type outboxInsert struct {
	EventID         string
	PaymentID       string
	ClientID        string
	ClientReference string
	Amount          int64
	Currency        string
	Status          Status
	MaxAttempts     int
	CreatedAt       time.Time
}

type webhookEventEnvelope struct {
	EventID   string           `json:"event_id"`
	Event     WebhookEventType `json:"event"`
	CreatedAt string           `json:"created_at"`
	Data      webhookEventData `json:"data"`
}

type webhookEventData struct {
	PaymentID       string `json:"payment_id"`
	ClientReference string `json:"client_reference"`
	Amount          int64  `json:"amount"`
	Currency        string `json:"currency"`
	Status          Status `json:"status"`
}

func insertOutboxEventTx(ctx context.Context, tx pgx.Tx, in outboxInsert) error {
	eventType := EventPaymentSucceeded
	if in.Status == StatusFailed {
		eventType = EventPaymentFailed
	} else if in.Status != StatusSucceeded {
		return fmt.Errorf("cannot create webhook outbox event for non-final status %s", in.Status)
	}

	payloadStruct := webhookEventEnvelope{
		EventID:   in.EventID,
		Event:     eventType,
		CreatedAt: in.CreatedAt.UTC().Format(time.RFC3339Nano),
		Data: webhookEventData{
			PaymentID:       in.PaymentID,
			ClientReference: in.ClientReference,
			Amount:          in.Amount,
			Currency:        in.Currency,
			Status:          in.Status,
		},
	}
	payloadBytes, err := json.Marshal(payloadStruct)
	if err != nil {
		return fmt.Errorf("marshal webhook outbox payload: %w", err)
	}

	maxAttempts := in.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}

	// Enforce (payment_id, client_id) ownership in the SQL query itself rather than a redundant composite FK.
	const insertOutboxSQL = `
		INSERT INTO webhook_events (id, payment_id, client_id, event_type, payload, status, max_attempts, next_attempt_at, created_at)
		SELECT $1, p.id, p.client_id, $4, $5::jsonb, 'pending', $6, $7, $7
		FROM payments p
		WHERE p.id = $2 AND p.client_id = $3
		ON CONFLICT (payment_id, event_type) DO NOTHING
	`
	tag, err := tx.Exec(ctx, insertOutboxSQL,
		in.EventID,
		in.PaymentID,
		in.ClientID,
		string(eventType),
		string(payloadBytes),
		maxAttempts,
		in.CreatedAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("insert webhook outbox event: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// Verify whether conflict occurred or payment/client mismatch happened.
		var matches bool
		if checkErr := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM payments WHERE id = $1 AND client_id = $2)`, in.PaymentID, in.ClientID).Scan(&matches); checkErr != nil {
			return fmt.Errorf("verify payment client ownership for outbox: %w", checkErr)
		}
		if !matches {
			return fmt.Errorf("payment %s does not belong to client %s", in.PaymentID, in.ClientID)
		}
	}
	return nil
}

func scanPayment(row pgx.Row) (Payment, error) {
	var p Payment
	var statusStr string
	err := row.Scan(
		&p.ID,
		&p.RequestID,
		&p.ClientID,
		&p.ClientReference,
		&p.IdempotencyKey,
		&p.RequestHash,
		&p.Amount,
		&p.Currency,
		&p.CallbackURL,
		&statusStr,
		&p.ProviderReference,
		&p.FailureCode,
		&p.FailureReason,
		&p.RequestReceivedAt,
		&p.AcceptedAt,
		&p.ProcessingStartedAt,
		&p.ProcessingCompletedAt,
		&p.ProcessingDurationMs,
		&p.CreatedAt,
		&p.UpdatedAt,
	)
	if err != nil {
		return Payment{}, err
	}
	p.Status = Status(statusStr)
	return p, nil
}
