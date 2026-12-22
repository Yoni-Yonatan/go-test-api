# Go Simple Webhook - Payment Processing System

A Go-based payment processing system with webhook delivery, consisting of two independent applications:

- **Server (Chapa)**: Payment API on port 8080
- **Client (Merchant)**: Merchant application with webhook receiver on port 8081

All code is written in Go with **zero external dependencies** (standard library only).

---

## Quick Start

### Prerequisites
- Go 1.21+
- Windows (tested on Windows with Smart App Control enabled)

### Run Everything (One Command)
```powershell
cd "C:\Users\<user>\Desktop\go simple webhook"
.\run_all.bat
```

This starts both server and client in separate windows.

---

## Manual Start (Two Terminals)

### Terminal 1: Start Server (Chapa API)
```powershell
cd "C:\Users\<user>\Desktop\go simple webhook\server"
.\run_server.bat
```
- Runs on `http://localhost:8080`
- Logs stream live in the window
- Full log file: `server\server.log`
- Stop with: `server\stop_server.bat`

### Terminal 2: Run Client Commands
```powershell
cd "C:\Users\<user>\Desktop\go simple webhook\client"

# Health check
.\client.ps1 health

# Create payment + auto-starts merchant server on 8081
.\client.ps1 create-with-merchant 500 USD order-123 "http://localhost:8081/webhook"

# Get payment status
.\client.ps1 get <payment_id_from_output>

# Start standalone merchant server
.\client.ps1 merchant 8081
```

---

## Architecture

```
┌─────────────────┐     HTTP + Auth      ┌─────────────────┐
│   Client App    │ ──────────────────►  │   Server App    │
│   (Merchant)    │                      │   (Chapa)       │
│   Port 8081     │ ◄──────────────────  │   Port 8080     │
└─────────────────┘     Webhook          └─────────────────┘
```

### Communication Flow
1. **Client** creates payment via `POST /api/v1/payments` with `Authorization: Bearer <token>`
2. **Server** validates token, processes payment synchronously (~4.5s)
3. **Server** sends webhook to client's callback URL with HMAC-SHA256 signature
4. **Client** verifies signature, processes webhook, returns 200 OK

---

## Project Structure

```
go simple webhook/
├── server/                    # Chapa API (port 8080)
│   ├── main.go               # Entry point, server setup
│   ├── console.go            # Attaches to parent console (Windows, GUI build)
│   ├── run_server.bat        # Start server + stream server.log into the window
│   ├── stop_server.bat       # Stop server processes launched from this folder
│   ├── server.exe            # Trusted, already-approved binary
│   ├── server.exe~           # Byte-identical rollback copy
│   ├── server.log            # Runtime log (gitignored)
│   ├── models/               # Data models (Payment, Merchant, WebhookPayload)
│   ├── store/                # In-memory storage (thread-safe)
│   ├── handlers/             # HTTP handlers (CreatePayment, GetPayment)
│   ├── webhook/              # Webhook dispatcher with HMAC signing
│   ├── routes/               # Route registration with auth middleware
│   ├── auth/                 # Authentication system
│   │   ├── auth.go          # Token hashing, merchant store
│   │   └── middleware.go    # Auth middleware (Bearer token)
│   └── handler/              # Local copy of shared validation
│
├── client/                    # Merchant Client
│   ├── main.go               # CLI entry point
│   ├── client.ps1            # PowerShell client script (recommended)
│   ├── models/               # Shared data models
│   ├── services/             # HTTP client + Go merchant server
│   ├── handlers/             # CLI command handlers
│   └── handler/              # Local copy of shared validation
│
└── handler/                   # Shared validation (source of truth)
    └── validation.go         # Payment validation (USD/ETB, 1-1000)
```

---

## API Endpoints

### Server (Port 8080)

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| GET | `/health` | No | Health check |
| GET | `/ready` | No | Readiness check |
| POST | `/api/v1/payments` | Yes | Create payment |
| GET | `/api/v1/payments/{id}` | Yes | Get payment |

### Client Merchant (Port 8081)

| Method | Path | Description |
|--------|------|-------------|
| GET | `/health` | Health check |
| POST | `/webhook` | Receive webhook |

---

## Request/Response Examples

### Create Payment Request
```json
POST /api/v1/payments
Authorization: Bearer chapa_test_token_12345
Content-Type: application/json

{
  "amount": 500,
  "currency": "USD",
  "client_reference": "order-123",
  "callback_url": "http://localhost:8081/webhook"
}
```

### Create Payment Response
```json
{
  "payment_id": "uuid",
  "request_id": "uuid",
  "status": "succeeded|failed|pending",
  "message": "Payment processed: succeeded"
}
```

### Webhook Payload (Server → Client)
```json
POST /webhook
X-Chapa-Event-ID: uuid
X-Chapa-Timestamp: 1702634400
X-Chapa-Signature: v1=<hmac_sha256>
Content-Type: application/json

{
  "event_id": "uuid",
  "event": "payment.succeeded",
  "created_at": "2026-12-15T10:00:00Z",
  "data": {
    "payment_id": "uuid",
    "client_reference": "order-123",
    "amount": 500,
    "currency": "USD",
    "status": "succeeded"
  }
}
```

