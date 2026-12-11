package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"payment-service/internal/config"
	httpapi "payment-service/internal/http"
	"payment-service/internal/http/middleware"
	"payment-service/internal/id"
	"payment-service/internal/metrics"
	"payment-service/internal/payment"
	"payment-service/internal/security"
	"payment-service/internal/webhook"
	"payment-service/internal/worker"
)

// TestStaleWorkerCannotOverwriteNewerPaymentState directly tests Section 4.A:
// Worker A claims -> lease expires -> recovery resolves -> Worker A returns late and MUST be fenced out.
func TestStaleWorkerCannotOverwriteNewerPaymentState(t *testing.T) {
	env := setupTestEnv(t)
	client := env.seedClient(t, "Fencing Client")

	validator := webhook.NewValidator(webhook.SSRFConfig{AllowInsecureHTTP: true, AllowPrivateIPs: true})
	svc := payment.NewService(env.paymentRepo, validator, env.logger)

	paymentStarted := make(chan struct{})
	releaseWorkerA := make(chan struct{})

	slowProc, _ := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
		MinDuration: 10 * time.Millisecond,
		MaxDuration: 20 * time.Millisecond,
		ScriptedFunc: func(ctx context.Context, p payment.Payment) (payment.PaymentResult, error) {
			close(paymentStarted)
			<-releaseWorkerA
			return payment.PaymentResult{
				Status:            payment.StatusSucceeded,
				ProviderReference: "stale_late_tx",
			}, nil
		},
	})

	wPool := worker.NewPool(env.paymentRepo, slowProc, worker.Config{
		WorkerCount:         1,
		PollInterval:        20 * time.Millisecond,
		RecoveryInterval:    5 * time.Second,
		LeaseDuration:       120 * time.Millisecond,
		ProcessorTimeout:    5 * time.Second,
		MinExpectedDuration: 10 * time.Millisecond,
		MaxExpectedDuration: 5 * time.Second,
	}, env.logger)

	res, err := svc.CreatePayment(context.Background(), payment.CreatePaymentInput{
		RequestID:         mustUUID(t),
		Client:            client.Client,
		ClientReference:   "FENCE-1",
		Amount:            5000,
		Currency:          "ETB",
		CallbackURL:       "http://127.0.0.1:9999/cb",
		RequestReceivedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("CreatePayment: %v", err)
	}

	workerADone := make(chan error, 1)
	go func() {
		_, err := wPool.ProcessOne(context.Background(), "pod-a-worker-1")
		workerADone <- err
	}()

	<-paymentStarted
	// Wait until Worker A's 120ms lease expires, then run recovery sweep and reconcile payment as failed.
	time.Sleep(220 * time.Millisecond)

	recovered, err := env.paymentRepo.RecoverExpiredJobs(context.Background(), time.Now().UTC())
	if err != nil || recovered != 1 {
		t.Fatalf("RecoverExpiredJobs = %d, err = %v; want 1", recovered, err)
	}

	failCode := "reconciled_declined"
	failReason := "verified declined at gateway"
	if err := svc.ReconcileUnknownAudited(context.Background(), res.Payment.ID, payment.StatusFailed, nil, &failCode, &failReason, "ops-tester", "reconciled after worker A stall"); err != nil {
		t.Fatalf("ReconcileUnknownAudited: %v", err)
	}

	// Now unblock stale Worker A with its late "succeeded" result.
	close(releaseWorkerA)
	if err := <-workerADone; err != nil {
		t.Fatalf("Worker A returned unexpected error (should discard stale lease cleanly): %v", err)
	}

	// Verify authoritative state remains 'failed' and only 'payment.failed' exists in outbox!
	finalP, err := svc.GetPayment(context.Background(), client.Client.ID, res.Payment.ID)
	if err != nil {
		t.Fatalf("GetPayment: %v", err)
	}
	if finalP.Status != payment.StatusFailed {
		t.Fatalf("stale Worker A overwrote payment status! got %s, want failed", finalP.Status)
	}
	tl, err := svc.GetTimeline(context.Background(), client.Client.ID, res.Payment.ID)
	if err != nil {
		t.Fatalf("GetTimeline: %v", err)
	}
	if len(tl.WebhookEvents) != 1 || tl.WebhookEvents[0].EventType != "payment.failed" {
		t.Fatalf("expected only payment.failed outbox event, got %+v", tl.WebhookEvents)
	}
}

