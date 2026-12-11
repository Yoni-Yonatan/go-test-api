-- Rollback Phase 1 initial schema in reverse dependency order

DROP TABLE IF EXISTS webhook_deliveries;
DROP TABLE IF EXISTS webhook_events;
DROP TABLE IF EXISTS payment_jobs;
DROP TABLE IF EXISTS payments;
DROP TABLE IF EXISTS clients;

DROP FUNCTION IF EXISTS set_updated_at();
