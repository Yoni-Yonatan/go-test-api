-- Rollback Phase A production hardening additions

DROP TABLE IF EXISTS operator_audit_logs;
DROP TABLE IF EXISTS client_api_keys;

DROP INDEX IF EXISTS idx_webhook_events_expired_leases;
DROP INDEX IF EXISTS idx_webhook_events_status_updated;

ALTER TABLE payment_jobs
    DROP CONSTRAINT IF EXISTS chk_payment_jobs_processing_lease;

ALTER TABLE payment_jobs
    ADD CONSTRAINT chk_payment_jobs_processing_lease CHECK (
        status <> 'processing' OR (locked_until IS NOT NULL AND worker_id IS NOT NULL)
    );

ALTER TABLE webhook_events
    DROP COLUMN IF EXISTS lease_token;

ALTER TABLE payment_jobs
    DROP COLUMN IF EXISTS lease_token;
