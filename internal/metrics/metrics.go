package metrics

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

var latencyBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 4, 5, 10}

// Registry collects low-cardinality application metrics using atomic counters and histograms.
type Registry struct {
	mu           sync.RWMutex
	httpRequests map[httpReqKey]*atomic.Int64
	httpDurations *histogramSet

	rateLimitRejections map[string]*atomic.Int64

	paymentsCreated         map[string]*atomic.Int64
	paymentsCompleted       map[string]*atomic.Int64
	paymentReconciliations  map[string]*atomic.Int64
	paymentProcDuration     *histogram
	paymentQueueWait        *histogram
	paymentWorkersActive    atomic.Int64
	paymentExpiredLeases    atomic.Int64
	paymentWorkerErrors     atomic.Int64

	webhookEventsCreated      map[string]*atomic.Int64
	webhookDeliveriesAttempted atomic.Int64
	webhookDeliveriesSucceeded atomic.Int64
	webhookDeliveriesFailed    atomic.Int64
	webhookRetries             atomic.Int64
	webhookDeliveryDuration   *histogram
}

type httpReqKey struct {
	Method      string
	Route       string
	StatusClass string
}

// NewRegistry constructs an initialized metrics Registry.
func NewRegistry() *Registry {
	return &Registry{
		httpRequests:         make(map[httpReqKey]*atomic.Int64),
		httpDurations:        newHistogramSet(),
		rateLimitRejections:  make(map[string]*atomic.Int64),
		paymentsCreated:      make(map[string]*atomic.Int64),
		paymentsCompleted:    make(map[string]*atomic.Int64),
		paymentReconciliations: make(map[string]*atomic.Int64),
		paymentProcDuration:  newHistogram(),
		paymentQueueWait:     newHistogram(),
		webhookEventsCreated: make(map[string]*atomic.Int64),
		webhookDeliveryDuration: newHistogram(),
	}
}

func (r *Registry) ObserveHTTPRequest(method, route string, status int, dur time.Duration) {
	if r == nil {
		return
	}
	sc := fmt.Sprintf("%dxx", status/100)
	if status < 100 {
		sc = "other"
	}
	key := httpReqKey{Method: method, Route: route, StatusClass: sc}
	getOrCreateCounter(&r.mu, r.httpRequests, key).Add(1)
	r.httpDurations.Observe(route, dur.Seconds())
}

func (r *Registry) IncRateLimitRejection(scope string) {
	if r == nil {
		return
	}
	getOrCreateCounter(&r.mu, r.rateLimitRejections, scope).Add(1)
}

func (r *Registry) IncPaymentCreated(result string) {
	if r == nil {
		return
	}
	getOrCreateCounter(&r.mu, r.paymentsCreated, result).Add(1)
}

func (r *Registry) ObservePaymentCompleted(outcome string, procDur, queueWait time.Duration) {
	if r == nil {
		return
	}
	getOrCreateCounter(&r.mu, r.paymentsCompleted, outcome).Add(1)
	r.paymentProcDuration.Observe(procDur.Seconds())
	if queueWait >= 0 {
		r.paymentQueueWait.Observe(queueWait.Seconds())
	}
}

func (r *Registry) IncPaymentReconciliation(outcome string) {
	if r == nil {
		return
	}
	getOrCreateCounter(&r.mu, r.paymentReconciliations, outcome).Add(1)
}

func (r *Registry) AddActivePaymentWorker(delta int64) {
	if r == nil {
		return
	}
	r.paymentWorkersActive.Add(delta)
}

func (r *Registry) AddExpiredPaymentLeases(n int64) {
	if r == nil || n <= 0 {
		return
	}
	r.paymentExpiredLeases.Add(n)
}

func (r *Registry) IncPaymentWorkerError() {
	if r == nil {
		return
	}
	r.paymentWorkerErrors.Add(1)
}

func (r *Registry) IncWebhookEventCreated(eventType string) {
	if r == nil {
		return
	}
	getOrCreateCounter(&r.mu, r.webhookEventsCreated, eventType).Add(1)
}

func (r *Registry) ObserveWebhookAttempt(outcome string, retried bool, dur time.Duration) {
	if r == nil {
		return
	}
	r.webhookDeliveriesAttempted.Add(1)
	r.webhookDeliveryDuration.Observe(dur.Seconds())
	switch outcome {
	case "delivered":
		r.webhookDeliveriesSucceeded.Add(1)
	case "failed":
		r.webhookDeliveriesFailed.Add(1)
	}
	if retried {
		r.webhookRetries.Add(1)
	}
}

type queueSnapshot struct {
	PendingJobs    int64
	ProcessingJobs int64
	WebhookBacklog int64
}

func queryQueueSnapshot(ctx context.Context, pool *pgxpool.Pool) (queueSnapshot, error) {
	var snap queueSnapshot
	if pool == nil {
		return snap, nil
	}
	qCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	err := pool.QueryRow(qCtx, `
		SELECT
			(SELECT COUNT(*) FROM payment_jobs WHERE status = 'pending'),
			(SELECT COUNT(*) FROM payment_jobs WHERE status = 'processing'),
			(SELECT COUNT(*) FROM webhook_events WHERE status IN ('pending', 'retrying'))
	`).Scan(&snap.PendingJobs, &snap.ProcessingJobs, &snap.WebhookBacklog)
	return snap, err
}