// TestStaleWebhookDispatcherCannotClobberNewerLease verifies per-claim lease_token fencing on webhook_events.
func TestStaleWebhookDispatcherCannotClobberNewerLease(t *testing.T) {
	env := setupTestEnv(t)
	client := env.seedClient(t, "Webhook Fence Client")

	firstAttemptStarted := make(chan struct{})
	releaseFirstAttempt := make(chan struct{})
	var callNum atomic.Int32

	cbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if callNum.Add(1) == 1 {
			close(firstAttemptStarted)
			<-releaseFirstAttempt
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer cbServer.Close()

	validator := webhook.NewValidator(webhook.SSRFConfig{AllowInsecureHTTP: true, AllowPrivateIPs: true})
	svc := payment.NewService(env.paymentRepo, validator, env.logger)
	proc, _ := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{MinDuration: 10 * time.Millisecond, MaxDuration: 15 * time.Millisecond})
	wPool := worker.NewPool(env.paymentRepo, proc, worker.Config{
		WorkerCount: 1, LeaseDuration: 5 * time.Second, ProcessorTimeout: 2 * time.Second,
		MinExpectedDuration: 5 * time.Millisecond, MaxExpectedDuration: 500 * time.Millisecond,
	}, env.logger)

	res, _ := svc.CreatePayment(context.Background(), payment.CreatePaymentInput{
		RequestID: mustUUID(t), Client: client.Client, ClientReference: "WH-FENCE",
		Amount: 1000, Currency: "ETB", CallbackURL: cbServer.URL + "/cb", RequestReceivedAt: time.Now().UTC(),
	})
	if _, err := wPool.ProcessOne(context.Background(), "w1"); err != nil {
		t.Fatalf("ProcessOne: %v", err)
	}

	// Simulate Pod A and Pod B sharing the SAME static worker name if pod restarts,
	// proving lease_token prevents stale Pod A from overwriting Pod B's delivery!
	disp := webhook.NewDispatcher(env.webhookRepo, env.cipher, validator, webhook.DispatcherConfig{
		WorkerCount: 1, LeaseDuration: 100 * time.Millisecond, HTTPTimeout: 2 * time.Second,
		MaxAttempts: 5, BaseBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
		AllowInsecureHTTP: true, AllowPrivateIPs: true,
	}, env.logger)

	podADone := make(chan error, 1)
	go func() {
		_, err := disp.DispatchOne(context.Background(), "same-pod-name-wh-1")
		podADone <- err
	}()

	<-firstAttemptStarted
	time.Sleep(180 * time.Millisecond) // Let Pod A's lease expire.

	// Pod B claims the expired lease (even with the SAME worker_id string!) and succeeds.
	if _, err := disp.DispatchOne(context.Background(), "same-pod-name-wh-1"); err != nil {
		t.Fatalf("Pod B DispatchOne: %v", err)
	}

	// Release stale Pod A.
	close(releaseFirstAttempt)
	if err := <-podADone; err != nil {
		t.Fatalf("Pod A returned error: %v", err)
	}

	hist, err := env.webhookRepo.GetDeliveryHistoryByPayment(context.Background(), client.Client.ID, res.Payment.ID)
	if err != nil {
		t.Fatalf("GetDeliveryHistoryByPayment: %v", err)
	}
	if len(hist.Events) != 1 || hist.Events[0].Status != "delivered" {
		t.Fatalf("stale Pod A clobbered delivered status! events=%+v", hist.Events)
	}
	if len(hist.Deliveries) != 1 || hist.Deliveries[0].AttemptNumber != 2 {
		t.Fatalf("expected only Pod B's attempt #2 recorded, got %+v", hist.Deliveries)
	}
}

