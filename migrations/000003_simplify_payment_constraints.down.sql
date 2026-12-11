-- Restore composite constraint and FK if rolling back 000003

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'uq_payments_id_client'
    ) THEN
        ALTER TABLE payments
            ADD CONSTRAINT uq_payments_id_client UNIQUE (id, client_id);
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'fk_webhook_events_payment_client'
    ) THEN
        ALTER TABLE webhook_events
            ADD CONSTRAINT fk_webhook_events_payment_client
            FOREIGN KEY (payment_id, client_id) REFERENCES payments(id, client_id) ON DELETE RESTRICT;
    END IF;
END $$;
