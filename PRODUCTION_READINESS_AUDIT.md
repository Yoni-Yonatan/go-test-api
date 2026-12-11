# Production Readiness Audit Report

**Service:** Asynchronous Payment Processing & Webhook Delivery Service (Go + PostgreSQL 18)  
**Audit Date:** 2026-12-07  
**Baseline Toolchain:** `go version go1.27.4 windows/amd64`, PostgreSQL 18.4 (local binary; `docker` CLI and `gcc`/CGO not installed on host)

---

## Executive Summary

The existing implementation provides a solid architectural foundation: layered `net/http` handlers, `pgxpool` persistence, `FOR UPDATE SKIP LOCKED` job claiming, a transactional outbox (`webhook_events`), HMAC-SHA256 webhook signing, AES-256-GCM secret encryption, dial-time SSRF validation, and 8 passing PostgreSQL integration test suites.

However, **the service is not yet production-ready**. Line-by-line inspection uncovered **14 verified production risks** and **3 environment-dependent/suspected operational gaps** across lease fencing, graceful shutdown, DB query timeouts, rate limiting, key rotation, observability, operator tooling, and deployment hardening.

### Severity Summary

| Severity | Count | Primary Areas |
|---|---|---|
| **Critical** | 2 | Non-unique worker lease fencing (`worker_id`), graceful shutdown aborting in-flight 4–5s payments |
| **High** | 6 | Production acceptance of example encryption key, missing DB `statement_timeout`/acquire bounds, `WEBHOOK_MAX_ATTEMPTS > 5` truncation, missing rate limiting, missing metrics & correlation logs, missing audited operator recovery tools |
| **Medium** | 6 | Single-key AES cipher (`webhook_secret_version` unused), API key rotation gap, SSRF `0.0.0.0/8` / IPv6 zone gaps, HTTP panic/body size edge cases, DB serialization/deadlock retry gap, container hardening (`docker-compose.yml`/`Dockerfile`) |
| **Low** | 3 | `Idempotency-Key` nil-pointer defense & production policy, `response_body` sanitization, `go test -race` / Docker runtime unverified on host |

---

## Baseline Verification Snapshot

| Check | Outcome | Notes |
|---|---|---|
| `go vet ./...` | Passed | Verified cleanly with exit code 0 |
| `go build ./...` | Passed | All packages and `cmd/api`, `cmd/seed` compile cleanly |
| `go test -v -count=1 ./tests` (PG 18.4) | Passed (`8/8`) | Verified prior to audit; no code changes made during Phase 1 |
| `go test -race ./...` | Blocked (`exit 2`) | `CGO_ENABLED` disabled / no `gcc` compiler installed on Windows host |
| `docker compose up --build` | Not Executed | `docker` CLI is not installed on this machine |

---

## Detailed Findings

### F-01: Missing Per-Lease Fencing Tokens & Unique Worker Instance IDs (Critical)
- **Component:** `internal/worker/payment_worker.go`, `internal/payment/repository.go`, `internal/webhook/dispatcher.go`, `internal/webhook/repository.go`, `migrations/`
- **Identified Risk:** A stalled worker (GC pause, network stall, or pod restart) whose lease expires can wake up and overwrite a newer worker's state or corrupt `attempt_number` if worker IDs collide across processes or replicas.
- **Severity:** **Critical**
- **Current Implementation:**
  - `internal/worker/payment_worker.go:101` assigns static strings `"payment-worker-1"`..`"payment-worker-N"` per process.
  - `internal/webhook/dispatcher.go:102` assigns static strings `"webhook-dispatcher-1"`..`"webhook-dispatcher-N"`.
  - `internal/webhook/repository.go:119` fences updates using only `WHERE id = $1 AND worker_id = $2`. If Pod A (`webhook-dispatcher-1`) stalls past `locked_until` and Pod B (`webhook-dispatcher-1`) claims the event, Pod A's late `UPDATE` matches `worker_id = 'webhook-dispatcher-1'`, overwrites Pod B's lease, and collides on `uq_webhook_deliveries_event_attempt` or regresses `delivered` status.