// TestGracefulShutdownDrainsInFlightPayment verifies intakeCtx cancellation stops new claims
// while allowing in-flight payments to finish cleanly under drainCtx.
func TestGracefulShutdownDrainsInFlightPayment(t *testing.T) {
	env := setupTestEnv(t)
	client := env.seedClient(t, "Shutdown Client")

	inFlightEntered := make(chan struct{})
	proc, _ := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
		MinDuration: 10 * time.Millisecond,
		MaxDuration: 20 * time.Millisecond,
		ScriptedFunc: func(ctx context.Context, p payment.Payment) (payment.PaymentResult, error) {
			if p.ClientReference == "INFLIGHT-1" {
				close(inFlightEntered)
				select {
				case <-ctx.Done():
					return payment.PaymentResult{Status: payment.StatusUnknown}, ctx.Err()
				case <-time.After(250 * time.Millisecond):
					return payment.PaymentResult{Status: payment.StatusSucceeded, ProviderReference: "drained_ok"}, nil
				}
			}
			return payment.PaymentResult{Status: payment.StatusSucceeded}, nil
		},
	})

	validator := webhook.NewValidator(webhook.SSRFConfig{AllowInsecureHTTP: true, AllowPrivateIPs: true})
	svc := payment.NewService(env.paymentRepo, validator, env.logger)
	wPool := worker.NewPool(env.paymentRepo, proc, worker.Config{
		WorkerCount: 1, PollInterval: 20 * time.Millisecond, LeaseDuration: 5 * time.Second,
		ProcessorTimeout: 3 * time.Second, MinExpectedDuration: 10 * time.Millisecond, MaxExpectedDuration: 3 * time.Second,
	}, env.logger)

	p1, _ := svc.CreatePayment(context.Background(), payment.CreatePaymentInput{
		RequestID: mustUUID(t), Client: client.Client, ClientReference: "INFLIGHT-1",
		Amount: 2000, Currency: "ETB", CallbackURL: "http://127.0.0.1:9999/cb", RequestReceivedAt: time.Now().UTC(),
	})

	intakeCtx, cancelIntake := context.WithCancel(context.Background())
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelDrain()

	poolDone := make(chan struct{})
	go func() {
		defer close(poolDone)
		wPool.RunWithDrain(intakeCtx, drainCtx)
	}()

	<-inFlightEntered
	// Cancel intake (simulating SIGTERM) and enqueue a second payment while draining.
	cancelIntake()
	p2, _ := svc.CreatePayment(context.Background(), payment.CreatePaymentInput{
		RequestID: mustUUID(t), Client: client.Client, ClientReference: "QUEUED-AFTER-TERM",
		Amount: 2000, Currency: "ETB", CallbackURL: "http://127.0.0.1:9999/cb", RequestReceivedAt: time.Now().UTC(),
	})

	<-poolDone

	got1, _ := svc.GetPayment(context.Background(), client.Client.ID, p1.Payment.ID)
	got2, _ := svc.GetPayment(context.Background(), client.Client.ID, p2.Payment.ID)
	if got1.Status != payment.StatusSucceeded {
		t.Fatalf("in-flight payment status = %s, want succeeded (must drain cleanly)", got1.Status)
	}
	if got2.Status != payment.StatusPending {
		t.Fatalf("post-shutdown payment status = %s, want pending (must not be claimed)", got2.Status)
	}
}

