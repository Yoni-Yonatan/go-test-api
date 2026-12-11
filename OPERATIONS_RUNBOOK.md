# Operations Runbook

## 1. Operational Principles

- **Never run ad-hoc `UPDATE`/`DELETE` SQL directly against production payment tables**—use the audited `cmd/ops` CLI (or `/app/ops` inside the container) which enforces state-machine constraints and records `operator_audit_logs`.
- **Never blindly re-charge an `unknown` payment**. Always verify the transaction state with the upstream payment provider first, then run `ops reconcile`.
- **Webhook failures never fail payments**. Investigate and retry failed webhooks independently.

---

## 2. Inspecting System Health

- **Liveness**: `GET /health` -> `200 {"status":"ok"}`
- **Readiness**: `GET /ready` -> `200 {"status":"ready","database":"ok"}` or `503` if PostgreSQL is unreachable
- **Metrics**: `GET /metrics` (pass `Authorization: Bearer $METRICS_BEARER_TOKEN` if configured)
- **Full Payment Timeline**:
  ```bash
  /app/ops inspect-payment --payment-id <PAYMENT_UUID>
  ```

---

## 3. Reconciling `unknown` Payments

Payments enter `unknown` when a processor times out, returns an ambiguous response, or a worker crashes mid-processing (`worker_lease_expired`).

1. List affected payments:
   ```bash
   /app/ops list-unknown --limit 50
   ```
2. Query the external payment provider's status API using `payment_id` / `provider_reference` to obtain authoritative confirmation.
3. Reconcile with an explicit operator ID and audit reason:
   ```bash
   # If provider confirmed charge succeeded:
   /app/ops reconcile \
     --payment-id <PAYMENT_UUID> \
     --outcome succeeded \
     --provider-ref <GATEWAY_TX_ID> \
     --operator alice@company \
     --reason "confirmed settled via gateway dashboard"

   # If provider confirmed charge never settled / declined:
   /app/ops reconcile \
     --payment-id <PAYMENT_UUID> \
     --outcome failed \
     --failure-code gateway_declined \
     --operator alice@company \
     --reason "confirmed not charged in gateway settlement report"
   ```
   Reconciliation atomically updates `payments`, completes `payment_jobs`, inserts the outbox `webhook_events` row, and logs to `operator_audit_logs`.

---

## 4. Handling Expired Jobs & Worker Crashes

1. Check stalled or reconcile-required jobs:
   ```bash
   /app/ops list-expired-jobs --limit 50
   ```
2. The worker recovery loop automatically runs every `5s` (and on startup) to recover jobs whose `locked_until < NOW()`. If `payments.status` was `processing`, recovery safely transitions the payment to `unknown` so no duplicate charge is attempted. Follow Section 3 above to reconcile.
3. If `payment_service_payment_expired_leases_total` spikes, inspect container memory/CPU limits, DB lock contention (`pg_stat_activity`), and upstream provider latency.

---

## 5. Inspecting & Retrying Failed Webhooks

1. List permanently failed webhook events:
   ```bash
   /app/ops list-failed-webhooks --limit 50
   ```
2. Inspect delivery attempts and HTTP errors via `inspect-payment --payment-id <UUID>`.
3. Confirm with the client that their callback server is healthy, then trigger an audited retry:
   ```bash
   /app/ops retry-webhook \
     --event-id <EVENT_UUID> \
     --extra-attempts 3 \
     --operator alice@company \
     --reason "client restored webhook endpoint after outage"
   ```
   The dispatcher pool picks up the event automatically on its next poll (`WEBHOOK_POLL_INTERVAL`).

---

## 6. Database Outage Recovery

1. During a PostgreSQL outage, `GET /ready` returns `503` (load balancer stops routing new traffic) and workers log connection errors without crashing (`exit` is avoided unless startup fails).
2. In-flight jobs whose DB finalization failed because DB was unreachable remain in `processing` until `locked_until` expires, after which startup/sweeper recovery marks them `unknown` (`reconcile_required`) safely.
3. Once PostgreSQL recovers, `/ready` returns `200`, `pending` jobs resume automatically, and `unknown` payments are reconciled per Section 3.
