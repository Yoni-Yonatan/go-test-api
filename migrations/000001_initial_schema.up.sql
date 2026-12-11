-- Phase 1: Initial PostgreSQL schema for Asynchronous Payment Processing & Webhook Delivery Service
-- All timestamps use TIMESTAMPTZ (stored in UTC).

CREATE OR REPLACE FUNCTION set_updated_at()
RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- 1. Registered API clients and security configuration
CREATE TABLE IF NOT EXISTS clients (
    id                       UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    name                     VARCHAR(120) NOT NULL CHECK (length(trim(name)) > 0),
    api_key_prefix           VARCHAR(16)  NOT NULL UNIQUE CHECK (length(trim(api_key_prefix)) > 0),
    api_key_hash             BYTEA        NOT NULL CHECK (octet_length(api_key_hash) = 32),
    webhook_secret_encrypted BYTEA        NOT NULL CHECK (octet_length(webhook_secret_encrypted) > 0),
    webhook_secret_version   SMALLINT     NOT NULL DEFAULT 1 CHECK (webhook_secret_version > 0),
    allowed_callback_hosts   TEXT[]       NOT NULL DEFAULT '{}',
    is_active                BOOLEAN      NOT NULL DEFAULT TRUE,
    created_at               TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at               TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

CREATE OR REPLACE TRIGGER trg_clients_updated_at
    BEFORE UPDATE ON clients
    FOR EACH ROW
    EXECUTE FUNCTION set_updated_at();

-- 2. Authoritative payment records
CREATE TABLE IF NOT EXISTS payments (
    id                      UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    request_id              UUID         NOT NULL,
    client_id               UUID         NOT NULL REFERENCES clients(id) ON DELETE RESTRICT,
    client_reference        VARCHAR(128) NOT NULL CHECK (length(trim(client_reference)) > 0),
    idempotency_key         VARCHAR(128) CHECK (idempotency_key IS NULL OR length(trim(idempotency_key)) > 0),
    request_hash            BYTEA        NOT NULL CHECK (octet_length(request_hash) = 32),
    amount                  BIGINT       NOT NULL CHECK (amount > 0),
    currency                CHAR(3)      NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    callback_url            TEXT         NOT NULL CHECK (length(trim(callback_url)) > 0),
    status                  VARCHAR(16)  NOT NULL CHECK (status IN ('pending', 'processing', 'succeeded', 'failed', 'unknown')),
    provider_reference      VARCHAR(128),
    failure_code            VARCHAR(64),
    failure_reason          TEXT,
    request_received_at     TIMESTAMPTZ  NOT NULL,
    accepted_at             TIMESTAMPTZ  NOT NULL,
    processing_started_at   TIMESTAMPTZ,
    processing_completed_at TIMESTAMPTZ,
    processing_duration_ms  BIGINT       CHECK (processing_duration_ms IS NULL OR processing_duration_ms >= 0),
    created_at              TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at              TIMESTAMPTZ  NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_payments_request_id UNIQUE (request_id),
    CONSTRAINT uq_payments_client_idempotency UNIQUE (client_id, idempotency_key),
    CONSTRAINT chk_payments_accepted_after_received CHECK (accepted_at >= request_received_at),
    CONSTRAINT chk_payments_completed_after_started CHECK (
        processing_completed_at IS NULL
        OR (processing_started_at IS NOT NULL AND processing_completed_at >= processing_started_at)
    ),
    CONSTRAINT chk_payments_pending_has_no_start CHECK (
        status <> 'pending' OR processing_started_at IS NULL
    ),
    CONSTRAINT chk_payments_processing_has_start CHECK (
        status <> 'processing' OR (processing_started_at IS NOT NULL AND processing_completed_at IS NULL)
    ),
    CONSTRAINT chk_payments_post_processing_timestamps CHECK (
        status NOT IN ('succeeded', 'failed', 'unknown')
        OR (
            processing_started_at IS NOT NULL
            AND processing_completed_at IS NOT NULL
            AND processing_duration_ms IS NOT NULL
        )
    )
);

CREATE INDEX IF NOT EXISTS idx_payments_client_created
    ON payments (client_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_payments_status_updated
    ON payments (status, updated_at);

CREATE OR REPLACE TRIGGER trg_payments_updated_at
    BEFORE UPDATE ON payments
    FOR EACH ROW
    EXECUTE FUNCTION set_updated_at();

-- 3. Durable database-backed job queue for payment processing
CREATE TABLE IF NOT EXISTS payment_jobs (
    id            UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    payment_id    UUID         NOT NULL UNIQUE REFERENCES payments(id) ON DELETE CASCADE,
    status        VARCHAR(24)  NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'processing', 'completed', 'reconcile_required', 'failed')),
    attempt_count INT          NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts  INT          NOT NULL DEFAULT 3 CHECK (max_attempts > 0),
    available_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    locked_until  TIMESTAMPTZ,
    worker_id     VARCHAR(128),
    last_error    TEXT,
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),

    CONSTRAINT chk_payment_jobs_processing_lease CHECK (
        status <> 'processing' OR (locked_until IS NOT NULL AND worker_id IS NOT NULL)
    )
);

