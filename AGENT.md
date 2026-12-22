# Go Simple Webhook - Agent Documentation

## Project Overview

A Go-based payment processing system with webhook delivery, consisting of two independent applications:

- **Server (Chapa)**: Payment API on port 8080
- **Client (Merchant)**: Merchant application with webhook receiver on port 8081

All code is written in Go. No external dependencies beyond standard library.

## Machine Constraints (READ FIRST)

This machine has **Smart App Control** enabled
(`HKLM\SYSTEM\CurrentControlSet\Control\CI\Policy\VerifiedAndReputablePolicyState = 1`).
It blocks any executable whose hash it has not already approved:

```
Program 'server.exe' failed to run:
An Application Control policy has blocked this file
```

Consequences that shape everything below:

1. **A freshly built `server.exe` will not run.** `go build` therefore does not
   produce a usable server on this machine. The only executable that runs is the
   one already approved on disk (`server.exe`, md5 `a2a2434ddc0d53ab66087e80fc85b6dd`);
   byte-identical copies of it run too, because the hash is the same.
   **Do not overwrite `server.exe` with a new build** unless Smart App Control is
   first disabled (admin required, and Microsoft states it cannot be re-enabled
   without resetting Windows). Keep `server.exe~` as the rollback copy.
2. This is why `client/client.ps1` is a pure-PowerShell client: it never executes
   a Go binary. Run the client through `client.ps1`, not through `client.exe`.
3. `server.exe` is a **GUI-subsystem** binary (`-H windowsgui`). Windows attaches
   no console to such a process, so its `slog` output used to be discarded
   silently - the reason "there were no logs" in PowerShell. The server is now
   started with its stdout/stderr **redirected into `server/server.log`**, and
   `run_server.bat` streams that file into the terminal.

`server/console.go` and the logging changes in `server/main.go` are the
proper fix (attach to the launching console + always log to `server.log`). They
are committed in the source but **cannot be compiled and deployed while Smart
App Control is on**. If the policy is ever disabled, run
`go build -ldflags="-s -w -H windowsgui" -o server.exe .` and the server will
print its logs straight into the terminal.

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
2. **Server** validates token, processes payment synchronously
3. **Server** sends webhook to client's callback URL with HMAC-SHA256 signature
4. **Client** verifies signature, processes webhook, returns 200 OK

## Project Structure

```
go simple webhook/
├── server/                    # Chapa API (port 8080)
│   ├── main.go               # Entry point, server setup
│   ├── console.go            # Attaches to parent console (Windows, GUI build)
│   ├── go.mod
│   ├── run_server.bat        # Start server + stream server.log into the window
│   ├── stop_server.bat       # Stop server processes launched from this folder
│   ├── server.exe            # Trusted, already-approved binary (see Constraints)
│   ├── server.exe~           # Byte-identical rollback copy of server.exe
│   ├── server.log            # Runtime log (gitignored) - written by redirection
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
│   ├── go.mod
│   ├── client.ps1            # PowerShell client script
│   ├── models/               # Shared data models
│   ├── services/             # HTTP client + Go merchant server
│   ├── handlers/             # CLI command handlers
│   └── handler/              # Local copy of shared validation
│
└── handler/                   # Shared validation (source of truth)
    ├── go.mod
    └── validation.go         # Payment validation (USD/ETB, 1-1000)
```

## Key Components

### Server (Chapa)

**Authentication** (`server/auth/`)
- SHA-256 token hashing with constant-time comparison
- In-memory merchant store with token verification
- Middleware protects `/api/v1/*` routes, allows `/health`, `/ready`

**Payment Processing** (`server/handlers/`)
- Synchronous processing (4.5s simulated delay)
- Returns final status (succeeded/failed/unknown)
- Triggers webhook on completion

**Webhook Dispatcher** (`server/webhook/`)
- HMAC-SHA256 signing with shared secret
- Headers: `X-Chapa-Event-ID`, `X-Chapa-Timestamp`, `X-Chapa-Signature`
- Retries not implemented (single attempt)

**Storage** (`server/store/`)
- Thread-safe in-memory map with RWMutex
- UUID generation via crypto/rand

### Client (Merchant)

**HTTP Client** (`client/services/`)
- Sends `Authorization: Bearer <token>` header
- Validates requests using shared validation module
- Handles webhook verification

**Merchant Server** (`client/services/`)
- Go HTTP server on configurable port (default 8081)
- Endpoints: `/health`, `/webhook`
- Verifies HMAC-SHA256 signatures with constant-time comparison

**CLI** (`client/main.go`, `client/handlers/`)
- Commands: `health`, `create`, `create-with-merchant`, `get`, `merchant`
- PowerShell wrapper (`client.ps1`) for Windows

### Shared Validation (`handler/validation.go`)

