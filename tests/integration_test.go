package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-service/internal/config"
	"payment-service/internal/database"
	httpapi "payment-service/internal/http"
	"payment-service/internal/id"
	"payment-service/internal/payment"
	"payment-service/internal/security"
	"payment-service/internal/webhook"
	"payment-service/internal/worker"
	"payment-service/migrations"
)

type testEnv struct {
	pool        *pgxpool.Pool
	cipher      *security.SecretCipher
	paymentRepo *payment.PostgresRepository
	webhookRepo *webhook.PostgresRepository
	logger      *slog.Logger
}

type seededClient struct {
	Client        payment.Client
	RawAPIKey     string
	WebhookSecret []byte
}

func setupTestEnv(t *testing.T) *testEnv {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL or DATABASE_URL must be set for PostgreSQL integration tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pool, err := database.NewPool(ctx, dsn)
	if err != nil {
		t.Fatalf("connect PostgreSQL: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := database.RunMigrations(ctx, pool, migrations.FS); err != nil {
		t.Fatalf("run migrations: %v", err)
	}

	if _, err := pool.Exec(ctx, `TRUNCATE operator_audit_logs, webhook_deliveries, webhook_events, payment_jobs, payments, client_api_keys, clients CASCADE`); err != nil {
		t.Fatalf("truncate tables: %v", err)
	}

	encKey, err := security.ParseEncryptionKey(config.DefaultDevelopmentEncryptionKey)
	if err != nil {
		t.Fatalf("parse encryption key: %v", err)
	}
	cipher, err := security.NewSecretCipher(encKey)
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return &testEnv{
		pool:        pool,
		cipher:      cipher,
		paymentRepo: payment.NewPostgresRepository(pool),
		webhookRepo: webhook.NewPostgresRepository(pool),
		logger:      logger,
	}
}

func (e *testEnv) seedClient(t *testing.T, name string) seededClient {
	t.Helper()

	clientID, err := id.New()
	if err != nil {
		t.Fatalf("new uuid: %v", err)
	}
	rawKey, prefix, keyHash, err := security.GenerateAPIKey()
	if err != nil {
		t.Fatalf("generate api key: %v", err)
	}
	rawSecret, err := security.GenerateWebhookSecret()
	if err != nil {
		t.Fatalf("generate webhook secret: %v", err)
	}
	encSecret, err := e.cipher.Encrypt([]byte(rawSecret))
	if err != nil {
		t.Fatalf("encrypt secret: %v", err)
	}

	c := payment.Client{
		ID:                     clientID,
		Name:                   name,
		APIKeyPrefix:           prefix,
		APIKeyHash:             keyHash,
		WebhookSecretEncrypted: encSecret,
		WebhookSecretVersion:   1,
		IsActive:               true,
	}
	if err := e.paymentRepo.CreateClient(context.Background(), c); err != nil {
		t.Fatalf("CreateClient: %v", err)
	}
	return seededClient{
		Client:        c,
		RawAPIKey:     rawKey,
		WebhookSecret: []byte(rawSecret),
	}
}

func newTestStack(
	t *testing.T,
	env *testEnv,
	proc payment.PaymentProcessor,
	allowLocalCallbacks bool,
	workerCfgOverride *worker.Config,
	dispatchCfgOverride *webhook.DispatcherConfig,
) (http.Handler, *payment.Service, *worker.Pool, *webhook.Dispatcher) {
	t.Helper()

	validator := webhook.NewValidator(webhook.SSRFConfig{
		AllowInsecureHTTP: allowLocalCallbacks,
		AllowPrivateIPs:   allowLocalCallbacks,
	})

	wCfg := worker.Config{
		WorkerCount:         2,
		PollInterval:        25 * time.Millisecond,
		RecoveryInterval:    200 * time.Millisecond,
		LeaseDuration:       5 * time.Second,
		ProcessorTimeout:    10 * time.Second,
		MinExpectedDuration: 4000 * time.Millisecond,
		MaxExpectedDuration: 5000 * time.Millisecond,
	}
	if workerCfgOverride != nil {
		wCfg = *workerCfgOverride
	}
	dCfg := webhook.DispatcherConfig{
		WorkerCount:         2,
		PollInterval:        25 * time.Millisecond,
		RecoveryInterval:    200 * time.Millisecond,
		LeaseDuration:       5 * time.Second,
		HTTPTimeout:         500 * time.Millisecond,
		MaxAttempts:         4,
		BaseBackoff:         30 * time.Millisecond,
		MaxBackoff:          120 * time.Millisecond,
		AllowInsecureHTTP:   allowLocalCallbacks,
		AllowPrivateIPs:     allowLocalCallbacks,
		CaptureResponseBody: true,
	}
	if dispatchCfgOverride != nil {
		dCfg = *dispatchCfgOverride
	}
	wCfg.WebhookMaxAttempts = dCfg.MaxAttempts
	svc := payment.NewServiceWithOptions(env.paymentRepo, validator, env.logger, payment.ServiceOptions{
		WebhookMaxAttempts: dCfg.MaxAttempts,
	})
	wPool := worker.NewPool(env.paymentRepo, proc, wCfg, env.logger)
	disp := webhook.NewDispatcher(env.webhookRepo, env.cipher, validator, dCfg, env.logger)

	svc.SetOnQueuedCallback(wPool.Notify)
	wPool.SetOutboxNotifier(disp.Notify)

	router := httpapi.NewRouter(env.logger, env.paymentRepo, svc, env.webhookRepo, env.pool)
	return router, svc, wPool, disp
}

func doJSONRequest(t *testing.T, h http.Handler, method, path, apiKey, idemKey string, body any) *httptest.ResponseRecorder {
	t.Helper()

	var bodyReader io.Reader
	if body != nil {
		switch v := body.(type) {
		case string:
			bodyReader = bytes.NewBufferString(v)
		default:
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("marshal request: %v", err)
			}
			bodyReader = bytes.NewReader(b)
		}
	}

	req := httptest.NewRequest(method, path, bodyReader)
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

func TestHTTPValidationAuthIdempotencyAndOwnership(t *testing.T) {
	env := setupTestEnv(t)
	clientA := env.seedClient(t, "Client A")
	clientB := env.seedClient(t, "Client B")

	proc, _ := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
		MinDuration: 20 * time.Millisecond,
		MaxDuration: 30 * time.Millisecond,
	})
	// Production SSRF rules enabled (allowLocalCallbacks=false) to verify validation rejects http:// and private IPs.
	router, _, _, _ := newTestStack(t, env, proc, false, nil, nil)

	// Health & readiness probes
	if rr := doJSONRequest(t, router, http.MethodGet, "/health", "", "", nil); rr.Code != http.StatusOK {
		t.Fatalf("GET /health = %d, want 200", rr.Code)
	}
	if rr := doJSONRequest(t, router, http.MethodGet, "/ready", "", "", nil); rr.Code != http.StatusOK {
		t.Fatalf("GET /ready = %d, want 200", rr.Code)
	}

	// Unauthenticated request -> 401
	rr := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", "", "k1", map[string]any{
		"amount":           2000,
		"currency":         "ETB",
		"client_reference": "ORDER-1",
		"callback_url":     "https://93.184.216.34/webhooks",
	})
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", rr.Code)
	}

	// Invalid requests -> 400
	invalidPayloads := []any{
		map[string]any{"amount": 0, "currency": "ETB", "client_reference": "ORD-1", "callback_url": "https://93.184.216.34/cb"},
		map[string]any{"amount": 100, "currency": "etb", "client_reference": "ORD-1", "callback_url": "https://93.184.216.34/cb"},
		map[string]any{"amount": 100, "currency": "ETB", "client_reference": "   ", "callback_url": "https://93.184.216.34/cb"},
		map[string]any{"amount": 100, "currency": "ETB", "client_reference": "ORD-1", "callback_url": "http://93.184.216.34/cb"},
		map[string]any{"amount": 100, "currency": "ETB", "client_reference": "ORD-1", "callback_url": "https://127.0.0.1/cb"},
		map[string]any{"amount": 100, "currency": "ETB", "client_reference": "ORD-1", "callback_url": "https://169.254.169.254/latest"},
		`{"amount":100,"currency":"ETB","client_reference":"ORD-1","callback_url":"https://93.184.216.34/cb","extra":1}`,
	}
	for i, body := range invalidPayloads {
		badResp := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", clientA.RawAPIKey, fmt.Sprintf("bad-%d", i), body)
		if badResp.Code != http.StatusBadRequest {
			t.Errorf("invalid payload #%d returned %d, want 400 (body=%s)", i, badResp.Code, badResp.Body.String())
		}
	}

	// 1. Valid payment request (using public IP literal so no external DNS required in offline test)
	validBody := map[string]any{
		"amount":           2000,
		"currency":         "ETB",
		"client_reference": "ORDER-10025",
		"callback_url":     "https://93.184.216.34/webhooks/payment",
	}
	createResp := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", clientA.RawAPIKey, "idem-100", validBody)
	if createResp.Code != http.StatusAccepted {
		t.Fatalf("create payment status = %d, want 202 (body=%s)", createResp.Code, createResp.Body.String())
	}
	var created struct {
		PaymentID string         `json:"payment_id"`
		RequestID string         `json:"request_id"`
		Status    payment.Status `json:"status"`
	}
	if err := json.Unmarshal(createResp.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if !id.IsValid(created.PaymentID) || !id.IsValid(created.RequestID) {
		t.Fatalf("invalid UUIDs in create response: %+v", created)
	}

	// 3. Duplicate idempotency key with identical payload -> same payment_id
	dupResp := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", clientA.RawAPIKey, "idem-100", validBody)
	if dupResp.Code != http.StatusAccepted {
		t.Fatalf("duplicate idempotent status = %d, want 202", dupResp.Code)
	}
	var dup struct {
		PaymentID string `json:"payment_id"`
	}
	_ = json.Unmarshal(dupResp.Body.Bytes(), &dup)
	if dup.PaymentID != created.PaymentID {
		t.Fatalf("duplicate payment_id = %s, want %s", dup.PaymentID, created.PaymentID)
	}

	// 4. Duplicate idempotency key with DIFFERENT payload -> 409 Conflict
	conflictBody := map[string]any{
		"amount":           3500,
		"currency":         "ETB",
		"client_reference": "ORDER-10025",
		"callback_url":     "https://93.184.216.34/webhooks/payment",
	}
	conflictResp := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", clientA.RawAPIKey, "idem-100", conflictBody)
	if conflictResp.Code != http.StatusConflict {
		t.Fatalf("idempotency conflict status = %d, want 409", conflictResp.Code)
	}

	// Client-scoped uniqueness: Client B can reuse "idem-100" for its own payment
	clientBResp := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", clientB.RawAPIKey, "idem-100", validBody)
	if clientBResp.Code != http.StatusAccepted {
		t.Fatalf("client B reuse status = %d, want 202", clientBResp.Code)
	}

	// Client ownership enforcement: Client B cannot read Client A's payment, timeline, or deliveries
	for _, ep := range []string{
		"/api/v1/payments/" + created.PaymentID,
		"/api/v1/payments/" + created.PaymentID + "/timeline",
		"/api/v1/payments/" + created.PaymentID + "/webhook-deliveries",
	} {
		ownResp := doJSONRequest(t, router, http.MethodGet, ep, clientB.RawAPIKey, "", nil)
		if ownResp.Code != http.StatusNotFound {
			t.Errorf("GET %s as Client B returned %d, want 404", ep, ownResp.Code)
		}
	}
}

