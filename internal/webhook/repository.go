package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-service/internal/database"
	"payment-service/internal/payment"
)

var (
	ErrStaleWebhookLease = errors.New("stale webhook worker lease")
	ErrEventNotFound     = errors.New("webhook event not found")
	ErrEventNotRetryable = errors.New("webhook event cannot be manually retried in its current state")
)

// Repository encapsulates durable PostgreSQL outbox event, delivery, and operator persistence.
type Repository interface {
	ClaimNextEvent(ctx context.Context, workerID string, lease time.Duration, maxAttempts int) (*ClaimedEvent, error)
	RecordAttemptAndUpdateEvent(ctx context.Context, params RecordAttemptParams) error
	RecoverExpiredEvents(ctx context.Context, maxAttempts int) (int64, error)
	GetDeliveryHistoryByPayment(ctx context.Context, clientID, paymentID string) (DeliveryHistoryResponse, error)
	ListFailedEvents(ctx context.Context, limit int) ([]FailedEventSummary, error)
	RetryFailedEventAudited(ctx context.Context, eventID string, extraAttempts int, operatorID, reason string) error
}

// PostgresRepository implements Repository using pgxpool, bounded timeouts, and SKIP LOCKED leases.
type PostgresRepository struct {
	pool         *pgxpool.Pool
	queryTimeout time.Duration
}

// NewPostgresRepository creates a PostgreSQL-backed webhook repository with default 5s query timeout.
func NewPostgresRepository(pool *pgxpool.Pool) *PostgresRepository {
	return NewPostgresRepositoryWithTimeout(pool, 5*time.Second)
}

// NewPostgresRepositoryWithTimeout creates a PostgreSQL-backed webhook repository with explicit query timeout.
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

func (r *PostgresRepository) ClaimNextEvent(ctx context.Context, workerID string, lease time.Duration, maxAttempts int) (*ClaimedEvent, error) {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	leaseMs := lease.Milliseconds()
	if leaseMs <= 0 {
		leaseMs = 30000
	}
	if maxAttempts <= 0 {
		maxAttempts = 5
	}

	const q = `
		WITH next_ev AS (
			SELECT we.id
			FROM webhook_events we
			WHERE we.status IN ('pending', 'retrying')
			  AND we.next_attempt_at <= NOW()
			  AND (we.locked_until IS NULL OR we.locked_until < NOW())
			  AND we.attempt_count < we.max_attempts
			ORDER BY we.next_attempt_at ASC, we.created_at ASC
			FOR UPDATE OF we SKIP LOCKED
			LIMIT 1
		)
		UPDATE webhook_events we
		SET attempt_count = we.attempt_count + 1,
		    worker_id = $1,
		    lease_token = gen_random_uuid(),
		    locked_until = NOW() + ($2 * INTERVAL '1 millisecond')
		FROM next_ev, payments p, clients c
		WHERE we.id = next_ev.id
		  AND p.id = we.payment_id
		  AND p.client_id = we.client_id
		  AND c.id = p.client_id
		RETURNING we.id::text, we.payment_id::text, we.client_id::text, we.event_type,
		          we.payload::text, we.status, we.attempt_count, we.max_attempts,
		          we.created_at, p.callback_url, c.webhook_secret_encrypted,
		          c.webhook_secret_version, c.allowed_callback_hosts, we.lease_token::text
	`

	var ev ClaimedEvent
	var payloadText string
	var statusStr string
	err := r.pool.QueryRow(qCtx, q, workerID, leaseMs).Scan(
		&ev.ID,
		&ev.PaymentID,
		&ev.ClientID,
		&ev.EventType,
		&payloadText,
		&statusStr,
		&ev.AttemptCount,
		&ev.MaxAttempts,
		&ev.CreatedAt,
		&ev.CallbackURL,
		&ev.WebhookSecretEncrypted,
		&ev.WebhookSecretVersion,
		&ev.AllowedCallbackHosts,
		&ev.LeaseToken,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claim next webhook event: %w", err)
	}
	ev.PayloadJSON = []byte(payloadText)
	ev.Status = DeliveryStatus(statusStr)
	ev.WorkerID = workerID
	return &ev, nil
}