CREATE INDEX IF NOT EXISTS idx_payment_jobs_claimable
    ON payment_jobs (available_at, created_at)
    WHERE status = 'pending';

CREATE INDEX IF NOT EXISTS idx_payment_jobs_expired_leases
    ON payment_jobs (locked_until)
    WHERE status = 'processing';

CREATE OR REPLACE TRIGGER trg_payment_jobs_updated_at
    BEFORE UPDATE ON payment_jobs
    FOR EACH ROW
    EXECUTE FUNCTION set_updated_at();

-- 4. Transactional outbox for outbound webhook events
CREATE TABLE IF NOT EXISTS webhook_events (
    id              UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    payment_id      UUID         NOT NULL REFERENCES payments(id) ON DELETE RESTRICT,
    client_id       UUID         NOT NULL REFERENCES clients(id) ON DELETE RESTRICT,
    event_type      VARCHAR(64)  NOT NULL CHECK (event_type IN ('payment.succeeded', 'payment.failed')),
    payload         JSONB        NOT NULL,
    status          VARCHAR(20)  NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'retrying', 'delivered', 'failed')),
    attempt_count   INT          NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts    INT          NOT NULL DEFAULT 5 CHECK (max_attempts > 0),
    next_attempt_at TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    locked_until    TIMESTAMPTZ,
    worker_id       VARCHAR(128),
    last_error      TEXT,
    delivered_at    TIMESTAMPTZ,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_webhook_events_payment_event_type UNIQUE (payment_id, event_type),
    CONSTRAINT chk_webhook_events_delivered_at CHECK (
        (status <> 'delivered' AND delivered_at IS NULL)
        OR (status = 'delivered' AND delivered_at IS NOT NULL)
    )
);

CREATE INDEX IF NOT EXISTS idx_webhook_events_dispatchable
    ON webhook_events (next_attempt_at, created_at)
    WHERE status IN ('pending', 'retrying');

CREATE INDEX IF NOT EXISTS idx_webhook_events_payment_id
    ON webhook_events (payment_id, created_at);

CREATE INDEX IF NOT EXISTS idx_webhook_events_client_id
    ON webhook_events (client_id, created_at DESC);

CREATE OR REPLACE TRIGGER trg_webhook_events_updated_at
    BEFORE UPDATE ON webhook_events
    FOR EACH ROW
    EXECUTE FUNCTION set_updated_at();

-- 5. Append-only audit log of individual webhook delivery attempts
CREATE TABLE IF NOT EXISTS webhook_deliveries (
    id               UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id         UUID         NOT NULL REFERENCES webhook_events(id) ON DELETE CASCADE,
    callback_url     TEXT         NOT NULL CHECK (length(trim(callback_url)) > 0),
    attempt_number   INT          NOT NULL CHECK (attempt_number > 0),
    http_status_code SMALLINT     CHECK (http_status_code IS NULL OR (http_status_code >= 100 AND http_status_code <= 599)),
    delivery_status  VARCHAR(20)  NOT NULL CHECK (delivery_status IN ('pending', 'delivered', 'retrying', 'failed')),
    attempted_at     TIMESTAMPTZ  NOT NULL,
    completed_at     TIMESTAMPTZ,
    duration_ms      BIGINT       CHECK (duration_ms IS NULL OR duration_ms >= 0),
    response_body    TEXT,
    error_message    TEXT,
    created_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_webhook_deliveries_event_attempt UNIQUE (event_id, attempt_number),
    CONSTRAINT chk_webhook_deliveries_completed_after_attempted CHECK (
        completed_at IS NULL OR completed_at >= attempted_at
    )
);

CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_event_id
    ON webhook_deliveries (event_id, attempt_number ASC);
