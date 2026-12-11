# Security Architecture & Controls

## 1. API Authentication & Key Lifecycle

- **Credential Storage**: Client API keys (`pay_<8hex>_<48hex>`, 224 bits total randomness) are never stored in plaintext. Only a 12-character `api_key_prefix` and a 32-byte SHA-256 digest (`api_key_hash`) are persisted in `client_api_keys` (and `clients`).
- **Verification**: `middleware.AuthenticateClient` performs constant-time comparison (`crypto/subtle.ConstantTimeCompare`), validates `clients.is_active`, checks `revoked_at IS NULL`, and checks `expires_at`. Failures always return identical generic `401` JSON responses without disclosing whether a prefix existed.
- **Client Ownership**: Every payment inspection endpoint (`GET /api/v1/payments/{payment_id}`, `/timeline`, `/webhook-deliveries`) scopes queries by `client_id = authenticated_client.ID` and returns `404` for unauthorized IDs.
- **Zero-Downtime Key Rotation**:
  1. Issue overlapping secondary key: `ops rotate-api-key --client-id <uuid> --label v2 --operator <id> --reason "..."`
  2. Client deploys new key.
  3. Revoke old key: `ops revoke-api-key --prefix <old_prefix> --operator <id> --reason "..."`
- **Log Redaction**: `Authorization`, `X-API-Key`, API keys, master encryption keys, and webhook secrets are never written to `slog` logs.

---

## 2. Rate Limiting & HTTP Hardening

- **Two-Tier Token-Bucket Rate Limiting** (`internal/http/middleware/ratelimit.go`):
  - Pre-auth per-IP bucket (`RATE_LIMIT_UNAUTH_RPS=20`, `RATE_LIMIT_UNAUTH_BURST=40`) mitigates auth brute-force and unauthenticated floods before DB lookups.
  - Post-auth per-`client_id` bucket (`RATE_LIMIT_CLIENT_RPS=50`, `RATE_LIMIT_CLIENT_BURST=100`) prevents noisy-neighbor clients.
  - Only trusts `X-Forwarded-For` / `X-Real-IP` when peer IP matches `TRUSTED_PROXIES`.
- **HTTP Timeouts & Size Limits**:
  - `ReadHeaderTimeout=5s`, `ReadTimeout=15s`, `WriteTimeout=15s`, `IdleTimeout=60s`.
  - `MaxPaymentBodyBytes` defaults to `64 KiB` (`413 Payload Too Large` on overflow), `json.Decoder.DisallowUnknownFields()`, and single-object EOF check.
  - Defensive response headers (`X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Cache-Control: no-store`).

---

## 3. Outbound Callback SSRF Protections

Implemented in [internal/webhook/ssrf.go](file:///c:/Users/yoniy/Desktop/go%20simple%20webhook/internal/webhook/ssrf.go):

- **Scheme & URL Hygiene**: Production requires `https://` (`WEBHOOK_ALLOW_INSECURE_HTTP=false`). Embedded credentials (`user:pass@`), URL fragments, and invalid ports are rejected. Optional per-client `allowed_callback_hosts` further restricts target domains.
- **Blocked Destinations**: Rejects `localhost`, `*.localhost`, `*.local`, `*.internal`, `*.arpa`, IPv6 zone IDs (`%eth0`), loopback (`127.0.0.0/8`, `::1`), RFC 1918 (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`), link-local / cloud metadata (`169.254.0.0/16`, `fe80::/10`), CGNAT (`100.64.0.0/10`), `"this" network` (`0.0.0.0/8`), `192.88.99.0/24`, IPv6 ULA (`fc00::/7`), NAT64 (`64:ff9b::/96`), multicast, documentation, and IPv4-mapped IPv6 (`::ffff:127.0.0.1`).
- **DNS Rebinding Defense**: `Validator.NewHTTPClient` performs DNS lookup and IP validation inside `DialContext` **immediately before dialing the resolved IP directly**, eliminating TOCTOU rebinding between intake validation and outbound connect.
- **No Blind Redirects**: `CheckRedirect` returns `http.ErrUseLastResponse` so `3xx` redirects to internal targets are blocked.
- **Production Safety**: Local testing flags (`WEBHOOK_ALLOW_INSECURE_HTTP`, `WEBHOOK_ALLOW_PRIVATE_IPS`) cause immediate startup failure if enabled under `APP_ENV=production`.

---

## 4. Webhook Cryptography & Key Rotation

- **Payload Signatures**: Each delivery signs `"<unix_timestamp>.<raw_json_body>"` with `HMAC-SHA256` using the client's 256-bit secret and sends `X-Webhook-ID`, `X-Webhook-Timestamp`, and `X-Webhook-Signature: v1=<hex>`.
- **Verification & Replay Protection**: Receivers verify via `webhook.Verify(...)` using `hmac.Equal` (constant-time), enforcing timestamp skew bounds (e.g., `5 minutes`) and deduplicating `X-Webhook-ID` (`event_id`).
- **At-Rest Secret Encryption**: Client webhook secrets are encrypted with **AES-256-GCM** using fresh 12-byte random nonces (`crypto/rand`) via `security.KeyRing`.
- **Master Key Rotation Procedure (Zero Downtime)**:
  1. Generate a new 32-byte key: `openssl rand -hex 32`.
  2. Deploy with both keys configured: `WEBHOOK_ENCRYPTION_KEYS="1:<old_key>,2:<new_key>"` and `WEBHOOK_ENCRYPTION_KEY_VERSION=2` (all existing v1 clients continue decrypting seamlessly).
  3. Re-encrypt stored secrets to v2 with an audited run:
     ```bash
     ops rotate-encryption-keys --operator <id> --reason "quarterly key rotation"
     ```
  4. Once all clients are on version 2, remove key `1` from `WEBHOOK_ENCRYPTION_KEYS`.