func (r *PostgresRepository) RecordAttemptAndUpdateEvent(ctx context.Context, params RecordAttemptParams) error {
	return database.RetryTx(ctx, 3, func() error {
		qCtx, cancel := r.withTimeout(ctx)
		defer cancel()

		tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{})
		if err != nil {
			return fmt.Errorf("begin record webhook attempt tx: %w", err)
		}
		defer func() { _ = tx.Rollback(qCtx) }()

		var deliveredAt *time.Time
		if params.EventStatus == StatusDelivered {
			t := params.CompletedAt.UTC()
			deliveredAt = &t
		}

		// Fence strictly on worker_id, lease_token, and attempt_count so a stalled worker
		// cannot clobber a newer lease or create duplicate delivery state.
		const updateEventSQL = `
			UPDATE webhook_events
			SET status = $5,
			    next_attempt_at = $6,
			    delivered_at = $7,
			    last_error = $8,
			    locked_until = NULL,
			    worker_id = NULL,
			    lease_token = NULL
			WHERE id = $1
			  AND worker_id = $2
			  AND lease_token = $3::uuid
			  AND attempt_count = $4
		`
		tag, err := tx.Exec(qCtx, updateEventSQL,
			params.EventID,
			params.WorkerID,
			params.LeaseToken,
			params.AttemptNumber,
			string(params.EventStatus),
			params.NextAttemptAt.UTC(),
			deliveredAt,
			params.ErrorMessage,
		)
		if err != nil {
			return fmt.Errorf("update webhook event status: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrStaleWebhookLease
		}

		const insertDeliverySQL = `
			INSERT INTO webhook_deliveries (
				id, event_id, callback_url, attempt_number, http_status_code,
				delivery_status, attempted_at, completed_at, duration_ms,
				response_body, error_message
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		`
		if _, err := tx.Exec(qCtx, insertDeliverySQL,
			params.DeliveryID,
			params.EventID,
			params.CallbackURL,
			params.AttemptNumber,
			params.HTTPStatusCode,
			string(params.AttemptStatus),
			params.AttemptedAt.UTC(),
			params.CompletedAt.UTC(),
			params.DurationMs,
			params.ResponseBody,
			params.ErrorMessage,
		); err != nil {
			return fmt.Errorf("insert webhook delivery attempt: %w", err)
		}

		if err := tx.Commit(qCtx); err != nil {
			return fmt.Errorf("commit webhook attempt tx: %w", err)
		}
		return nil
	})
}

func (r *PostgresRepository) RecoverExpiredEvents(ctx context.Context, maxAttempts int) (int64, error) {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	const q = `
		UPDATE webhook_events
		SET status = 'failed',
		    locked_until = NULL,
		    worker_id = NULL,
		    lease_token = NULL,
		    last_error = COALESCE(last_error, 'dispatcher lease expired on final attempt')
		WHERE status IN ('pending', 'retrying')
		  AND locked_until IS NOT NULL
		  AND locked_until < NOW()
		  AND attempt_count >= max_attempts
	`
	tag, err := r.pool.Exec(qCtx, q)
	if err != nil {
		return 0, fmt.Errorf("recover exhausted webhook events: %w", err)
	}
	return tag.RowsAffected(), nil
}

func (r *PostgresRepository) GetDeliveryHistoryByPayment(ctx context.Context, clientID, paymentID string) (DeliveryHistoryResponse, error) {
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return DeliveryHistoryResponse{}, fmt.Errorf("begin delivery history read tx: %w", err)
	}
	defer func() { _ = tx.Rollback(qCtx) }()

	var exists bool
	if err := tx.QueryRow(qCtx,
		`SELECT EXISTS(SELECT 1 FROM payments WHERE id = $1 AND client_id = $2)`,
		paymentID, clientID,
	).Scan(&exists); err != nil {
		return DeliveryHistoryResponse{}, fmt.Errorf("check payment ownership: %w", err)
	}
	if !exists {
		return DeliveryHistoryResponse{}, payment.ErrPaymentNotFound
	}

	const eventsSQL = `
		SELECT id::text, event_type, status, attempt_count, created_at, delivered_at, last_error
		FROM webhook_events
		WHERE payment_id = $1 AND client_id = $2
		ORDER BY created_at ASC
	`
	evRows, err := tx.Query(qCtx, eventsSQL, paymentID, clientID)
	if err != nil {
		return DeliveryHistoryResponse{}, fmt.Errorf("query payment webhook events: %w", err)
	}

	events := make([]payment.WebhookEventView, 0)
	for evRows.Next() {
		var ev payment.WebhookEventView
		if err := evRows.Scan(
			&ev.EventID,
			&ev.EventType,
			&ev.Status,
			&ev.AttemptCount,
			&ev.CreatedAt,
			&ev.DeliveredAt,
			&ev.LastError,
		); err != nil {
			evRows.Close()
			return DeliveryHistoryResponse{}, fmt.Errorf("scan webhook event: %w", err)
		}
		events = append(events, ev)
	}
	if err := evRows.Err(); err != nil {
		evRows.Close()
		return DeliveryHistoryResponse{}, fmt.Errorf("iterate webhook events: %w", err)
	}
	evRows.Close()

	const deliveriesSQL = `
		SELECT wd.id::text, wd.event_id::text, wd.callback_url, wd.attempt_number,
		       wd.http_status_code, wd.delivery_status, wd.attempted_at,
		       wd.completed_at, wd.duration_ms, wd.error_message
		FROM webhook_deliveries wd
		JOIN webhook_events we ON we.id = wd.event_id
		WHERE we.payment_id = $1 AND we.client_id = $2
		ORDER BY wd.attempted_at ASC, wd.attempt_number ASC
	`
	delRows, err := tx.Query(qCtx, deliveriesSQL, paymentID, clientID)
	if err != nil {
		return DeliveryHistoryResponse{}, fmt.Errorf("query webhook deliveries: %w", err)
	}

	deliveries := make([]payment.WebhookDeliveryView, 0)
	for delRows.Next() {
		var dv payment.WebhookDeliveryView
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
			return DeliveryHistoryResponse{}, fmt.Errorf("scan webhook delivery: %w", err)
		}
		deliveries = append(deliveries, dv)
	}
	if err := delRows.Err(); err != nil {
		delRows.Close()
		return DeliveryHistoryResponse{}, fmt.Errorf("iterate webhook deliveries: %w", err)
	}
	delRows.Close()

	if err := tx.Commit(qCtx); err != nil {
		return DeliveryHistoryResponse{}, fmt.Errorf("commit delivery history read tx: %w", err)
	}

	return DeliveryHistoryResponse{
		PaymentID:  paymentID,
		Events:     events,
		Deliveries: deliveries,
	}, nil
}