- **Recommended Solution:**
  1. Generate a globally unique process instance ID (`hostname` + UUID) for `worker_id` on startup.
  2. Add a non-destructive SQL migration (`000002_hardening_fencing_and_audit.up.sql`) adding `lease_token UUID` (or incrementing `lease_generation BIGINT`) to `payment_jobs` and `webhook_events`, generated fresh on every `ClaimNextJob` / `ClaimNextEvent` and cleared on release/recovery.
  3. Fence `FinalizePaymentWithOutbox` and `RecordAttemptAndUpdateEvent` on `(worker_id, lease_token)` (and `attempt_count` for webhooks).
- **Verification Status:** **Verified** by code inspection (`payment_worker.go:101`, `dispatcher.go:102`, `webhook/repository.go:119`).
- **How the Fix Will Be Tested:** Dedicated adversarial integration tests where Worker A claims a job/event, its lease expires and is claimed/resolved by recovery or Worker B, and Worker A returns late with an old result—asserting `ErrStaleWorkerLease` / `ErrStaleWebhookLease` and unchanged newer state.

---

### F-02: Graceful Shutdown Immediately Cancels In-Flight Payments & Webhooks (Critical)
- **Component:** `cmd/api/main.go`, `internal/worker/payment_worker.go`, `internal/webhook/dispatcher.go`
- **Identified Risk:** During rolling deploys or container stops (`SIGTERM`/`SIGINT`), currently executing 4–5s payment calls and outbound webhook deliveries are immediately killed via `context.Canceled` rather than draining cleanly within `SHUTDOWN_TIMEOUT`, turning healthy in-flight payments into `unknown`.
- **Severity:** **Critical**
- **Current Implementation:**
  - `cmd/api/main.go:42` creates `rootCtx` from `signal.NotifyContext`, then passes `rootCtx` to `paymentPool.Run(rootCtx)` (`:122`) and `dispatcher.Run(rootCtx)` (`:126`).
  - `internal/worker/payment_worker.go:183` derives `procCtx` from `ctx` (`rootCtx`), and `internal/webhook/dispatcher.go:285` derives `reqCtx` from `ctx` (`rootCtx`).
  - On `SIGTERM`, `rootCtx` cancels immediately, aborting in-flight `PaymentProcessor.Process` and `httpClient.Do` instead of stopping new claims and letting active work drain. Furthermore, `cmd/api/main.go:158` calls `bgWG.Wait()` without bounding wait time to `cfg.ShutdownTimeout`.
- **Recommended Solution:**
  - Split contexts into `intakeCtx` (cancelled on signal to stop HTTP intake, stop claiming new jobs/events, and wake idle loops to exit) and `drainCtx` (bounded by `cfg.ShutdownTimeout`, passed to already-claimed `Process` and `sendSignedPOST` operations).
  - Bound `bgWG.Wait()` with a timer up to `cfg.ShutdownTimeout` before closing the DB pool cleanly.
- **Verification Status:** **Verified** by code inspection (`cmd/api/main.go:42-159`, `payment_worker.go:183`, `dispatcher.go:285`).
- **How the Fix Will Be Tested:** Integration test that starts a 4–5s or scripted in-flight payment/webhook, sends shutdown cancellation (`intakeCancel`), verifies new jobs are NOT claimed, and asserts the in-flight payment finishes as `succeeded` within `ShutdownTimeout`.

---

### F-03: Production Validation Accepts Known Example Encryption Key & `sslmode=disable` (High)
- **Component:** `internal/config/config.go`, `.env.example`, `docker-compose.yml`
- **Identified Risk:** If an operator deploys `.env.example` or `docker-compose.yml` defaults into `APP_ENV=production`, `config.Validate()` accepts the publicly committed `DefaultDevelopmentEncryptionKey` (`0123456789abcdef...`) and unencrypted PostgreSQL `sslmode=disable`.
- **Severity:** **High**
- **Current Implementation:**
  - `internal/config/config.go:52,140-147,189-199` falls back to `DefaultDevelopmentEncryptionKey` only outside `production`, **but** if `WEBHOOK_ENCRYPTION_KEY` is explicitly set to `0123456789abcdef...` (copied from `.env.example`) in `APP_ENV=production`, `Validate()` allows startup.
  - `DATABASE_URL` in `production` does not check `sslmode=disable` (unless explicitly permitted for local VPC/Unix socket via an opt-in flag).