// Handler returns an HTTP handler emitting Prometheus text exposition metrics.
func (r *Registry) Handler(pool *pgxpool.Pool, bearerToken string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if bearerToken != "" {
			auth := strings.TrimSpace(req.Header.Get("Authorization"))
			const prefix = "Bearer "
			if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) ||
				subtle.ConstantTimeCompare([]byte(strings.TrimSpace(auth[len(prefix):])), []byte(bearerToken)) != 1 {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"invalid metrics token"}}` + "\n"))
				return
			}
		}

		snap, snapErr := queryQueueSnapshot(req.Context(), pool)

		var b strings.Builder
		b.WriteString("# HELP payment_service_http_requests_total Total HTTP requests by method, route, and status class.\n")
		b.WriteString("# TYPE payment_service_http_requests_total counter\n")
		r.mu.RLock()
		httpKeys := make([]httpReqKey, 0, len(r.httpRequests))
		for k := range r.httpRequests {
			httpKeys = append(httpKeys, k)
		}
		sort.Slice(httpKeys, func(i, j int) bool {
			if httpKeys[i].Route != httpKeys[j].Route {
				return httpKeys[i].Route < httpKeys[j].Route
			}
			if httpKeys[i].Method != httpKeys[j].Method {
				return httpKeys[i].Method < httpKeys[j].Method
			}
			return httpKeys[i].StatusClass < httpKeys[j].StatusClass
		})
		for _, k := range httpKeys {
			v := r.httpRequests[k].Load()
			fmt.Fprintf(&b, "payment_service_http_requests_total{method=%q,route=%q,status_class=%q} %d\n", k.Method, k.Route, k.StatusClass, v)
		}
		r.mu.RUnlock()

		b.WriteString("# HELP payment_service_http_request_duration_seconds HTTP request duration in seconds.\n")
		b.WriteString("# TYPE payment_service_http_request_duration_seconds histogram\n")
		r.httpDurations.WritePrometheus(&b, "payment_service_http_request_duration_seconds", "route")

		writeStringCounterMap(&b, &r.mu, r.rateLimitRejections, "payment_service_http_rate_limit_rejections_total", "Rate limit rejections by scope.", "scope")
		writeStringCounterMap(&b, &r.mu, r.paymentsCreated, "payment_service_payments_created_total", "Payment creation attempts by result.", "result")
		writeStringCounterMap(&b, &r.mu, r.paymentsCompleted, "payment_service_payments_completed_total", "Processed payments by outcome.", "outcome")
		writeStringCounterMap(&b, &r.mu, r.paymentReconciliations, "payment_service_payment_reconciliations_total", "Reconciled unknown payments by outcome.", "outcome")

		b.WriteString("# HELP payment_service_payment_processing_duration_seconds Payment processor execution duration in seconds.\n")
		b.WriteString("# TYPE payment_service_payment_processing_duration_seconds histogram\n")
		r.paymentProcDuration.WritePrometheus(&b, "payment_service_payment_processing_duration_seconds", "")

		b.WriteString("# HELP payment_service_payment_queue_wait_seconds Time waiting in queue before worker processing.\n")
		b.WriteString("# TYPE payment_service_payment_queue_wait_seconds histogram\n")
		r.paymentQueueWait.WritePrometheus(&b, "payment_service_payment_queue_wait_seconds", "")

		fmt.Fprintf(&b, "# HELP payment_service_payment_workers_active Currently executing payment worker goroutines.\n# TYPE payment_service_payment_workers_active gauge\npayment_service_payment_workers_active %d\n", r.paymentWorkersActive.Load())
		fmt.Fprintf(&b, "# HELP payment_service_payment_expired_leases_total Total recovered expired payment job leases.\n# TYPE payment_service_payment_expired_leases_total counter\npayment_service_payment_expired_leases_total %d\n", r.paymentExpiredLeases.Load())
		fmt.Fprintf(&b, "# HELP payment_service_payment_worker_errors_total Total payment worker iteration errors.\n# TYPE payment_service_payment_worker_errors_total counter\npayment_service_payment_worker_errors_total %d\n", r.paymentWorkerErrors.Load())

		writeStringCounterMap(&b, &r.mu, r.webhookEventsCreated, "payment_service_webhook_events_created_total", "Outbox webhook events created by event type.", "event_type")
		fmt.Fprintf(&b, "# HELP payment_service_webhook_deliveries_attempted_total Total outbound webhook delivery attempts.\n# TYPE payment_service_webhook_deliveries_attempted_total counter\npayment_service_webhook_deliveries_attempted_total %d\n", r.webhookDeliveriesAttempted.Load())
		fmt.Fprintf(&b, "# HELP payment_service_webhook_deliveries_succeeded_total Total successful webhook deliveries.\n# TYPE payment_service_webhook_deliveries_succeeded_total counter\npayment_service_webhook_deliveries_succeeded_total %d\n", r.webhookDeliveriesSucceeded.Load())
		fmt.Fprintf(&b, "# HELP payment_service_webhook_deliveries_failed_total Total permanently failed webhook events.\n# TYPE payment_service_webhook_deliveries_failed_total counter\npayment_service_webhook_deliveries_failed_total %d\n", r.webhookDeliveriesFailed.Load())
		fmt.Fprintf(&b, "# HELP payment_service_webhook_retries_total Total scheduled webhook retries.\n# TYPE payment_service_webhook_retries_total counter\npayment_service_webhook_retries_total %d\n", r.webhookRetries.Load())

		b.WriteString("# HELP payment_service_webhook_delivery_duration_seconds Outbound webhook delivery HTTP round-trip duration.\n")
		b.WriteString("# TYPE payment_service_webhook_delivery_duration_seconds histogram\n")
		r.webhookDeliveryDuration.WritePrometheus(&b, "payment_service_webhook_delivery_duration_seconds", "")

		if snapErr == nil {
			fmt.Fprintf(&b, "# HELP payment_service_payment_jobs_pending Pending payment jobs waiting in PostgreSQL.\n# TYPE payment_service_payment_jobs_pending gauge\npayment_service_payment_jobs_pending %d\n", snap.PendingJobs)
			fmt.Fprintf(&b, "# HELP payment_service_payment_jobs_processing Currently leased payment jobs in PostgreSQL.\n# TYPE payment_service_payment_jobs_processing gauge\npayment_service_payment_jobs_processing %d\n", snap.ProcessingJobs)
			fmt.Fprintf(&b, "# HELP payment_service_webhook_events_backlog Pending or retrying webhook events in PostgreSQL.\n# TYPE payment_service_webhook_events_backlog gauge\npayment_service_webhook_events_backlog %d\n", snap.WebhookBacklog)
		}

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(b.String()))
	})
}

func getOrCreateCounter[K comparable](mu *sync.RWMutex, m map[K]*atomic.Int64, key K) *atomic.Int64 {
	mu.RLock()
	ptr, ok := m[key]
	mu.RUnlock()
	if ok {
		return ptr
	}
	mu.Lock()
	defer mu.Unlock()
	if ptr, ok = m[key]; ok {
		return ptr
	}
	ptr = &atomic.Int64{}
	m[key] = ptr
	return ptr
}

func writeStringCounterMap(b *strings.Builder, mu *sync.RWMutex, m map[string]*atomic.Int64, name, help, labelName string) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s counter\n", name, help, name)
	mu.RLock()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(b, "%s{%s=%q} %d\n", name, labelName, k, m[k].Load())
	}
	mu.RUnlock()
}

type histogram struct {
	mu      sync.Mutex
	buckets []uint64
	count   uint64
	sum     float64
}

func newHistogram() *histogram {
	return &histogram{buckets: make([]uint64, len(latencyBuckets))}
}

func (h *histogram) Observe(val float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.count++
	h.sum += val
	for i, bound := range latencyBuckets {
		if val <= bound {
			h.buckets[i]++
		}
	}
}

func (h *histogram) WritePrometheus(b *strings.Builder, name, labelKV string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	prefix := ""
	if labelKV != "" {
		prefix = labelKV + ","
	}
	for i, bound := range latencyBuckets {
		fmt.Fprintf(b, "%s_bucket{%sle=\"%g\"} %d\n", name, prefix, bound, h.buckets[i])
	}
	fmt.Fprintf(b, "%s_bucket{%sle=\"+Inf\"} %d\n", name, prefix, h.count)
	if labelKV != "" {
		fmt.Fprintf(b, "%s_sum{%s} %g\n", name, labelKV, h.sum)
		fmt.Fprintf(b, "%s_count{%s} %d\n", name, labelKV, h.count)
	} else {
		fmt.Fprintf(b, "%s_sum %g\n", name, h.sum)
		fmt.Fprintf(b, "%s_count %d\n", name, h.count)
	}
}

type histogramSet struct {
	mu   sync.RWMutex
	sets map[string]*histogram
}

func newHistogramSet() *histogramSet {
	return &histogramSet{sets: make(map[string]*histogram)}
}

func (hs *histogramSet) Observe(label string, val float64) {
	hs.mu.RLock()
	h, ok := hs.sets[label]
	hs.mu.RUnlock()
	if !ok {
		hs.mu.Lock()
		if h, ok = hs.sets[label]; !ok {
			h = newHistogram()
			hs.sets[label] = h
		}
		hs.mu.Unlock()
	}
	h.Observe(val)
}

func (hs *histogramSet) WritePrometheus(b *strings.Builder, name, labelKey string) {
	hs.mu.RLock()
	labels := make([]string, 0, len(hs.sets))
	for l := range hs.sets {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	for _, l := range labels {
		hs.sets[l].WritePrometheus(b, name, fmt.Sprintf("%s=%q", labelKey, l))
	}
	hs.mu.RUnlock()
}