- Currency: USD or ETB only
- Amount: 1-1000 (inclusive)
- Required fields: client_reference, callback_url

## Configuration

### Server (.env)
```env
SERVER_PORT=8080
WEBHOOK_SECRET=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
LOG_LEVEL=info
```

### Client (.env)
```env
SERVER_URL=http://localhost:8080
WEBHOOK_SECRET=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
WEBHOOK_PORT=8081
LOG_LEVEL=info
CHAPA_API_TOKEN=chapa_test_token_12345
```

## Running the System

### Terminal 1: Server

```powershell
cd "C:\Users\yoniy\Desktop\go simple webhook\server"
.\run_server.bat
```

`run_server.bat` stops any leftover instance, starts `server.exe` with its output
redirected into `server.log`, and streams that file into the window - the only way
to see server logs while Smart App Control forces the GUI-subsystem build.

Do **not** launch `server.exe` directly: with no console and no redirection it
starts silently, and a second copy fails with `bind: Only one usage of each
socket address` while keeping on running invisibly. That leftover process keeps
port 8080 busy, which is what used to look like "the server side has an error"
while the client still got its response from the earlier instance.

Stop the server with `server\stop_server.bat` (it kills only processes launched
from this folder, by executable path).

### Terminal 2: Client
```powershell
cd "C:\Users\yoniy\Desktop\go simple webhook\client"

# Health check
.\client.ps1 health

# Create payment + auto-starts Go merchant server on 8081
.\client.ps1 create-with-merchant 500 USD order-123 "http://localhost:8081/webhook"

# Get payment status
.\client.ps1 get <payment_id_from_output>
```

### Manual Merchant Server
```powershell
cd "C:\Users\yoniy\Desktop\go simple webhook\client"
go run . merchant --port 8081
```

## API Endpoints

### Server (Port 8080)

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| GET | /health | No | Health check |
| GET | /ready | No | Readiness check |
| POST | /api/v1/payments | Yes | Create payment |
| GET | /api/v1/payments/{id} | Yes | Get payment |

### Client Merchant (Port 8081)

| Method | Path | Description |
|--------|------|-------------|
| GET | /health | Health check |
| POST | /webhook | Receive webhook |

## Payment Request/Response

### Create Payment Request
```json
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

### Webhook Payload
```json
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

## Webhook Signature Verification

```go
// Server signs
signedValue := timestamp + "." + body
mac := hmac.New(sha256.New, secret)
mac.Write([]byte(signedValue))
signature := "v1=" + hex.EncodeToString(mac.Sum(nil))

// Client verifies
expectedSig := "v1=" + hex.EncodeToString(hmac.New(sha256.New, secret).Sum([]byte(timestamp + "." + body)))
valid := subtle.ConstantTimeCompare([]byte(signature), []byte(expectedSig)) == 1
```

## Test Cards

| Client Reference | Result |
|-----------------|--------|
| `order-123` | succeeded |
| `FAIL-order-456` | failed |
| `AMBIGUOUS-order-789` | unknown |
| `TIMEOUT-order-999` | unknown |

## Development

### Build

**Read the Machine Constraints section first.** On this machine a rebuilt
`server.exe` is blocked by Smart App Control and will not run. Only build after
that policy has been disabled.

```powershell
# Server - the -H windowsgui flag is REQUIRED. A console-subsystem build is
# refused by the policy ("An Application Control policy has blocked this file"),
# and a GUI-subsystem build gets no console, which is why run_server.bat
# redirects its output to server.log (console.go's AttachConsole call is the
# clean fix for that, but it cannot be compiled in while the policy is on).
cd server
go build -ldflags="-s -w -H windowsgui" -o server.exe .

# Client - also blocked by the policy; client.ps1 exists so the normal workflow
# never has to execute this binary.
cd client
go build -ldflags="-s -w" -o client.exe .
```

Before replacing the known-good server, verify a new build actually starts:

```powershell
.\server.exe      # "An Application Control policy has blocked this file" -> restore server.exe~
```

### Test
```powershell
go test ./...
go vet ./...
```

## Key Design Decisions

1. **Synchronous Processing**: Payment completes before HTTP response returns
2. **In-Memory Storage**: No database dependency for simplicity
3. **Shared Validation**: Single source of truth in `handler/` module
4. **Constant-Time Comparison**: Prevents timing attacks on tokens/signatures
5. **No External Dependencies**: Only Go standard library
6. **All Go**: No Python, no external services

## Security Notes

- API tokens are SHA-256 hashed before storage
- Webhook signatures use HMAC-SHA256 with constant-time comparison
- Health endpoints are public (no auth)
- All payment endpoints require valid Bearer token
- Webhook secret separate from API token

## Limitations

- Single merchant (hardcoded test token)
- No webhook retry logic
- In-memory storage (data lost on restart)
- No rate limiting
- No TLS/HTTPS (development only)