- **Recommended Solution:**
  - Reject `DefaultDevelopmentEncryptionKey`, all-identical-byte keys, and trivial repeated patterns in `APP_ENV=production`.
  - In `APP_ENV=production`, reject `sslmode=disable` unless `DB_ALLOW_INSECURE_SSL=true` is explicitly set with a documented justification.
- **Verification Status:** **Verified** by code inspection (`internal/config/config.go:139-200`).
- **How the Fix Will Be Tested:** Unit tests in `internal/config/config_test.go` verifying `APP_ENV=production` rejects `DefaultDevelopmentEncryptionKey`, zero keys, and `sslmode=disable`.

---

### F-04: Missing DB Query/Statement Timeouts, Pool Acquisition Bounds & Connection Budget (High)
- **Component:** `internal/database/postgres.go`, `internal/config/config.go`, `internal/payment/repository.go`, `internal/webhook/repository.go`
- **Identified Risk:** Hardcoded `MaxConns = 20`, no PostgreSQL `statement_timeout`/`lock_timeout`, and no per-query timeout in worker/HTTP DB calls allow slow queries or lock waits to exhaust the connection pool indefinitely (`net/http.Server.WriteTimeout` does not cancel `r.Context()`).
- **Severity:** **High**
- **Current Implementation:**
  - `internal/database/postgres.go:27-35` hardcodes `MaxConns = 20`, `MinConns = 2` and sets only `SET TIME ZONE 'UTC'` on connect.
  - `payment/repository.go` and `webhook/repository.go` execute queries without wrapping `ctx` in bounded acquire/query timeouts.
- **Recommended Solution:**
  - Make `DB_MAX_CONNS`, `DB_MIN_CONNS`, `DB_ACQUIRE_TIMEOUT`, `DB_QUERY_TIMEOUT`, and `DB_STATEMENT_TIMEOUT` configurable in `config.Config`.
  - Configure `statement_timeout` and `lock_timeout` in `pgxpool.Config.ConnConfig.RuntimeParams` and enforce `DB_MAX_CONNS >= PaymentWorkerCount + WebhookWorkerCount + 4` in `Config.Validate()`.
  - Wrap repository DB calls with bounded `DB_QUERY_TIMEOUT` (`5s` default) derived from parent `ctx`.
  - Handle transient PostgreSQL serialization (`40001`) and deadlock (`40P01`) errors with bounded jittered retries on idempotent/transactional methods.
- **Database Connection Budget (Default Production Baseline):**
  - `PaymentWorkerCount = 4` (max 4 concurrent short TXs) + `WebhookWorkerCount = 4` (max 4 concurrent short TXs) + `2` recovery sweepers + up to `10` concurrent HTTP API handlers/probes = **20 connections** (`DB_MAX_CONNS=25`, `DB_MIN_CONNS=4`). Because all DB transactions are short (zero DB TXs held across external HTTP/provider I/O), pool utilization remains low.
- **Verification Status:** **Verified** by code inspection (`internal/database/postgres.go:27-35`).
- **How the Fix Will Be Tested:** Integration test forcing a tiny `DB_MAX_CONNS` / short query timeout and simulated pool saturation / transient error retry behavior.

---

### F-05: `WEBHOOK_MAX_ATTEMPTS > 5` Silently Truncated by Database Column Default (High)
- **Component:** `cmd/api/main.go`, `internal/payment/service.go`, `internal/worker/payment_worker.go`, `internal/webhook/repository.go`
- **Identified Risk:** Configuring `WEBHOOK_MAX_ATTEMPTS` higher than `5` (e.g., `8`) silently caps retries at `5` because `webhook_events.max_attempts` defaults to `5` and workers do not pass `cfg.WebhookMaxAttempts` when inserting outbox rows.
- **Severity:** **High**
- **Current Implementation:**
  - `migrations/000001_initial_schema.up.sql:130` sets `max_attempts INT NOT NULL DEFAULT 5`.
  - `internal/worker/payment_worker.go:229` and `internal/payment/service.go:169` omit `WebhookMaxAttempts` (leaving `0` -> `5` in `insertOutboxEventTx`), and `webhook/repository.go:51` uses `LEAST(we.max_attempts, $3)`.
