# Asynchronous Payment Processing & Webhook Delivery Service

A hardened asynchronous payment processing backend built with **Go** (`net/http`, `log/slog`, `crypto/hmac`, `crypto/aes`) and **PostgreSQL 18** (`pgx/v5`, `pgxpool`, SQL migrations, `FOR UPDATE SKIP LOCKED`, lease fencing tokens, and transactional outbox).

---

## Architecture Overview

```text
Client Application
   │
   │  POST /api/v1/payments  (Bearer API Key + Idempotency-Key)
   ▼
┌──────────────────────────────────────────────────────────────────────┐
│ HTTP API Layer (internal/http)                                       │
│  • Per-IP pre-auth & per-client token-bucket rate limiting (429)     │
│  • Constant-time API key auth against client_api_keys                │
│  • Strict JSON limit (64 KiB -> 413), SSRF check, immediate 202      │
└───────────────────────────────┬──────────────────────────────────────┘
                                │
                                ▼
┌──────────────────────────────────────────────────────────────────────┐
│ Payment Service & Repository (internal/payment)                      │
│  • Atomic TX: payments (pending) + payment_jobs (pending)            │
│  • Client-scoped idempotency + canonical request_hash (409 conflict) │
│  • Bounded query timeouts + serialization/deadlock TX retries        │
└───────────────────────────────┬──────────────────────────────────────┘
                                │
          ┌─────────────────────┴─────────────────────┐
          ▼                                           ▼
┌──────────────────────────────────┐       ┌──────────────────────────────────┐
│ Payment Worker Pool              │       │ Webhook Dispatcher Pool          │
│ (internal/worker)                │       │ (internal/webhook)               │
│  • Claims jobs w/ SKIP LOCKED    │       │  • Claims outbox events w/       │
│    + per-claim UUID lease_token  │       │    SKIP LOCKED + lease_token     │
│  • Calls PaymentProcessor outside│       │  • Decrypts secret via KeyRing   │
│    DB locks (4-5s SLA monitored) │       │  • Dial-time SSRF IP validation  │
│  • Fenced Finalize + Outbox TX   │──────►│  • Signs HMAC-SHA256 headers     │
│  • Two-phase graceful drain      │       │  • Backoff+jitter retries        │
└──────────────────────────────────┘       └──────────────────────────────────┘
```

### Project Structure

```text
├── cmd/
│   ├── api/main.go             # HTTP server, rate limiter, metrics, worker/dispatcher drain
│   ├── seed/main.go            # CLI to register a client (API key + encrypted secret)
│   └── ops/main.go             # Audited operator CLI (inspect, reconcile, retry, key rotation)
├── internal/
│   ├── config/                 # Env config + strict production guardrails & DB budget checks
│   ├── database/               # UTC/timeout-configured pgxpool, deadlock RetryTx, migration runner
│   ├── http/
│   │   ├── handlers/           # Payment, timeline, deliveries, health, readiness
│   │   ├── middleware/         # request_id, panic safety, rate limiting, auth, slog, metrics
│   │   └── routes.go           # Stdlib ServeMux wiring + /metrics
│   ├── id/                     # RFC 9562 UUIDv4 generation and canonical parsing
│   ├── metrics/                # Low-cardinality Prometheus text exposition (/metrics)
│   ├── payment/                # State machine, PaymentProcessor, pgx repository, service
│   ├── security/               # SHA-256 API keys + versioned AES-256-GCM KeyRing
│   ├── webhook/                # HMAC signer, dial-time SSRF validator, dispatcher, repository
│   └── worker/                 # Lease-fenced worker pool + expired-lease recovery + drain
├── migrations/
│   ├── 000001_initial_schema.up.sql / .down.sql
│   ├── 000002_production_hardening.up.sql / .down.sql
│   └── embed.go
├── scripts/                    # PostgreSQL custom backup & restore verification scripts
├── tests/                      # Integration, fencing, failure-injection, and load tests
├── PRODUCTION_READINESS_AUDIT.md
├── PRODUCTION_DEPLOYMENT.md
├── SECURITY.md
├── OPERATIONS_RUNBOOK.md
├── MONITORING.md
├── DISASTER_RECOVERY.md
├── Dockerfile
├── docker-compose.yml
└── .env.example
```

---

## Documentation Suite

- [PRODUCTION_READINESS_AUDIT.md](file:///c:/Users/yoniy/Desktop/go%20simple%20webhook/PRODUCTION_READINESS_AUDIT.md) — Audit findings, severity, DB connection budget, and verification status.
- [PRODUCTION_DEPLOYMENT.md](file:///c:/Users/yoniy/Desktop/go%20simple%20webhook/PRODUCTION_DEPLOYMENT.md) — Production topology, TLS reverse proxy setup, fail-closed config guardrails, and networking.
- [SECURITY.md](file:///c:/Users/yoniy/Desktop/go%20simple%20webhook/SECURITY.md) — API key rotation, rate limiting, SSRF defenses, HMAC signatures, and AES-256-GCM master key rotation.
- [OPERATIONS_RUNBOOK.md](file:///c:/Users/yoniy/Desktop/go%20simple%20webhook/OPERATIONS_RUNBOOK.md) — Using `cmd/ops` for payment reconciliation, manual audited webhook retries, and DB outage recovery.
- [MONITORING.md](file:///c:/Users/yoniy/Desktop/go%20simple%20webhook/MONITORING.md) — Prometheus `/metrics` reference, correlation logging (`slog`), and alert thresholds.
- [DISASTER_RECOVERY.md](file:///c:/Users/yoniy/Desktop/go%20simple%20webhook/DISASTER_RECOVERY.md) — Encrypted backup/restore procedures and failure recovery guarantees.

---

## Quick Start (Local Development)

### Docker Compose (PostgreSQL 18 + Go Service)

```bash
docker compose up -d --build
docker compose exec payment-service /app/seed -name "demo-client"
curl http://127.0.0.1:8080/health
curl http://127.0.0.1:8080/ready
```

### Local Go + PostgreSQL 18

```bash
go run ./cmd/seed -name "local-client"
go run ./cmd/api
```

### Operator CLI (`cmd/ops`)

```bash
go run ./cmd/ops list-unknown
go run ./cmd/ops list-failed-webhooks
go run ./cmd/ops reconcile --payment-id <UUID> --outcome succeeded --provider-ref <REF> --operator alice --reason "confirmed at gateway"
go run ./cmd/ops retry-webhook --event-id <UUID> --extra-attempts 3 --operator alice --reason "endpoint recovered"
```

### Running Checks & Tests

```bash
go vet ./...
go build ./...
go test -v ./internal/...
TEST_DATABASE_URL="postgres://postgres:postgres@127.0.0.1:5432/payment_test?sslmode=disable" go test -v -count=1 ./tests
```
