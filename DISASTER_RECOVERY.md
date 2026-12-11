# Disaster Recovery & Backup Strategy

## 1. Recovery Objectives

Recommended targets (dependent on hosting infrastructure and WAL archiving configuration):
- **RPO (Recovery Point Objective)**: `<= 5 minutes` with managed PostgreSQL WAL archiving / PITR (`<= 1 hour` with scheduled snapshots only).
- **RTO (Recovery Time Objective)**: `<= 15 minutes` for database restore + stateless Go service restart.

---

## 2. Backup Strategy

1. **Automated Logical / Physical Backups**:
   - Use [scripts/backup.sh](file:///c:/Users/yoniy/Desktop/go%20simple%20webhook/scripts/backup.sh) (Linux/macOS) or [scripts/backup.ps1](file:///c:/Users/yoniy/Desktop/go%20simple%20webhook/scripts/backup.ps1) (Windows) to produce custom-format dumps (`pg_dump --format=custom`) paired with `.sha256` checksums.
   - Set `BACKUP_GPG_RECIPIENT` (or KMS envelope encryption / encrypted S3 bucket) so backups are **always encrypted at rest** before offsite upload.
   - In production managed PostgreSQL (RDS / Cloud SQL / Patroni), enable continuous **WAL archiving + Point-in-Time Recovery (PITR)** alongside daily snapshots.
2. **Retention Policy**:
   - Hourly/6-hour incremental WAL/snapshots: retain 7 days.
   - Daily encrypted backups: retain 30–90 days.
   - Financial audit records (`payments`, `webhook_events`, `webhook_deliveries`, `operator_audit_logs`): **never deleted automatically** upon webhook completion.
3. **Backup Verification Rule**:
   - A backup is **not considered valid until restoration into an isolated staging database is tested and verified**.

---

## 3. Restore Procedure

Linux / macOS:
```bash
TARGET_DATABASE_URL="postgres://postgres:...@host:5432/payments_restored?sslmode=require" \
  ./scripts/restore.sh ./backups/payments_20261207T120000Z.dump.gpg
```

Windows PowerShell:
```powershell
.\scripts\restore.ps1 `
  -TargetDatabaseUrl "postgres://postgres@127.0.0.1:5432/payments_restored?sslmode=disable" `
  -DumpPath ".\backups\payments_20261207T120000Z.dump"
```

After restore:
1. Verify row counts and recent timestamps in `payments`, `payment_jobs`, `webhook_events`, `webhook_deliveries`, and `operator_audit_logs`.
2. Start `payment-service` (with the matching `WEBHOOK_ENCRYPTION_KEYS`!).
3. Inspect any `unknown` or `processing` jobs via `ops list-unknown` / `ops list-expired-jobs` and reconcile before resuming client payouts.

---

## 4. Recovery Behavior Across Failure Scenarios

| Failure Scenario | Expected System Behavior & Recovery |
|---|---|
| **PostgreSQL unavailable** | `GET /ready` returns `503`; API returns `500`/`503` without corrupting state; workers log transient DB errors and resume polling automatically once DB returns. |
| **PostgreSQL restart** | `pgxpool` health checks recycle broken sockets; embedded migrations remain idempotent (`schema_migrations`); pending jobs and webhooks resume cleanly. |
| **Application restart (`SIGTERM`)** | Two-phase drain stops new HTTP/job/webhook claims immediately while allowing active 4–5s payments and in-flight HTTP webhooks to finish within `SHUTDOWN_TIMEOUT`. |
| **Abrupt worker crash (`SIGKILL`)** | Lease `locked_until` expires; recovery sweep transitions mid-processing payments to `unknown` (`worker_lease_expired`) and `reconcile_required` so no double-charge occurs. Pending webhook events re-claim after lease expiry. |
| **Interrupted transaction** | PostgreSQL rolls back uncommitted transactions automatically (`defer tx.Rollback`); payment creation and outbox insertion remain atomic. |
| **Failed webhook delivery exhaustion** | Event stops at `failed`; `payments.status` remains `succeeded`; operator fixes endpoint issue and runs `ops retry-webhook` (audited). |