- **Recommended Solution:** Pass `cfg.WebhookMaxAttempts` from `config` into `worker.Config` and `payment.Service` so newly created `webhook_events` store the configured `max_attempts`, and align `ClaimNextEvent` / `RecoverExpiredEvents` with `we.max_attempts`.
- **Verification Status:** **Verified** by code inspection (`payment_worker.go:229`, `payment/service.go:169`, `webhook/repository.go:51`).
- **How the Fix Will Be Tested:** Integration test setting `MaxAttempts: 6` (exceeding DB default 5) and confirming 6 delivery attempts occur before terminal `failed`.

---

### F-06: Missing Per-Client and Unauthenticated Rate Limiting (High)
- **Component:** `internal/http/middleware/`, `internal/http/routes.go`, `internal/config/config.go`
- **Identified Risk:** Unauthenticated floods or a runaway authenticated client can saturate HTTP handlers, PostgreSQL authentication lookups, and DNS validation calls without throttling.
- **Severity:** **High**
- **Current Implementation:** No rate-limiting middleware exists in `internal/http/middleware/middleware.go` or `internal/http/routes.go`.
- **Recommended Solution:**
  - Add a lightweight, thread-safe token-bucket rate limiter middleware with automatic stale-bucket eviction (no external dependencies):
    - **Unauthenticated / pre-auth limit** (keyed by client IP, respecting configurable trusted proxy `X-Forwarded-For` / `X-Real-IP` rules only when `TRUSTED_PROXIES` is configured).
    - **Authenticated per-client limit** (keyed by `client.ID`).
  - Return `429 Too Many Requests` with `Retry-After` header and increment rate-limit rejection metrics.
- **Verification Status:** **Verified** by code inspection (`internal/http/routes.go`).
- **How the Fix Will Be Tested:** HTTP integration/unit test firing burst requests from an unauthenticated IP and two distinct authenticated clients, asserting independent `429` enforcement and `Retry-After` headers.

---

### F-07: Missing Application Metrics & Incomplete Structured Log Correlation (High)
- **Component:** `internal/metrics/` (missing), `internal/http/`, `internal/payment/`, `internal/worker/`, `internal/webhook/`
- **Identified Risk:** Operators lack visibility into HTTP latency/status/rate-limit spikes, payment outcomes, queue backlog depth, expired leases, and webhook failure/retry rates. Several lifecycle transitions also lack structured `slog` logs or `client_id`.
- **Severity:** **High**
- **Current Implementation:**
  - Only HTTP access completion, worker payment completion, and webhook delivery attempt logs exist; `dispatcher.go:273` omits `client_id`, and `payment request received`, `payment accepted`, `payment processing started`, `payment state transitions`, `payment reconciliation`, and `webhook event created` logs are missing.
  - No `/metrics` Prometheus exposition endpoint or in-process metrics collector exists.
- **Recommended Solution:**
  - Add an `internal/metrics` package (zero external dependencies, atomic counters + latency histogram buckets + on-scrape DB queue depth/backlog queries) exposing Prometheus text format at `GET /metrics` (guarded or separate internal/ops listener option + configurable toggle).
  - Never include high-cardinality labels (`payment_id`, `request_id`, `event_id`, `delivery_id`) in Prometheus labels—only low-cardinality labels (`endpoint`, `method`, `status_class`, `outcome`, `event_type`).
  - Add all required correlation-tagged `slog` events (`request_id`, `payment_id`, `event_id`, `delivery_id`, `client_id`) without ever logging secrets or full bodies.
- **Verification Status:** **Verified** by code inspection.
- **How the Fix Will Be Tested:** Integration tests scraping `/metrics` after payment + webhook flows and asserting metric counters/histograms and structured `slog` fields (plus verifying no secrets appear in captured log output).

---

