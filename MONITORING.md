# Monitoring & Alerting Guide

The service exposes Prometheus text metrics at `GET /metrics` (guarded optionally by `METRICS_BEARER_TOKEN`) and emits structured JSON logs via Go `log/slog`.

---

## 1. Exposed Metrics (`GET /metrics`)

All metrics strictly avoid high-cardinality labels (`payment_id`, `request_id`, `event_id`, `delivery_id` are never emitted as metric labels).

### HTTP Metrics
- `payment_service_http_requests_total{method,route,status_class}`
- `payment_service_http_request_duration_seconds{route}` (histogram)
- `payment_service_http_rate_limit_rejections_total{scope}` (`unauthenticated`, `client`)

### Payment Metrics
- `payment_service_payments_created_total{result}` (`created`, `replayed`, `conflict`, `validation_error`, `error`)
- `payment_service_payments_completed_total{outcome}` (`succeeded`, `failed`, `unknown`)
- `payment_service_payment_processing_duration_seconds` (histogram)
- `payment_service_payment_queue_wait_seconds` (histogram)
- `payment_service_payment_reconciliations_total{outcome}`

### Worker Metrics
- `payment_service_payment_workers_active` (gauge)
- `payment_service_payment_jobs_pending` (live DB gauge on scrape)
- `payment_service_payment_jobs_processing` (live DB gauge on scrape)
- `payment_service_payment_expired_leases_total` (counter)
- `payment_service_payment_worker_errors_total` (counter)

### Webhook Metrics
- `payment_service_webhook_events_created_total{event_type}`
- `payment_service_webhook_deliveries_attempted_total`
- `payment_service_webhook_deliveries_succeeded_total`
- `payment_service_webhook_deliveries_failed_total`
- `payment_service_webhook_retries_total`
- `payment_service_webhook_delivery_duration_seconds` (histogram)
- `payment_service_webhook_events_backlog` (live DB gauge on scrape)

---

## 2. Recommended Alert Thresholds & Operator Actions

| Alert | Suggested Condition | Severity | Operator Action |
|---|---|---|---|
| **High Payment Processing Latency** | `p95(payment_processing_duration_seconds) > 5.0` for 5m | Warning | Check upstream provider latency and `slog` warnings (`"payment processing duration outside required 4000-5000ms window"`). Verify `PAYMENT_PROCESSOR_TIMEOUT` headroom. |
| **Elevated `unknown` Payment Rate** | `rate(payments_completed_total{outcome="unknown"}[5m]) > 0.05` or `> 5` in 10m | Critical | Check provider outages/timeouts and run `ops list-unknown`. Verify no worker crashes or DB lock contention; reconcile once provider state is confirmed. |
| **Growing Payment Queue Backlog** | `payment_service_payment_jobs_pending > 50` for 5m or rising `p95(payment_queue_wait_seconds) > 5s` | Warning | Check `payment_workers_active`, DB health, and provider throughput; scale `PAYMENT_WORKER_COUNT` (keeping `DB_MAX_CONNS` sized appropriately). |
| **Expired Processing Leases** | `increase(payment_service_payment_expired_leases_total[10m]) > 0` | Critical | Indicates workers crashed or stalled longer than `PAYMENT_JOB_LEASE`. Inspect pod OOM/restart logs and reconcile affected `unknown` payments. |
| **High Webhook Failure Rate** | `rate(webhook_deliveries_failed_total[5m]) / rate(webhook_deliveries_attempted_total[5m]) > 0.1` | Warning | Inspect `ops list-failed-webhooks`; check if specific client callback endpoints are down or blocked by SSRF rules. |
| **Webhook Retry Backlog** | `payment_service_webhook_events_backlog > 100` for 10m | Warning | Check slow/timing-out callback endpoints (`webhook_delivery_duration_seconds`) and increase `WEBHOOK_WORKER_COUNT` if needed. |
| **Database Connection / Readiness Failure** | `GET /ready` returning `503` or `increase(payment_worker_errors_total[5m]) > 5` | Critical | Check PostgreSQL availability, `statement_timeout`/`lock_timeout` errors in logs, and `pg_stat_activity` connection saturation. |
| **Rate-Limit Spike** | `rate(http_rate_limit_rejections_total[5m]) > 5` | Warning | Verify whether traffic is legitimate burst (`RATE_LIMIT_*`) or abusive unauthenticated scraping; verify `TRUSTED_PROXIES` config. |

---

## 3. Structured Log Correlation (`slog`)

All logs are JSON-formatted with correlation IDs:
- `request_id` (HTTP entry through payment creation & worker completion)
- `client_id` (authenticated API requests, worker processing, webhook dispatch)
- `payment_id` (creation, processing start/end, reconciliation, webhook creation/delivery)
- `event_id` & `delivery_id` (webhook outbox creation and each outbound attempt)
