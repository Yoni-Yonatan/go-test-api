-- Remove redundant composite constraint on payments(id, client_id) and overlapping FK on webhook_events;
-- payment/client ownership consistency is enforced explicitly in SQL queries.

ALTER TABLE webhook_events
    DROP CONSTRAINT IF EXISTS fk_webhook_events_payment_client;

ALTER TABLE payments
    DROP CONSTRAINT IF EXISTS uq_payments_id_client;