### F-08: Missing Audited Operator Tooling for Unknown Payments & Failed Webhooks (High)
- **Component:** `cmd/ops/` (missing), `migrations/`, `internal/payment/`, `internal/webhook/`
- **Identified Risk:** When payments enter `unknown` (after timeouts or worker crashes) or webhooks exhaust retries (`failed`), operators have no safe, audited tool to inspect backlog, manually trigger an audited webhook retry, or reconcile an `unknown` payment without direct raw SQL edits.
- **Severity:** **High**
- **Current Implementation:** Only `cmd/api` and `cmd/seed` exist; `Service.ReconcileUnknown` has no CLI or audited operator wrapper, and there is no safe audited retry method for `failed` webhook events.
- **Recommended Solution:**
  - Add `operator_audit_logs` table via non-destructive migration (`000002_...`).
  - Add `cmd/ops` CLI (separate from the public HTTP API) supporting authenticated operator actions (`OPERATOR_ID` required), each recording an immutable audit row:
    - `list-unknown-payments`, `list-expired-jobs`, `list-failed-webhooks`, `inspect-payment`, `deliveries`
    - `reconcile-payment` (`unknown -> succeeded | failed` with required `--provider-ref` / `--reason`, never blindly re-charging!)
    - `retry-webhook` (`failed -> retrying`, resetting `next_attempt_at = NOW()` and extending `max_attempts = attempt_count + extra`)
- **Verification Status:** **Verified** by code inspection (`cmd/`).
- **How the Fix Will Be Tested:** Integration test running operator commands/functions against `unknown` payments and `failed` webhooks, verifying state recovery and `operator_audit_logs` persistence.

---

### F-09: Multi-Version Encryption Key Rotation Not Implemented in `SecretCipher` (Medium)
- **Component:** `internal/security/keys.go`, `internal/config/config.go`, `internal/webhook/dispatcher.go`, `cmd/seed/main.go`
- **Identified Risk:** Although `clients.webhook_secret_version` exists in PostgreSQL, `SecretCipher` only holds one key, so rotating `WEBHOOK_ENCRYPTION_KEY` immediately breaks decryption of all existing clients' webhook secrets.
- **Severity:** **Medium**
- **Current Implementation:** `SecretCipher` (`internal/security/keys.go:108`) holds a single `cipher.AEAD`; `ClaimNextEvent` (`webhook/repository.go:66`) does not even select `c.webhook_secret_version`.
- **Recommended Solution:**
  - Upgrade `SecretCipher` / add `KeyRing` supporting versioned keys (`map[int16]cipher.AEAD` + active `CurrentVersion`), parsed from `WEBHOOK_ENCRYPTION_KEYS` (`"1:<key1>,2:<key2>"`) while remaining backwards-compatible with single `WEBHOOK_ENCRYPTION_KEY`.
  - Select `c.webhook_secret_version` in `ClaimNextEvent` and decrypt with that version; add `rotate-encryption-key` helper in `cmd/ops` to re-encrypt client secrets from old version to active version safely.
- **Verification Status:** **Verified** by code inspection (`keys.go:108`, `webhook/repository.go:66`).
- **How the Fix Will Be Tested:** Unit test encrypting under version 1, loading keyring `{1: key1, 2: key2}` with active=2, verifying decryption of v1 blobs and re-encryption to v2, plus integration test dispatching a webhook for a v1 client after rotation.

---

### F-10: No Zero-Downtime Client API Key Rotation Support (Medium)
- **Component:** `migrations/`, `internal/payment/repository.go`, `internal/http/middleware/middleware.go`, `cmd/ops`
- **Identified Risk:** `clients` stores a single `(api_key_prefix, api_key_hash)` column pair, so rotating a client's API key causes immediate outage for live integrations until they deploy the new key.
- **Severity:** **Medium**
- **Current Implementation:** `clients` (`000001_initial_schema.up.sql:16-17`) allows one active API key per client row.
- **Recommended Solution:**
  - Add non-destructive `client_api_keys` table (migration `000002`, backfilling existing client keys automatically without breaking existing rows!) supporting multiple active keys per client (`expires_at`, `revoked_at`), so clients can overlap old + new keys during rotation, and revoke the old key afterward.
- **Verification Status:** **Verified** by code inspection (`000001_initial_schema.up.sql:16-17`).
- **How the Fix Will Be Tested:** Migration + integration test authenticating with both old and new keys during overlap, then revoking the old key and confirming immediate `401`.

---

