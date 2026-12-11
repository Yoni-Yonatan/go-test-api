# Production Deployment Guide

This guide covers deploying the Asynchronous Payment Processing & Webhook Delivery Service in production. **Do not treat `docker-compose.yml` alone as a production deployment topology**—Docker Compose is intended for local development and single-host validation.

---

## 1. Production Topology

```text
Internet / Client Apps
        │
        │ HTTPS (TLS 1.2+ / 1.3)
        ▼
┌────────────────────────────────────────┐
│ Edge Load Balancer / Reverse Proxy     │  • Terminates TLS
│ (Nginx / Envoy / Cloud ALB)            │  • Appends X-Forwarded-For
│                                        │  • Enforces HSTS & edge limits
└───────────────────┬────────────────────┘
                    │ Private VPC / Internal Network
                    ▼
┌────────────────────────────────────────┐
│ payment-service Replicas (Non-Root)    │  • APP_ENV=production
│  • /app/api (:8080)                    │  • PAYMENT_PROCESSOR_MODE=real (+ adapter)
│  • /metrics (bearer-protected / VPC)   │  • Egress firewall restricted for webhooks
└───────────────────┬────────────────────┘
                    │ TLS (sslmode=verify-full) over Private Subnet
                    ▼
┌────────────────────────────────────────┐
│ Managed PostgreSQL 18 (Primary+Replica)│  • Not publicly routable
│  • Encrypted volumes & backups         │  • PITR / WAL archiving enabled
└────────────────────────────────────────┘
```

---

## 2. TLS Termination & Reverse Proxy Configuration

The Go HTTP server listens on plain HTTP (`HTTP_ADDR=:8080`) behind a TLS-terminating reverse proxy or cloud load balancer:

1. **TLS Termination**: Enforce TLS 1.2+ (prefer TLS 1.3) on the proxy. Redirect HTTP (`80`) to HTTPS (`443`) or reject HTTP.
2. **Trusted Proxy Handling**: Set `TRUSTED_PROXIES` to the CIDR(s) of your reverse proxy / load balancer (e.g., `10.0.0.0/8`). The Go rate limiter only parses `X-Forwarded-For` / `X-Real-IP` when `RemoteAddr` belongs to `TRUSTED_PROXIES` (walking right-to-left to resist header spoofing).
3. **Proxy Timeouts**: Configure proxy upstream read/write timeouts (`>= 20s`) above `HTTP` handler deadlines (`WriteTimeout=15s`).
4. **Metrics Access**: Either keep `GET /metrics` unreachable from the public internet at the proxy/ingress layer or require `METRICS_BEARER_TOKEN`.

---

## 3. Production Startup Guardrails (Fail-Closed)

When `APP_ENV=production`, `config.LoadFromEnv()` refuses to start if:
- `DATABASE_URL` is missing or uses `sslmode=disable`/`allow` (unless `DB_ALLOW_INSECURE_SSL=true` is explicitly set for a local socket/VPN).
- `WEBHOOK_ENCRYPTION_KEY` / `WEBHOOK_ENCRYPTION_KEYS` is missing, malformed, uses the known example/dev key, or uses a degenerate repeated-byte key.
- `PAYMENT_PROCESSOR_MODE=mock` (note: `PAYMENT_PROCESSOR_MODE=real` currently wires `UnconfiguredRealProcessor`, which safely routes payments to `unknown` until a live provider adapter is plugged into `PaymentProcessor`).
- `WEBHOOK_ALLOW_INSECURE_HTTP=true` or `WEBHOOK_ALLOW_PRIVATE_IPS=true`.
- `DB_MAX_CONNS < PAYMENT_WORKER_COUNT + WEBHOOK_WORKER_COUNT + 4`.
- `PAYMENT_PROCESSOR_TIMEOUT <= 5s` or `PAYMENT_JOB_LEASE <= PAYMENT_PROCESSOR_TIMEOUT`.

---

## 4. Database Connection Budget & Sizing

Every worker holds a DB connection **only** during short claim and finalization transactions (never during external provider calls or outbound webhook POSTs):

- Payment workers: `PAYMENT_WORKER_COUNT` (default `4`)
- Webhook dispatchers: `WEBHOOK_WORKER_COUNT` (default `4`)
- Lease recovery sweepers: `2`
- HTTP intake & queries + `/ready` + `/metrics`: remainder of pool

Default baseline: `DB_MAX_CONNS=25`, `DB_MIN_CONNS=4`, `DB_ACQUIRE_TIMEOUT=3s`, `DB_QUERY_TIMEOUT=5s`, `DB_STATEMENT_TIMEOUT=10s`, `DB_LOCK_TIMEOUT=3s`.
If deploying `N` service replicas against one PostgreSQL primary, verify `N * DB_MAX_CONNS + admin_reserve < PostgreSQL max_connections`.

---

## 5. Container & Secret Injection Practices

- **Image**: Multi-stage [Dockerfile](file:///c:/Users/yoniy/Desktop/go%20simple%20webhook/Dockerfile) runs as non-root `appuser` (`uid 10001`), sets `STOPSIGNAL SIGTERM`, includes `HEALTHCHECK`, and contains `/app/api`, `/app/seed`, and `/app/ops`. For strict supply-chain pinning in CI/CD, pin base image digests (`@sha256:...`).
- **Graceful Shutdown**: Set container `stop_grace_period` (`>= 25s`) strictly greater than `SHUTDOWN_TIMEOUT` (`15s`) so active 4–5s payments finish draining cleanly before `SIGKILL`.
- **Secrets**: Inject `DATABASE_URL`, `WEBHOOK_ENCRYPTION_KEYS`, and `METRICS_BEARER_TOKEN` from a secret manager (AWS Secrets Manager, GCP Secret Manager, HashiCorp Vault, or KMS-encrypted Kubernetes Secrets). Never bake `.env` files into images.
- **Networking**: PostgreSQL must only bind inside a private subnet/VPC; never expose port `5432` publicly.