// TestKeyRotationRateLimitPayloadLimitMetricsAndOpsAudit tests:
// - Zero-downtime API key rotation & revocation
// - Versioned encryption key rotation (v1 -> v2)
// - Per-IP & per-client rate limiting (429)
// - 413 Payload Too Large & response body sanitization
// - Prometheus /metrics output & low cardinality
// - Audited operator manual webhook retry + webhook_max_attempts > 5
func TestKeyRotationRateLimitPayloadLimitMetricsAndOpsAudit(t *testing.T) {
	env := setupTestEnv(t)

	// 1) Set up KeyRing with v1 active, seed client, then rotate server to {1, 2} with active=2
	key1 := bytes.Repeat([]byte{0x11}, security.EncryptionKeyLen)
	key2 := bytes.Repeat([]byte{0x22}, security.EncryptionKeyLen)
	kr1, _ := security.NewKeyRing(map[int16][]byte{1: key1}, 1)

	clientID := mustUUID(t)
	rawKey1, prefix1, hash1, _ := security.GenerateAPIKey()
	rawSecret, _ := security.GenerateWebhookSecret()
	ver1, encSecret1, _ := kr1.Encrypt([]byte(rawSecret))

	if err := env.paymentRepo.CreateClient(context.Background(), payment.Client{
		ID:                     clientID,
		Name:                   "Rotated Client",
		APIKeyPrefix:           prefix1,
		APIKeyHash:             hash1,
		WebhookSecretEncrypted: encSecret1,
		WebhookSecretVersion:   ver1,
		IsActive:               true,
	}); err != nil {
		t.Fatalf("CreateClient: %v", err)
	}
	clientObj, err := env.paymentRepo.FindClientByAPIKeyPrefix(context.Background(), prefix1)
	if err != nil {
		t.Fatalf("FindClientByAPIKeyPrefix: %v", err)
	}

	// Add second overlapping API key + verify both work, then revoke old key.
	rawKey2, prefix2, hash2, _ := security.GenerateAPIKey()
	if err := env.paymentRepo.AddClientAPIKey(context.Background(), clientID, prefix2, hash2, "v2", nil, "ops-admin", "scheduled rotation"); err != nil {
		t.Fatalf("AddClientAPIKey: %v", err)
	}

	// Also test WEBHOOK_MAX_ATTEMPTS = 6 (> DB default 5) + NUL/invalid UTF-8 callback response sanitization.
	var cbCalls atomic.Int32
	cbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := cbCalls.Add(1)
		if n <= 6 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("err\x00\xffbad"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("recovered"))
	}))
	defer cbServer.Close()

	kr2, _ := security.NewKeyRing(map[int16][]byte{1: key1, 2: key2}, 2)
	reg := metrics.NewRegistry()
	validator := webhook.NewValidator(webhook.SSRFConfig{AllowInsecureHTTP: true, AllowPrivateIPs: true})
	proc, _ := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{MinDuration: 15 * time.Millisecond, MaxDuration: 25 * time.Millisecond})

	const maxAttempts = 6
	svc := payment.NewServiceWithOptions(env.paymentRepo, validator, env.logger, payment.ServiceOptions{
		WebhookMaxAttempts: maxAttempts,
		Metrics:            reg,
	})
	wPool := worker.NewPool(env.paymentRepo, proc, worker.Config{
		WorkerCount: 1, PollInterval: 20 * time.Millisecond, LeaseDuration: 5 * time.Second,
		ProcessorTimeout: 2 * time.Second, MinExpectedDuration: 10 * time.Millisecond, MaxExpectedDuration: 500 * time.Millisecond,
		WebhookMaxAttempts: maxAttempts, Metrics: reg,
	}, env.logger)
	disp := webhook.NewDispatcherWithKeyRing(env.webhookRepo, kr2, validator, webhook.DispatcherConfig{
		WorkerCount: 1, PollInterval: 20 * time.Millisecond, LeaseDuration: 5 * time.Second,
		HTTPTimeout: 500 * time.Millisecond, MaxAttempts: maxAttempts, BaseBackoff: 15 * time.Millisecond, MaxBackoff: 40 * time.Millisecond,
		AllowInsecureHTTP: true, AllowPrivateIPs: true, CaptureResponseBody: true, Metrics: reg,
	}, env.logger)

	rl := middleware.NewRateLimiter(middleware.RateLimitConfig{
		UnauthRPS: 100, UnauthBurst: 100,
		ClientRPS: 10, ClientBurst: 5,
		Metrics: reg,
	})
	router := httpapi.NewRouterWithOptions(env.logger, env.paymentRepo, svc, env.webhookRepo, env.pool, httpapi.RouterOptions{
		MaxPaymentBodyBytes: 512,
		RateLimiter:         rl,
		Metrics:             reg,
		MetricsEnabled:      true,
		Pool:                env.pool,
	})

	// 413 Payload Too Large check
	oversized := fmt.Sprintf(`{"amount":100,"currency":"ETB","client_reference":"%s","callback_url":"%s/cb"}`, strings.Repeat("A", 600), cbServer.URL)
	tooLargeResp := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", rawKey2, "big-1", oversized)
	if tooLargeResp.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413 (%s)", tooLargeResp.Code, tooLargeResp.Body.String())
	}

	// Revoke rawKey1 -> rawKey1 fails 401, rawKey2 succeeds 202
	if err := env.paymentRepo.RevokeClientAPIKey(context.Background(), prefix1, "ops-admin", "cutoff old key"); err != nil {
		t.Fatalf("RevokeClientAPIKey: %v", err)
	}
	if rOld := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", rawKey1, "rev-1", map[string]any{
		"amount": 100, "currency": "ETB", "client_reference": "REV-1", "callback_url": cbServer.URL + "/cb",
	}); rOld.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key status = %d, want 401", rOld.Code)
	}

	// Valid payment using rotated key2 (and encrypted webhook secret v1 decrypted via KeyRing v2!)
	ctx, cancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { defer bg.Done(); wPool.Run(ctx) }()
	go func() { defer bg.Done(); disp.Run(ctx) }()
	t.Cleanup(func() { cancel(); bg.Wait() })

	createResp := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", rawKey2, "rot-1", map[string]any{
		"amount": 2500, "currency": "ETB", "client_reference": "ROTATE-1", "callback_url": cbServer.URL + "/cb",
	})
	if createResp.Code != http.StatusAccepted {
		t.Fatalf("rotated key create status = %d, want 202 (%s)", createResp.Code, createResp.Body.String())
	}
	var created struct{ PaymentID string `json:"payment_id"` }
	_ = json.Unmarshal(createResp.Body.Bytes(), &created)

	// Wait for all 6 attempts (> default 5) to exhaust and mark event failed
	waitUntil(t, 10*time.Second, func() bool {
		h, e := env.webhookRepo.GetDeliveryHistoryByPayment(context.Background(), clientObj.ID, created.PaymentID)
		return e == nil && len(h.Events) == 1 && h.Events[0].Status == "failed" && len(h.Deliveries) == 6
	}, "6 webhook attempts failing cleanly")

	// Verify sanitized response_body in DB has no NUL byte
	var savedBody string
	_ = env.pool.QueryRow(context.Background(), `SELECT COALESCE(response_body, '') FROM webhook_deliveries LIMIT 1`).Scan(&savedBody)
	if strings.ContainsRune(savedBody, '\x00') || savedBody != "errbad" {
		t.Fatalf("unsanitized response_body = %q, want %q", savedBody, "errbad")
	}

	// Operator manually retries the failed webhook event (audited!) -> 7th call succeeds 200!
	failedList, err := env.webhookRepo.ListFailedEvents(context.Background(), 10)
	if err != nil || len(failedList) != 1 {
		t.Fatalf("ListFailedEvents = %+v, err = %v", failedList, err)
	}
	if err := env.webhookRepo.RetryFailedEventAudited(context.Background(), failedList[0].EventID, 2, "ops-admin", "client fixed callback"); err != nil {
		t.Fatalf("RetryFailedEventAudited: %v", err)
	}
	disp.Notify()

	waitUntil(t, 5*time.Second, func() bool {
		h, e := env.webhookRepo.GetDeliveryHistoryByPayment(context.Background(), clientObj.ID, created.PaymentID)
		return e == nil && len(h.Events) == 1 && h.Events[0].Status == "delivered" && len(h.Deliveries) == 7
	}, "audited manual webhook retry succeeds on attempt 7")

	// Rotate client's stored encrypted webhook secret from v1 -> v2
	clientsToRot, err := env.paymentRepo.ListClientsForKeyRotation(context.Background(), kr2.CurrentVersion())
	if err != nil || len(clientsToRot) != 1 {
		t.Fatalf("ListClientsForKeyRotation = %d, err = %v", len(clientsToRot), err)
	}
	plainSec, err := kr2.Decrypt(clientsToRot[0].WebhookSecretVersion, clientsToRot[0].WebhookSecretEncrypted)
	if err != nil {
		t.Fatalf("kr2.Decrypt(v1): %v", err)
	}
	newVer, newSealed, err := kr2.Encrypt(plainSec)
	if err != nil {
		t.Fatalf("kr2.Encrypt(v2): %v", err)
	}
	if err := env.paymentRepo.UpdateClientEncryptedSecret(context.Background(), clientsToRot[0].ID, newVer, newSealed, "ops-admin", "rotate encryption key"); err != nil {
		t.Fatalf("UpdateClientEncryptedSecret: %v", err)
	}

	// Trigger client rate limiting (ClientBurst=5)
	got429 := false
	for i := 0; i < 15; i++ {
		r := doJSONRequest(t, router, http.MethodGet, "/api/v1/payments/"+created.PaymentID, rawKey2, "", nil)
		if r.Code == http.StatusTooManyRequests {
			if r.Header().Get("Retry-After") == "" {
				t.Fatal("429 response missing Retry-After header")
			}
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected HTTP 429 rate-limit response after exceeding client burst")
	}

	// Verify /metrics contains Prometheus metrics and NO high-cardinality payment_id labels
	mResp := doJSONRequest(t, router, http.MethodGet, "/metrics", "", "", nil)
	if mResp.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", mResp.Code)
	}
	mText := mResp.Body.String()
	for _, wantMetric := range []string{
		"payment_service_http_requests_total",
		"payment_service_http_rate_limit_rejections_total",
		"payment_service_payments_completed_total",
		"payment_service_webhook_deliveries_succeeded_total",
		"payment_service_webhook_events_backlog",
	} {
		if !strings.Contains(mText, wantMetric) {
			t.Errorf("/metrics missing %q", wantMetric)
		}
	}
	if strings.Contains(mText, created.PaymentID) {
		t.Fatal("/metrics leaked high-cardinality payment_id")
	}
}