### F-11: SSRF Reserved CIDR & IPv6 Zone Gaps (Medium)
- **Component:** `internal/webhook/ssrf.go`
- **Identified Risk:** IPv4 "this network" addresses (`0.0.0.0/8` such as `0.1.2.3`), 6to4 relay (`192.88.99.0/24`), and IPv6 addresses carrying interface zone identifiers (`fe80::1%eth0` / `::1%lo0`) are not explicitly blocked in `IsPublicRoutableAddr`.
- **Severity:** **Medium**
- **Current Implementation:** `ssrf.go:17-30,214-234` checks `IsUnspecified()` (only exact `0.0.0.0`/`::`) and does not reject `addr.Zone() != ""` or `0.0.0.0/8` / `192.88.99.0/24`.
- **Recommended Solution:** Reject `addr.Zone() != ""` and add `0.0.0.0/8` and `192.88.99.0/24` to `reservedPrefixes`. Also verify `ServerName` preservation on dial-time IP connection via unit/TLS test.
- **Verification Status:** **Verified** by code inspection (`ssrf.go:17-30,214-234`).
- **How the Fix Will Be Tested:** Adversarial SSRF tests in `internal/webhook/ssrf_test.go` covering `0.1.2.3`, `192.88.99.1`, IPv6 zones, and DNS-rebinding `LookupIP` switch between `ValidateCallbackURL` and `DialContext`.

---

### F-12: HTTP Panic Recovery After Partial Write, `413` Mapping & JSON Error Formatting (Medium)
- **Component:** `internal/http/middleware/middleware.go`, `internal/http/handlers/payment_handler.go`
- **Identified Risk:**
  1. If a panic occurs after headers are already written, `RequestContext` calls `WriteHeader(500)` again, logging superfluous header warnings and writing malformed output.
  2. `maxPaymentBodyBytes` is `1 MiB` (unnecessarily large for a 4-field JSON request) and `http.MaxBytesError` is mapped to `400 invalid_json` instead of `413 Request Entity Too Large`.
  3. `writeUnauthorized` uses string concatenation instead of JSON encoding.
- **Severity:** **Medium**
- **Current Implementation:** `middleware.go:52-101,155-159`, `payment_handler.go:17,68-76`.
- **Recommended Solution:** Track `wroteHeader` on `statusRecorder`, reduce `maxPaymentBodyBytes` to `64 KiB` (configurable), return `413 payload_too_large` on `*http.MaxBytesError`, use `json.Marshal` in `writeUnauthorized`, and add security response headers (`X-Content-Type-Options: nosniff`, `Cache-Control: no-store`).
- **Verification Status:** **Verified** by code inspection.
- **How the Fix Will Be Tested:** `httptest` tests verifying oversized body returns `413`, panic before write returns clean `500` JSON, and panic after write logs without double-header corruption.

---

### F-13: Container & Deployment Security Hardening (`Dockerfile`, `docker-compose.yml`) (Medium)
- **Component:** `Dockerfile`, `docker-compose.yml`
- **Identified Risk:**
  1. `docker-compose.yml` binds `payment-db` port `5432` on all network interfaces (`5432:5432`) instead of `127.0.0.1:5432:5432`.
  2. `payment-service` lacks `stop_grace_period` (Docker defaults to 10s, which is shorter than `SHUTDOWN_TIMEOUT=15s` and would `SIGKILL` workers mid-payment!), `cap_drop: [ALL]`, `no-new-privileges`, `read_only`, and memory/CPU resource limits.
  3. `Dockerfile` lacks `STOPSIGNAL SIGTERM` and `HEALTHCHECK`.
- **Severity:** **Medium**
- **Current Implementation:** `docker-compose.yml:11-56`, `Dockerfile:1-24`.
- **Recommended Solution:** Bind DB port to `127.0.0.1`, add `stop_grace_period: 25s`, security options (`cap_drop: [ALL]`, `security_opt: [no-new-privileges:true]`, `read_only: true`), resource limits, log rotation options, and explicit `STOPSIGNAL SIGTERM` + `HEALTHCHECK` in `Dockerfile`. Keep production TLS proxy / network isolation documented separately in `PRODUCTION_DEPLOYMENT.md`.
- **Verification Status:** **Verified** by code inspection (`docker-compose.yml`, `Dockerfile`). Runtime container execution remains **Suspected / Unverified locally** because `docker` is not installed on this machine.
- **How the Fix Will Be Tested:** Validate YAML/Dockerfile syntax and configuration consistency; document exact `docker compose` / production validation steps and explicitly report Docker build as unexecuted if Docker remains absent.

---

