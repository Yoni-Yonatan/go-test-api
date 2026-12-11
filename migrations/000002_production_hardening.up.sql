-- Phase A Production Hardening Migration (non-destructive; preserves all existing records)

-- 1. Add per-claim lease fencing tokens to payment_jobs and webhook_events
ALTER TABLE payment_jobs
    ADD COLUMN IF NOT EXISTS lease_token UUID;

ALTER TABLE webhook_events
    ADD COLUMN IF NOT EXISTS lease_token UUID;

-- Backfill any existing in-flight leases before tightening check constraint
UPDATE payment_jobs
SET lease_token = gen_random_uuid()
WHERE status = 'processing' AND lease_token IS NULL;

ALTER TABLE payment_jobs
    DROP CONSTRAINT IF EXISTS chk_payment_jobs_processing_lease;

ALTER TABLE payment_jobs
    ADD CONSTRAINT chk_payment_jobs_processing_lease CHECK (
        status <> 'processing' OR (locked_until IS NOT NULL AND worker_id IS NOT NULL AND lease_token IS NOT NULL)
    );

CREATE INDEX IF NOT EXISTS idx_webhook_events_status_updated
    ON webhook_events (status, updated_at);

CREATE INDEX IF NOT EXISTS idx_webhook_events_expired_leases
    ON webhook_events (locked_until)
    WHERE status IN ('pending', 'retrying') AND locked_until IS NOT NULL;

-- 2. Zero-downtime client API key rotation table (backfilled from existing clients)
CREATE TABLE IF NOT EXISTS client_api_keys (
    id             UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    client_id      UUID         NOT NULL REFERENCES clients(id) ON DELETE RESTRICT,
    api_key_prefix VARCHAR(16)  NOT NULL UNIQUE CHECK (length(trim(api_key_prefix)) > 0),
    api_key_hash   BYTEA        NOT NULL CHECK (octet_length(api_key_hash) = 32),
    label          VARCHAR(64)  NOT NULL DEFAULT 'primary' CHECK (length(trim(label)) > 0),
    expires_at     TIMESTAMPTZ,
    revoked_at     TIMESTAMPTZ,
    created_at     TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_client_api_keys_client_active
    ON client_api_keys (client_id, created_at DESC)
    WHERE revoked_at IS NULL;

INSERT INTO client_api_keys (client_id, api_key_prefix, api_key_hash, label, created_at)
SELECT id, api_key_prefix, api_key_hash, 'initial', created_at
FROM clients
ON CONFLICT (api_key_prefix) DO NOTHING;

-- 3. Immutable operator audit log for reconciliation, manual retries, and key rotations
CREATE TABLE IF NOT EXISTS operator_audit_logs (
    id          UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    operator_id VARCHAR(128) NOT NULL CHECK (length(trim(operator_id)) > 0),
    action      VARCHAR(64)  NOT NULL CHECK (length(trim(action)) > 0),
    target_type VARCHAR(64)  NOT NULL CHECK (length(trim(target_type)) > 0),
    target_id   UUID         NOT NULL,
    reason      TEXT         NOT NULL CHECK (length(trim(reason)) > 0),
    metadata    JSONB        NOT NULL DEFAULT '{}'::jsonb,
    created_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_operator_audit_logs_target
    ON operator_audit_logs (target_type, target_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_operator_audit_logs_created
    ON operator_audit_logs (created_at DESC);