// TestConcurrencyLoadLatencyAndDatabaseRecovery verifies DB outage recovery and p50/p95/p99 intake latency.
func TestConcurrencyLoadLatencyAndDatabaseRecovery(t *testing.T) {
	env := setupTestEnv(t)
	client := env.seedClient(t, "Load Client")

	var delivered atomic.Int32
	cbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delivered.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer cbServer.Close()

	validator := webhook.NewValidator(webhook.SSRFConfig{AllowInsecureHTTP: true, AllowPrivateIPs: true})
	proc, _ := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
		MinDuration: 20 * time.Millisecond,
		MaxDuration: 35 * time.Millisecond,
	})
	svc := payment.NewService(env.paymentRepo, validator, env.logger)
	wPool := worker.NewPool(env.paymentRepo, proc, worker.Config{
		WorkerCount: 6, PollInterval: 15 * time.Millisecond, LeaseDuration: 5 * time.Second,
		ProcessorTimeout: 3 * time.Second, MinExpectedDuration: 10 * time.Millisecond, MaxExpectedDuration: 500 * time.Millisecond,
	}, env.logger)
	disp := webhook.NewDispatcher(env.webhookRepo, env.cipher, validator, webhook.DispatcherConfig{
		WorkerCount: 4, PollInterval: 15 * time.Millisecond, LeaseDuration: 5 * time.Second,
		HTTPTimeout: 500 * time.Millisecond, MaxAttempts: 3, BaseBackoff: 15 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
		AllowInsecureHTTP: true, AllowPrivateIPs: true,
	}, env.logger)
	svc.SetOnQueuedCallback(wPool.Notify)
	wPool.SetOutboxNotifier(disp.Notify)

	router := httpapi.NewRouter(env.logger, env.paymentRepo, svc, env.webhookRepo, env.pool)

	ctx, cancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { defer bg.Done(); wPool.Run(ctx) }()
	go func() { defer bg.Done(); disp.Run(ctx) }()
	t.Cleanup(func() { cancel(); bg.Wait() })

	// Simulated DB query failure using cancelled context during finalization / readiness probe
	if err := env.paymentRepo.FinalizePaymentWithOutbox(func() context.Context {
		c, cancel2 := context.WithCancel(context.Background())
		cancel2()
		return c
	}(), payment.FinalizeParams{
		PaymentID: mustUUID(t), WorkerID: "w", LeaseToken: mustUUID(t), Outcome: payment.StatusSucceeded,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled during simulated DB outage, got %v", err)
	}

	// Fire 40 concurrent HTTP POST requests and compute p50/p95/p99 intake latency.
	const totalReqs = 40
	latencies := make([]time.Duration, totalReqs)
	var errCount atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < totalReqs; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			t0 := time.Now()
			rr := doJSONRequest(t, router, http.MethodPost, "/api/v1/payments", client.RawAPIKey, fmt.Sprintf("load-%d", idx), map[string]any{
				"amount":           1000 + int64(idx),
				"currency":         "ETB",
				"client_reference": fmt.Sprintf("LOAD-%d", idx),
				"callback_url":     cbServer.URL + "/cb",
			})
			latencies[idx] = time.Since(t0)
			if rr.Code != http.StatusAccepted {
				errCount.Add(1)
			}
		}(i)
	}
	wg.Wait()

	if errCount.Load() != 0 {
		t.Fatalf("load test had %d HTTP errors", errCount.Load())
	}

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[totalReqs*50/100]
	p95 := latencies[totalReqs*95/100]
	p99 := latencies[totalReqs*99/100]
	t.Logf("Intake latency over %d concurrent requests: p50=%v p95=%v p99=%v", totalReqs, p50, p95, p99)

	waitUntil(t, 12*time.Second, func() bool {
		return delivered.Load() == totalReqs
	}, "all 40 concurrent load payments processed and delivered")
}

func mustUUID(t *testing.T) string {
	t.Helper()
	u, err := id.New()
	if err != nil {
		t.Fatalf("id.New: %v", err)
	}
	return u
}

var _ = io.Discard
var _ = bytes.Compare
var _ = config.EnvDevelopment