func TestEndToEndRequired4To5SecondTimingAndWebhookDelivery(t *testing.T) {
	env := setupTestEnv(t)
	client := env.seedClient(t, "Timing Client")

	type receivedWebhook struct {
		Body      []byte
		EventID   string
		Timestamp string
		Signature string
	}
	var mu sync.Mutex
	var received []receivedWebhook

	cbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, receivedWebhook{
			Body:      body,
			EventID:   r.Header.Get(webhook.HeaderWebhookID),
			Timestamp: r.Header.Get(webhook.HeaderWebhookTimestamp),
			Signature: r.Header.Get(webhook.HeaderWebhookSignature),
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"received":true}`))
	}))
	defer cbServer.Close()

	// Scenario 9: Mock processor configured within required 4,000-5,000ms window
	proc, err := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
		MinDuration: 4150 * time.Millisecond,
		MaxDuration: 4550 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewConfigurableMockProcessor: %v", err)
	}
	router, _, wPool, disp := newTestStack(t, env, proc, true, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { defer bg.Done(); wPool.Run(ctx) }()
	go func() { defer bg.Done(); disp.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		bg.Wait()
	})

	startHTTP := time.Now()
	createResp := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", client.RawAPIKey, "timing-001", map[string]any{
		"amount":           2000,
		"currency":         "ETB",
		"client_reference": "ORDER-TIMING-1",
		"callback_url":     cbServer.URL + "/webhooks/payment",
	})
	httpElapsed := time.Since(startHTTP)
	if createResp.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, want 202 (%s)", createResp.Code, createResp.Body.String())
	}
	if httpElapsed > 1500*time.Millisecond {
		t.Fatalf("POST /payments took %v; expected immediate 202 response without waiting for 4-5s processing", httpElapsed)
	}

	var created struct {
		PaymentID string `json:"payment_id"`
	}
	_ = json.Unmarshal(createResp.Body.Bytes(), &created)

	waitUntil(t, 10*time.Second, func() bool {
		mu.Lock()
		n := len(received)
		mu.Unlock()
		if n != 1 {
			return false
		}
		tlResp := doJSONRequest(t, router, http.MethodGet, "/api/v1/payments/"+created.PaymentID+"/timeline", client.RawAPIKey, "", nil)
		if tlResp.Code != http.StatusOK {
			return false
		}
		var checkTL payment.PaymentTimeline
		if err := json.Unmarshal(tlResp.Body.Bytes(), &checkTL); err != nil {
			return false
		}
		return len(checkTL.WebhookEvents) == 1 && checkTL.WebhookEvents[0].Status == "delivered"
	}, "webhook delivery and persistence after 4-5s payment processing")

	// Verify GET /payments/{id} and GET /payments/{id}/timeline
	tlResp := doJSONRequest(t, router, http.MethodGet, "/api/v1/payments/"+created.PaymentID+"/timeline", client.RawAPIKey, "", nil)
	if tlResp.Code != http.StatusOK {
		t.Fatalf("timeline status = %d, want 200", tlResp.Code)
	}
	var tl payment.PaymentTimeline
	if err := json.Unmarshal(tlResp.Body.Bytes(), &tl); err != nil {
		t.Fatalf("decode timeline: %v", err)
	}
	if tl.Payment.Status != payment.StatusSucceeded {
		t.Fatalf("payment status = %s, want succeeded", tl.Payment.Status)
	}
	if tl.Payment.ProcessingDurationMs == nil {
		t.Fatal("processing_duration_ms is nil")
	}
	durMs := *tl.Payment.ProcessingDurationMs
	if durMs < 4000 || durMs > 5000 {
		t.Fatalf("processing_duration_ms = %d, required to be in [4000, 5000]", durMs)
	}
	if tl.Payment.ProcessingStartedAt == nil || tl.Payment.ProcessingCompletedAt == nil {
		t.Fatal("missing processing_started_at or processing_completed_at")
	}
	if len(tl.WebhookEvents) != 1 || len(tl.WebhookDeliveries) != 1 {
		t.Fatalf("expected 1 webhook event and 1 delivery, got %d / %d", len(tl.WebhookEvents), len(tl.WebhookDeliveries))
	}
	if tl.WebhookEvents[0].Status != "delivered" || tl.WebhookDeliveries[0].DurationMs == nil {
		t.Fatalf("unexpected webhook delivery state: %+v / %+v", tl.WebhookEvents[0], tl.WebhookDeliveries[0])
	}

	// Verify webhook JSON payload & HMAC signature
	mu.Lock()
	wh := received[0]
	mu.Unlock()
	if err := webhook.Verify(client.WebhookSecret, wh.Timestamp, wh.Signature, wh.Body, time.Now().UTC(), 5*time.Minute); err != nil {
		t.Fatalf("webhook signature verification failed: %v", err)
	}
	var evBody struct {
		EventID   string `json:"event_id"`
		Event     string `json:"event"`
		CreatedAt string `json:"created_at"`
		Data      struct {
			PaymentID       string `json:"payment_id"`
			ClientReference string `json:"client_reference"`
			Amount          int64  `json:"amount"`
			Currency        string `json:"currency"`
			Status          string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wh.Body, &evBody); err != nil {
		t.Fatalf("decode webhook JSON: %v", err)
	}
	if evBody.EventID != wh.EventID || evBody.Event != "payment.succeeded" ||
		evBody.Data.PaymentID != created.PaymentID || evBody.Data.Amount != 2000 ||
		evBody.Data.Currency != "ETB" || evBody.Data.Status != "succeeded" {
		t.Fatalf("unexpected webhook payload: %+v", evBody)
	}
}

func TestPaymentFailureAndTimeoutReconciliation(t *testing.T) {
	env := setupTestEnv(t)
	client := env.seedClient(t, "Failure/Timeout Client")

	var mu sync.Mutex
	var events []string
	cbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		events = append(events, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer cbServer.Close()

	proc, _ := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
		MinDuration: 20 * time.Millisecond,
		MaxDuration: 30 * time.Millisecond,
		ScriptedFunc: func(ctx context.Context, p payment.Payment) (payment.PaymentResult, error) {
			if p.ClientReference == "DECLINE-1" {
				return payment.PaymentResult{
					Status:        payment.StatusFailed,
					FailureCode:   "insufficient_funds",
					FailureReason: "declined by issuer",
				}, payment.ErrProcessorDeclined
			}
			// Simulate slow provider exceeding ProcessorTimeout
			select {
			case <-ctx.Done():
				return payment.PaymentResult{Status: payment.StatusUnknown}, ctx.Err()
			case <-time.After(2 * time.Second):
				return payment.PaymentResult{Status: payment.StatusSucceeded}, nil
			}
		},
	})

	wCfg := worker.Config{
		WorkerCount:         2,
		PollInterval:        20 * time.Millisecond,
		RecoveryInterval:    200 * time.Millisecond,
		LeaseDuration:       5 * time.Second,
		ProcessorTimeout:    120 * time.Millisecond,
		MinExpectedDuration: 10 * time.Millisecond,
		MaxExpectedDuration: 500 * time.Millisecond,
	}
	router, svc, wPool, disp := newTestStack(t, env, proc, true, &wCfg, nil)

	ctx, cancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { defer bg.Done(); wPool.Run(ctx) }()
	go func() { defer bg.Done(); disp.Run(ctx) }()
	t.Cleanup(func() { cancel(); bg.Wait() })

	// 6. Payment processing failure -> failed + payment.failed webhook
	rFail := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", client.RawAPIKey, "fail-1", map[string]any{
		"amount":           1500,
		"currency":         "USD",
		"client_reference": "DECLINE-1",
		"callback_url":     cbServer.URL + "/cb",
	})
	var failCreated struct{ PaymentID string `json:"payment_id"` }
	_ = json.Unmarshal(rFail.Body.Bytes(), &failCreated)

	// 7. Payment processing timeout -> unknown (NOT failed!), no premature webhook
	rTimeout := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", client.RawAPIKey, "timeout-1", map[string]any{
		"amount":           1800,
		"currency":         "USD",
		"client_reference": "TIMEOUT-1",
		"callback_url":     cbServer.URL + "/cb",
	})
	var timeoutCreated struct{ PaymentID string `json:"payment_id"` }
	_ = json.Unmarshal(rTimeout.Body.Bytes(), &timeoutCreated)

	waitUntil(t, 5*time.Second, func() bool {
		p1, err1 := svc.GetPayment(context.Background(), client.Client.ID, failCreated.PaymentID)
		p2, err2 := svc.GetPayment(context.Background(), client.Client.ID, timeoutCreated.PaymentID)
		mu.Lock()
		n := len(events)
		mu.Unlock()
		return err1 == nil && err2 == nil &&
			p1.Status == payment.StatusFailed &&
			p2.Status == payment.StatusUnknown &&
			n == 1
	}, "failure webhook and timeout->unknown state")

	// Reconcile the unknown payment to succeeded -> now emits payment.succeeded webhook
	provRef := "reconciled_tx_999"
	if err := svc.ReconcileUnknown(context.Background(), timeoutCreated.PaymentID, payment.StatusSucceeded, &provRef, nil, nil); err != nil {
		t.Fatalf("ReconcileUnknown: %v", err)
	}
	disp.Notify()

	waitUntil(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) == 2
	}, "reconciled webhook delivery")
}

func TestWebhookRetries500TimeoutAndDuplicateIdempotency(t *testing.T) {
	env := setupTestEnv(t)
	client := env.seedClient(t, "Retry Client")

	// Case A: Callback server returns 500 twice, times out once, then returns 200 on attempt 4.
	var attempts atomic.Int32
	var mu sync.Mutex
	var seenEventIDs []string
	var seenBodies [][]byte

	flakyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := attempts.Add(1)

		mu.Lock()
		seenEventIDs = append(seenEventIDs, r.Header.Get(webhook.HeaderWebhookID))
		seenBodies = append(seenBodies, body)
		mu.Unlock()

		switch n {
		case 1, 2:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("upstream error"))
		case 3:
			// Exceed WebhookHTTPTimeout (120ms) to trigger timeout retry
			time.Sleep(250 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer flakyServer.Close()

	proc, _ := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
		MinDuration: 15 * time.Millisecond,
		MaxDuration: 25 * time.Millisecond,
	})
	dCfg := webhook.DispatcherConfig{
		WorkerCount:       1,
		PollInterval:      20 * time.Millisecond,
		RecoveryInterval:  200 * time.Millisecond,
		LeaseDuration:     5 * time.Second,
		HTTPTimeout:       120 * time.Millisecond,
		MaxAttempts:       4,
		BaseBackoff:       30 * time.Millisecond,
		MaxBackoff:        80 * time.Millisecond,
		AllowInsecureHTTP: true,
		AllowPrivateIPs:   true,
	}
	wCfg := worker.Config{
		WorkerCount:         1,
		PollInterval:        20 * time.Millisecond,
		RecoveryInterval:    200 * time.Millisecond,
		LeaseDuration:       5 * time.Second,
		ProcessorTimeout:    5 * time.Second,
		MinExpectedDuration: 10 * time.Millisecond,
		MaxExpectedDuration: 500 * time.Millisecond,
	}
	router, _, wPool, disp := newTestStack(t, env, proc, true, &wCfg, &dCfg)

	ctx, cancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { defer bg.Done(); wPool.Run(ctx) }()
	go func() { defer bg.Done(); disp.Run(ctx) }()
	t.Cleanup(func() { cancel(); bg.Wait() })

	createResp := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", client.RawAPIKey, "retry-1", map[string]any{
		"amount":           5000,
		"currency":         "ETB",
		"client_reference": "ORDER-RETRY",
		"callback_url":     flakyServer.URL + "/hooks",
	})
	var created struct{ PaymentID string `json:"payment_id"` }
	_ = json.Unmarshal(createResp.Body.Bytes(), &created)

	waitUntil(t, 10*time.Second, func() bool {
		delResp := doJSONRequest(t, router, http.MethodGet, "/api/v1/payments/"+created.PaymentID+"/webhook-deliveries", client.RawAPIKey, "", nil)
		if delResp.Code != http.StatusOK {
			return false
		}
		var hist webhook.DeliveryHistoryResponse
		_ = json.Unmarshal(delResp.Body.Bytes(), &hist)
		return len(hist.Events) == 1 && hist.Events[0].Status == "delivered" && len(hist.Deliveries) == 4
	}, "4 webhook delivery attempts culminating in delivered")

	delResp := doJSONRequest(t, router, http.MethodGet, "/api/v1/payments/"+created.PaymentID+"/webhook-deliveries", client.RawAPIKey, "", nil)
	var hist webhook.DeliveryHistoryResponse
	_ = json.Unmarshal(delResp.Body.Bytes(), &hist)

	// Verify distinct delivery_ids across retries, identical event_id and payload bytes, and recorded failure/timeout codes.
	seenDeliveryIDs := map[string]struct{}{}
	for idx, d := range hist.Deliveries {
		if _, dup := seenDeliveryIDs[d.DeliveryID]; dup {
			t.Fatalf("duplicate delivery_id %s on attempt %d", d.DeliveryID, d.AttemptNumber)
		}
		seenDeliveryIDs[d.DeliveryID] = struct{}{}
		if d.EventID != hist.Events[0].EventID {
			t.Fatalf("delivery %d event_id mismatch", idx+1)
		}
	}
	if hist.Deliveries[0].DeliveryStatus != "retrying" || *hist.Deliveries[0].HTTPStatusCode != 500 {
		t.Fatalf("expected attempt 1 retrying with HTTP 500, got %+v", hist.Deliveries[0])
	}
	if hist.Deliveries[2].DeliveryStatus != "retrying" || hist.Deliveries[2].HTTPStatusCode != nil {
		t.Fatalf("expected attempt 3 timeout with nil status, got %+v", hist.Deliveries[2])
	}
	if hist.Deliveries[3].DeliveryStatus != "delivered" || *hist.Deliveries[3].HTTPStatusCode != 200 {
		t.Fatalf("expected attempt 4 delivered with HTTP 200, got %+v", hist.Deliveries[3])
	}

	mu.Lock()
	for i := 1; i < len(seenBodies); i++ {
		if seenEventIDs[i] != seenEventIDs[0] {
			t.Fatalf("event_id changed across retries: %q vs %q", seenEventIDs[i], seenEventIDs[0])
		}
		if !bytes.Equal(seenBodies[i], seenBodies[0]) {
			t.Fatalf("webhook payload changed across retries")
		}
	}
	mu.Unlock()

	// Case B: Permanently failing callback server leaves payment status as succeeded!
	always500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer always500.Close()

	rPerm := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", client.RawAPIKey, "perm-fail-cb", map[string]any{
		"amount":           4200,
		"currency":         "ETB",
		"client_reference": "ORDER-CB-DOWN",
		"callback_url":     always500.URL + "/hooks",
	})
	var permCreated struct{ PaymentID string `json:"payment_id"` }
	_ = json.Unmarshal(rPerm.Body.Bytes(), &permCreated)

	waitUntil(t, 10*time.Second, func() bool {
		delResp := doJSONRequest(t, router, http.MethodGet, "/api/v1/payments/"+permCreated.PaymentID+"/webhook-deliveries", client.RawAPIKey, "", nil)
		var h webhook.DeliveryHistoryResponse
		_ = json.Unmarshal(delResp.Body.Bytes(), &h)
		return len(h.Events) == 1 && h.Events[0].Status == "failed" && len(h.Deliveries) == 4
	}, "exhausted webhook retries mark event failed")

	payResp := doJSONRequest(t, router, http.MethodGet, "/api/v1/payments/"+permCreated.PaymentID, client.RawAPIKey, "", nil)
	var finalPay payment.Payment
	_ = json.Unmarshal(payResp.Body.Bytes(), &finalPay)
	if finalPay.Status != payment.StatusSucceeded {
		t.Fatalf("payment status = %s, must remain succeeded even when callback server is down", finalPay.Status)
	}
}

func TestWorkerCrashRecoveryAndRestartResumption(t *testing.T) {
	env := setupTestEnv(t)
	client := env.seedClient(t, "Recovery Client")

	var deliveredCount atomic.Int32
	cbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deliveredCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer cbServer.Close()

	proc, _ := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
		MinDuration: 20 * time.Millisecond,
		MaxDuration: 30 * time.Millisecond,
	})
	wCfg := worker.Config{
		WorkerCount:         2,
		PollInterval:        25 * time.Millisecond,
		RecoveryInterval:    100 * time.Millisecond,
		LeaseDuration:       2 * time.Second,
		ProcessorTimeout:    1 * time.Second,
		MinExpectedDuration: 10 * time.Millisecond,
		MaxExpectedDuration: 500 * time.Millisecond,
	}
	router, svc, wPool, disp := newTestStack(t, env, proc, true, &wCfg, nil)

	// 1) Enqueue a pending payment BEFORE starting workers (simulating restart recovery of queued work).
	rPending := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", client.RawAPIKey, "restart-pending", map[string]any{
		"amount":           1100,
		"currency":         "ETB",
		"client_reference": "RESTART-1",
		"callback_url":     cbServer.URL + "/cb",
	})
	var pendingCreated struct{ PaymentID string `json:"payment_id"` }
	_ = json.Unmarshal(rPending.Body.Bytes(), &pendingCreated)

	// 2) Create a second payment and simulate a crashed worker holding an expired lease mid-processing.
	rCrashed := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", client.RawAPIKey, "crashed-lease", map[string]any{
		"amount":           2200,
		"currency":         "ETB",
		"client_reference": "CRASHED-1",
		"callback_url":     cbServer.URL + "/cb",
	})
	var crashedCreated struct{ PaymentID string `json:"payment_id"` }
	_ = json.Unmarshal(rCrashed.Body.Bytes(), &crashedCreated)

	// Claim and backdate the lease to simulate worker death mid-charge.
	ctxBg := context.Background()
	_, err := env.pool.Exec(ctxBg, `
		UPDATE payments
		SET status = 'processing',
		    processing_started_at = NOW() - INTERVAL '60 seconds'
		WHERE id = $1
	`, crashedCreated.PaymentID)
	if err != nil {
		t.Fatalf("simulate processing payment: %v", err)
	}
	_, err = env.pool.Exec(ctxBg, `
		UPDATE payment_jobs
		SET status = 'processing',
		    attempt_count = 1,
		    worker_id = 'dead-worker-99',
		    locked_until = NOW() - INTERVAL '30 seconds'
		WHERE payment_id = $1
	`, crashedCreated.PaymentID)
	if err != nil {
		t.Fatalf("simulate expired job lease: %v", err)
	}

	// Start worker pool and dispatcher (simulating service restart).
	ctx, cancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { defer bg.Done(); wPool.Run(ctx) }()
	go func() { defer bg.Done(); disp.Run(ctx) }()
	t.Cleanup(func() { cancel(); bg.Wait() })

	waitUntil(t, 5*time.Second, func() bool {
		pPending, e1 := svc.GetPayment(ctxBg, client.Client.ID, pendingCreated.PaymentID)
		pCrashed, e2 := svc.GetPayment(ctxBg, client.Client.ID, crashedCreated.PaymentID)
		return e1 == nil && e2 == nil &&
			pPending.Status == payment.StatusSucceeded &&
			pCrashed.Status == payment.StatusUnknown &&
			deliveredCount.Load() == 1
	}, "recovery of expired lease to unknown and completion of pending payment")
}

func TestConcurrentPaymentRequestsAndWorkers(t *testing.T) {
	env := setupTestEnv(t)
	client := env.seedClient(t, "Concurrency Client")

	var mu sync.Mutex
	deliveredPaymentIDs := make(map[string]int)
	cbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Data struct {
				PaymentID string `json:"payment_id"`
			} `json:"data"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &payload)
		mu.Lock()
		deliveredPaymentIDs[payload.Data.PaymentID]++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer cbServer.Close()

	proc, _ := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
		MinDuration: 25 * time.Millisecond,
		MaxDuration: 45 * time.Millisecond,
	})
	wCfg := worker.Config{
		WorkerCount:         4,
		PollInterval:        15 * time.Millisecond,
		RecoveryInterval:    200 * time.Millisecond,
		LeaseDuration:       5 * time.Second,
		ProcessorTimeout:    5 * time.Second,
		MinExpectedDuration: 10 * time.Millisecond,
		MaxExpectedDuration: 500 * time.Millisecond,
	}
	router, _, wPool, disp := newTestStack(t, env, proc, true, &wCfg, nil)

	ctx, cancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { defer bg.Done(); wPool.Run(ctx) }()
	go func() { defer bg.Done(); disp.Run(ctx) }()
	t.Cleanup(func() { cancel(); bg.Wait() })

	// Launch 5 concurrent identical requests sharing one Idempotency-Key + 7 distinct requests = 8 unique payments.
	const sharedCount = 5
	const uniqueCount = 7
	sharedIDs := make([]string, sharedCount)
	uniqueIDs := make([]string, uniqueCount)

	var wg sync.WaitGroup
	for i := 0; i < sharedCount; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rr := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", client.RawAPIKey, "shared-idem-key", map[string]any{
				"amount":           9900,
				"currency":         "ETB",
				"client_reference": "SHARED-ORDER",
				"callback_url":     cbServer.URL + "/cb",
			})
			if rr.Code != http.StatusAccepted {
				t.Errorf("concurrent shared request %d returned %d: %s", idx, rr.Code, rr.Body.String())
				return
			}
			var out struct{ PaymentID string `json:"payment_id"` }
			_ = json.Unmarshal(rr.Body.Bytes(), &out)
			sharedIDs[idx] = out.PaymentID
		}(i)
	}
	for i := 0; i < uniqueCount; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rr := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", client.RawAPIKey, fmt.Sprintf("uniq-idem-%d", idx), map[string]any{
				"amount":           1000 + int64(idx)*100,
				"currency":         "ETB",
				"client_reference": fmt.Sprintf("UNIQ-ORDER-%d", idx),
				"callback_url":     cbServer.URL + "/cb",
			})
			if rr.Code != http.StatusAccepted {
				t.Errorf("concurrent unique request %d returned %d: %s", idx, rr.Code, rr.Body.String())
				return
			}
			var out struct{ PaymentID string `json:"payment_id"` }
			_ = json.Unmarshal(rr.Body.Bytes(), &out)
			uniqueIDs[idx] = out.PaymentID
		}(i)
	}
	wg.Wait()

	for i := 1; i < sharedCount; i++ {
		if sharedIDs[i] == "" || sharedIDs[i] != sharedIDs[0] {
			t.Fatalf("shared idempotency race produced mismatched payment IDs: %v", sharedIDs)
		}
	}

	waitUntil(t, 10*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(deliveredPaymentIDs) == 1+uniqueCount
	}, "all 8 unique concurrent payments processed and delivered")

	mu.Lock()
	for pid, cnt := range deliveredPaymentIDs {
		if cnt != 1 {
			t.Errorf("payment %s delivered %d times, want 1", pid, cnt)
		}
	}
	mu.Unlock()
}