### F-14: `CreatePaymentAndJob` Nil-Key Defense & Production `Idempotency-Key` Policy (Low)
- **Component:** `internal/payment/repository.go`, `internal/payment/service.go`, `internal/config/config.go`
- **Identified Risk:**
  1. `CreatePaymentAndJob` dereferences `*p.IdempotencyKey` on `ErrNoRows` (`repository.go:133`); while safe for `ON CONFLICT (client_id, idempotency_key)` (NULLs don't conflict), a defensive nil check prevents future panics.
  2. Omitting `Idempotency-Key` in production allows accidental client retries to create duplicate charges; making `REQUIRE_IDEMPOTENCY_KEY` configurable (and `true` by default in `production`) strengthens financial safety while keeping non-prod/existing API flexibility documented.
- **Severity:** **Low**
- **Current Implementation:** `repository.go:131-139`, `payment_handler.go:55-66`.
- **Recommended Solution:** Guard `p.IdempotencyKey == nil` defensively in `CreatePaymentAndJob` and add configurable `REQUIRE_IDEMPOTENCY_KEY` (default `true` in `production`, `false` in `development`/`test` unless configured, or keep backwards-compatible when explicitly overridden).
- **Verification Status:** **Verified** by code inspection.
- **How the Fix Will Be Tested:** Unit and integration tests verifying `RequireIdempotencyKey=true` rejects missing `Idempotency-Key` with `400`, while `false` preserves existing optional behavior.

---

### F-15: Webhook `response_body` Capture Hygiene (Low)
- **Component:** `internal/webhook/dispatcher.go`
- **Identified Risk:** Third-party callback servers returning sensitive echo payloads or control characters in `response_body` are stored verbatim (up to 4 KB) in `webhook_deliveries.response_body`.
- **Severity:** **Low**
- **Current Implementation:** `dispatcher.go:304-312` captures up to `4096` bytes (`maxCapturedResponseBytes`) verbatim.
- **Recommended Solution:** Strip NUL/control bytes (`\x00`), enforce UTF-8 validity (`strings.ToValidUTF8`), cap stored snippet cleanly (e.g., 1024–2048 bytes), and add a flag (`WEBHOOK_CAPTURE_RESPONSE_BODY`, default `true` in dev / configurable in prod) so strict deployments can store only HTTP status codes.
- **Verification Status:** **Verified** by code inspection (`dispatcher.go:304-312`).
- **How the Fix Will Be Tested:** Integration test receiving oversized/binary/NUL response body from callback server and verifying safe bounded UTF-8 storage.

---

### F-16: Race Detector (`go test -race`) & Container Build Verification Gap (Low — Environment Constraint)
- **Component:** Host build/test environment
- **Identified Risk:** Data races cannot be automatically detected without running `go test -race ./...`, and container startup cannot be verified without Docker.
- **Severity:** **Low** (environmental limitation; high importance for CI)
- **Current Implementation:** Windows host lacks `gcc`/CGO (`go test -race` exited with code 2) and lacks `docker` CLI.
- **Recommended Solution:** Design all new concurrent components (metrics, rate limiter, shutdown coordinators) with lock-free atomics or clean mutex discipline, test stress concurrency thoroughly in `tests/`, and clearly report `-race` and Docker runtime status in final verification without falsifying results.
- **Verification Status:** **Verified** (observed `go test -race` exit code 2 and `docker` missing).

---

### F-17: Real Payment Provider Adapter & Backup/DR Automation (Operational / Suspected Gaps)
- **Component:** `internal/payment/processor.go`, DB backup/restore scripts & docs
- **Identified Risk:** No live payment gateway adapter is wired yet (`UnconfiguredRealProcessor` safely returns `unknown`), and no automated backup/restore verification script exists for PostgreSQL.
- **Severity:** **Medium** (operational readiness)
- **Current Implementation:** `UnconfiguredRealProcessor` prevents fake successes; no backup/restore helper script or DR test exists.
- **Recommended Solution:** Implement PostgreSQL backup/restore scripts (`scripts/backup.ps1` / `scripts/backup.sh` using `pg_dump --format=custom` + restore verification test against PostgreSQL 18!) and complete all 6 required operational/security/DR documents (`PRODUCTION_DEPLOYMENT.md`, `SECURITY.md`, `OPERATIONS_RUNBOOK.md`, `MONITORING.md`, `DISASTER_RECOVERY.md`, updated `README.md`).
- **Verification Status:** **Verified** missing from repository.
- **How the Fix Will Be Tested:** Actually run a PostgreSQL 18 backup (`pg_dump`) -> drop/recreate DB -> restore (`pg_restore`) -> verify payment/outbox/delivery rows match 100%!

---

## Prioritized Implementation Plan

To minimize risk and preserve existing API/database stability, hardening will be executed incrementally in small, tested phases:

1. **Hardening Phase A — Financial Integrity & Schema Migration (`000002`)** *(Addresses F-01, F-05, F-10, F-08)*
   - Non-destructive migration `000002_production_hardening.up.sql` / `.down.sql`:
     - Add `lease_token UUID` to `payment_jobs` and `webhook_events`.
     - Add `client_api_keys` (backfilling existing `clients` keys automatically for zero-downtime key rotation).
     - Add `operator_audit_logs` for audited reconciliation and manual webhook retries.
   - Fix `lease_token` + unique instance `worker_id` fencing in `payment/repository.go`, `worker/payment_worker.go`, `webhook/repository.go`, `webhook/dispatcher.go`.
   - Propagate `WebhookMaxAttempts` consistently into outbox insertion.
   - Verify migration up/down/up and write explicit stale-Worker-A fencing integration test.

2. **Hardening Phase B — Graceful Shutdown & Database Reliability** *(Addresses F-02, F-04, F-14)*
   - Split `intakeCtx` vs `drainCtx` across `cmd/api/main.go`, `worker.Pool`, and `webhook.Dispatcher` so in-flight payments/webhooks finish cleanly within `ShutdownTimeout`.
   - Configurable DB pool sizing (`DB_MAX_CONNS`, `DB_MIN_CONNS`, `DB_ACQUIRE_TIMEOUT`, `DB_QUERY_TIMEOUT`, `DB_STATEMENT_TIMEOUT`), connection budget check, and transient serialization/deadlock retry helper.
   - Defensive `Idempotency-Key` guard + optional `REQUIRE_IDEMPOTENCY_KEY`.

3. **Hardening Phase C — Security, Rate Limiting, Key Rotation & SSRF Hardening** *(Addresses F-03, F-06, F-09, F-11, F-12, F-15)*
   - Reject `DefaultDevelopmentEncryptionKey` and insecure DB SSL in `APP_ENV=production`.
   - Versioned `SecretKeyRing` in `internal/security` supporting seamless `webhook_secret_version` decryption & rotation.
   - Multi-key lookup in `FindClientKeysByPrefix` / `AuthenticateClient`.
   - Per-IP (unauthenticated) & per-`client_id` (authenticated) token-bucket rate limiter + trusted proxy header option.
   - `413` body limit mapping, safe `statusRecorder`, security headers, `0.0.0.0/8` + IPv6 zone SSRF hardening, and response body sanitization.

4. **Hardening Phase D — Observability & Operational Tooling** *(Addresses F-07, F-08)*
   - `internal/metrics` collector + Prometheus-compatible `GET /metrics` endpoint (HTTP, payment, worker, webhook metrics without high-cardinality labels).
   - Complete correlation `slog` logging (`request_id`, `payment_id`, `event_id`, `delivery_id`, `client_id`).
   - `cmd/ops` CLI for audited inspection, reconciliation (`unknown -> succeeded | failed`), safe webhook retries (`failed -> retrying`), and encryption key rotation.

5. **Hardening Phase E — Container Hardening, Backup/DR Verification & Failure/Load Testing** *(Addresses F-13, F-16, F-17)*
   - Harden `Dockerfile`, `docker-compose.yml`, and `.env.example`.
   - Add backup/restore scripts and execute a real PostgreSQL 18 backup & restore verification test.
   - Add adversarial failure-injection & load/latency benchmark tests (p50/p95/p99, DB outage recovery, stale worker fencing, graceful shutdown drain, rate limiting, metrics).

6. **Hardening Phase F — Production Documentation Suite**
   - Author `PRODUCTION_DEPLOYMENT.md`, `SECURITY.md`, `OPERATIONS_RUNBOOK.md`, `MONITORING.md`, `DISASTER_RECOVERY.md`, and update `README.md`.