---

## Webhook Signature Verification

The webhook uses **HMAC-SHA256** with a shared secret for integrity and authenticity.

### Server Signing (`server/webhook/webhook.go`)
```go
func Sign(secret []byte, timestamp string, payload []byte) string {
    mac := hmac.New(sha256.New, secret)
    mac.Write([]byte(timestamp))
    mac.Write([]byte("."))
    mac.Write(payload)
    return "v1=" + hex.EncodeToString(mac.Sum(nil))
}
```

**Format:** `v1=<hex_encoded_hmac_sha256(timestamp + "." + payload)>`

### Client Verification

**PowerShell (`client.ps1`):**
```powershell
$signedValue = $Timestamp + "." + $Body
$mac = [System.Security.Cryptography.HMACSHA256]::new([System.Text.Encoding]::UTF8.GetBytes($WebhookSecret))
$hash = $mac.ComputeHash([System.Text.Encoding]::UTF8.GetBytes($signedValue))
$expectedSig = "v1=" + [System.BitConverter]::ToString($hash).Replace("-", "").ToLower()
$valid = Compare-ConstantTime -A $signature -B $expectedSig
```

**Go (`client/services/services.go`):**
```go
signedValue := timestamp + "." + string(body)
mac := hmac.New(sha256.New, []byte(WebhookSecret))
mac.Write([]byte(signedValue))
expectedSig := "v1=" + hex.EncodeToString(mac.Sum(nil))
valid := subtle.ConstantTimeCompare([]byte(signature), []byte(expectedSig)) == 1
```

### Headers Sent by Server
| Header | Description |
|--------|-------------|
| `X-Chapa-Event-ID` | Unique event identifier |
| `X-Chapa-Timestamp` | Unix timestamp (seconds) |
| `X-Chapa-Signature` | `v1=<hmac_sha256>` |

### Shared Secret
```
0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```
(64 hex chars = 32 bytes, configurable via `WEBHOOK_SECRET` env var)

---

## Test Cards

| Client Reference | Result |
|-----------------|--------|
| `order-123` | succeeded |
| `FAIL-order-456` | failed |
| `AMBIGUOUS-order-789` | unknown |
| `TIMEOUT-order-999` | unknown |

---

## Configuration

### Server (`.env`)
```env
SERVER_PORT=8080
WEBHOOK_SECRET=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
LOG_LEVEL=info
```

### Client (`.env`)
```env
SERVER_URL=http://localhost:8080
WEBHOOK_SECRET=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
WEBHOOK_PORT=8081
LOG_LEVEL=info
CHAPA_API_TOKEN=chapa_test_token_12345
```

---

## Important: Windows Smart App Control

**This machine has Smart App Control enabled.** It blocks any executable whose hash it hasn't approved.

### Consequences:
1. **A freshly built `server.exe` will NOT run.** The only executable that runs is the pre-approved `server.exe` on disk.
2. **Do NOT overwrite `server.exe`** with a new build unless Smart App Control is disabled (admin required, cannot be re-enabled without Windows reset).
3. **Use `client.ps1` (PowerShell)** instead of `client.exe` - it never executes a Go binary.
4. `server.exe` is a **GUI-subsystem** binary (`-H windowsgui`). Windows attaches no console, so logs are redirected to `server.log` and streamed by `run_server.bat`.

### If Smart App Control is ever disabled:
```powershell
# Server - REQUIRES -H windowsgui flag
cd server
go build -ldflags="-s -w -H windowsgui" -o server.exe .

# Client
cd client
go build -ldflags="-s -w" -o client.exe .
```

---

## Development

### Build (when Smart App Control is disabled)
```powershell
# Server
cd server
go build -ldflags="-s -w -H windowsgui" -o server.exe .

# Client
cd client
go build -ldflags="-s -w" -o client.exe .
```

### Test
```powershell
go test ./...
go vet ./...
```

---

## Key Design Decisions

1. **Synchronous Processing**: Payment completes before HTTP response returns
2. **In-Memory Storage**: No database dependency for simplicity
3. **Shared Validation**: Single source of truth in `handler/` module
4. **Constant-Time Comparison**: Prevents timing attacks on tokens/signatures
5. **No External Dependencies**: Only Go standard library
6. **All Go**: No Python, no external services

---

## Security Notes

- API tokens are SHA-256 hashed before storage
- Webhook signatures use HMAC-SHA256 with constant-time comparison
- Health endpoints are public (no auth)
- All payment endpoints require valid Bearer token
- Webhook secret separate from API token

---

## Limitations

- Single merchant (hardcoded test token)
- No webhook retry logic
- In-memory storage (data lost on restart)
- No rate limiting
- No TLS/HTTPS (development only)

---

## License

MIT