func TestWebhookLeaseRecoveryAndDuplicateDelivery(t *testing.T) {
	env := setupTestEnv(t)
	client := env.seedClient(t, "Webhook Recovery Client")

	var mu sync.Mutex
	var deliveries []string
	var processedEvents = make(map[string]int)

	// Simulate an idempotent webhook receiver that receives a duplicate delivery
	// (attempt 1 processed locally, server returns 500 after processing, attempt 2 arrives with same event_id).
	var callNum atomic.Int32
	cbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		eventID := r.Header.Get(webhook.HeaderWebhookID)
		n := callNum.Add(1)
		mu.Lock()
		deliveries = append(deliveries, eventID)
		processedEvents[eventID]++
		mu.Unlock()
		if n == 1 {
			// Receiver processed event, then failed to respond 200 before crashing -> triggers retry (duplicate delivery).
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer cbServer.Close()

	proc, _ := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
		MinDuration: 15 * time.Millisecond,
		MaxDuration: 25 * time.Millisecond,
	})
	dCfg := webhook.DispatcherConfig{
		WorkerCount:       1,
		PollInterval:      20 * time.Millisecond,
		RecoveryInterval:  100 * time.Millisecond,
		LeaseDuration:     3 * time.Second,
		HTTPTimeout:       500 * time.Millisecond,
		MaxAttempts:       4,
		BaseBackoff:       20 * time.Millisecond,
		MaxBackoff:        50 * time.Millisecond,
		AllowInsecureHTTP: true,
		AllowPrivateIPs:   true,
	}
	wCfg := worker.Config{
		WorkerCount:         1,
		PollInterval:        20 * time.Millisecond,
		RecoveryInterval:    100 * time.Millisecond,
		LeaseDuration:       3 * time.Second,
		ProcessorTimeout:    2 * time.Second,
		MinExpectedDuration: 10 * time.Millisecond,
		MaxExpectedDuration: 500 * time.Millisecond,
	}
	router, _, wPool, disp := newTestStack(t, env, proc, true, &wCfg, &dCfg)

	ctx, cancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	bg.Add(1)
	go func() { defer bg.Done(); wPool.Run(ctx) }()

	createResp := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", client.RawAPIKey, "dup-wh-1", map[string]any{
		"amount":           7500,
		"currency":         "ETB",
		"client_reference": "ORDER-DUP-WH",
		"callback_url":     cbServer.URL + "/cb",
	})
	var created struct{ PaymentID string `json:"payment_id"` }
	_ = json.Unmarshal(createResp.Body.Bytes(), &created)

	// Wait for outbox event creation before starting dispatcher.
	waitUntil(t, 3*time.Second, func() bool {
		var cnt int
		_ = env.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM webhook_events WHERE payment_id = $1`, created.PaymentID).Scan(&cnt)
		return cnt == 1
	}, "outbox event created")

	// Simulate an expired dispatcher lease from a previous crashed dispatcher instance.
	_, err := env.pool.Exec(context.Background(), `
		UPDATE webhook_events
		SET attempt_count = 1,
		    worker_id = 'dead-dispatcher-1',
		    locked_until = NOW() - INTERVAL '30 seconds'
		WHERE payment_id = $1
	`, created.PaymentID)
	if err != nil {
		t.Fatalf("simulate expired webhook lease: %v", err)
	}

	// Start dispatcher now -> recovers expired lease and handles duplicate delivery cleanly.
	bg.Add(1)
	go func() { defer bg.Done(); disp.Run(ctx) }()
	t.Cleanup(func() { cancel(); bg.Wait() })

	waitUntil(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(deliveries) == 2
	}, "webhook recovered and retried once")

	waitUntil(t, 5*time.Second, func() bool {
		delResp := doJSONRequest(t, router, http.MethodGet, "/api/v1/payments/"+created.PaymentID+"/webhook-deliveries", client.RawAPIKey, "", nil)
		var hist webhook.DeliveryHistoryResponse
		_ = json.Unmarshal(delResp.Body.Bytes(), &hist)
		return len(hist.Events) == 1 && hist.Events[0].Status == "delivered" && len(hist.Deliveries) == 2
	}, "delivered status persisted after duplicate delivery")

	mu.Lock()
	defer mu.Unlock()
	if deliveries[0] != deliveries[1] {
		t.Fatalf("expected identical event_id across duplicate delivery, got %v", deliveries)
	}
	if processedEvents[deliveries[0]] != 2 {
		t.Fatalf("expected 2 deliveries for event_id %s, got %d", deliveries[0], processedEvents[deliveries[0]])
	}
}