func (r *PostgresRepository) ListFailedEvents(ctx context.Context, limit int) ([]FailedEventSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	rows, err := r.pool.Query(qCtx, `
		SELECT id::text, payment_id::text, client_id::text, event_type,
		       attempt_count, max_attempts, last_error, updated_at
		FROM webhook_events
		WHERE status = 'failed'
		ORDER BY updated_at ASC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list failed webhook events: %w", err)
	}
	defer rows.Close()

	out := make([]FailedEventSummary, 0)
	for rows.Next() {
		var item FailedEventSummary
		if err := rows.Scan(
			&item.EventID,
			&item.PaymentID,
			&item.ClientID,
			&item.EventType,
			&item.AttemptCount,
			&item.MaxAttempts,
			&item.LastError,
			&item.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan failed webhook event: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (r *PostgresRepository) RetryFailedEventAudited(ctx context.Context, eventID string, extraAttempts int, operatorID, reason string) error {
	if extraAttempts <= 0 {
		extraAttempts = 3
	}
	if operatorID == "" {
		return errors.New("operatorID is required for audited manual webhook retry")
	}
	if reason == "" {
		reason = "operator triggered manual webhook retry"
	}

	qCtx, cancel := r.withTimeout(ctx)
	defer cancel()

	tx, err := r.pool.BeginTx(qCtx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin retry webhook event tx: %w", err)
	}
	defer func() { _ = tx.Rollback(qCtx) }()

	var currentStatus string
	var attemptCount int
	err = tx.QueryRow(qCtx, `
		SELECT status, attempt_count
		FROM webhook_events
		WHERE id = $1
		FOR UPDATE
	`, eventID).Scan(&currentStatus, &attemptCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrEventNotFound
	}
	if err != nil {
		return fmt.Errorf("lock webhook event for retry: %w", err)
	}
	if DeliveryStatus(currentStatus) != StatusFailed {
		return fmt.Errorf("%w: status is %s", ErrEventNotRetryable, currentStatus)
	}

	newMaxAttempts := attemptCount + extraAttempts
	if _, err := tx.Exec(qCtx, `
		UPDATE webhook_events
		SET status = 'retrying',
		    max_attempts = $2,
		    next_attempt_at = NOW(),
		    locked_until = NULL,
		    worker_id = NULL,
		    lease_token = NULL
		WHERE id = $1
	`, eventID, newMaxAttempts); err != nil {
		return fmt.Errorf("requeue failed webhook event: %w", err)
	}

	meta, _ := json.Marshal(map[string]any{
		"previous_status":  currentStatus,
		"attempt_count":    attemptCount,
		"new_max_attempts": newMaxAttempts,
	})
	if _, err := tx.Exec(qCtx, `
		INSERT INTO operator_audit_logs (operator_id, action, target_type, target_id, reason, metadata)
		VALUES ($1, 'retry_webhook_event', 'webhook_event', $2, $3, $4::jsonb)
	`, operatorID, eventID, reason, string(meta)); err != nil {
		return fmt.Errorf("insert webhook retry audit log: %w", err)
	}

	return tx.Commit(qCtx)
}
