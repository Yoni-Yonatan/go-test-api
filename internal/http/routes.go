package httpapi

import (
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-service/internal/http/handlers"
	"payment-service/internal/http/middleware"
	"payment-service/internal/metrics"
	"payment-service/internal/payment"
	"payment-service/internal/webhook"
)

// RouterOptions configures optional metrics, rate limiting, and request size controls.
type RouterOptions struct {
	MaxPaymentBodyBytes int64
	RateLimiter         *middleware.RateLimiter
	Metrics             *metrics.Registry
	MetricsEnabled      bool
	MetricsBearerToken  string
	Pool                *pgxpool.Pool
}

// NewRouter wires all HTTP endpoints and middleware onto Go's standard ServeMux.
func NewRouter(
	logger *slog.Logger,
	paymentRepo payment.Repository,
	paymentService *payment.Service,
	webhookRepo webhook.Repository,
	dbPinger handlers.DBPinger,
) http.Handler {
	return NewRouterWithOptions(logger, paymentRepo, paymentService, webhookRepo, dbPinger, RouterOptions{})
}

// NewRouterWithOptions wires hardened rate limiting, metrics, and request limits onto ServeMux.
func NewRouterWithOptions(
	logger *slog.Logger,
	paymentRepo payment.Repository,
	paymentService *payment.Service,
	webhookRepo webhook.Repository,
	dbPinger handlers.DBPinger,
	opts RouterOptions,
) http.Handler {
	mux := http.NewServeMux()

	healthH := handlers.NewHealthHandler(dbPinger)
	paymentH := handlers.NewPaymentHandlerWithLimit(paymentService, webhookRepo, opts.MaxPaymentBodyBytes)
	authMW := middleware.AuthenticateClient(paymentRepo)

	mux.HandleFunc("GET /health", healthH.Health)
	mux.HandleFunc("GET /ready", healthH.Ready)

	if opts.MetricsEnabled && opts.Metrics != nil {
		mux.Handle("GET /metrics", opts.Metrics.Handler(opts.Pool, opts.MetricsBearerToken))
	}

	protect := func(h http.Handler) http.Handler {
		wrapped := h
		if opts.RateLimiter != nil {
			wrapped = opts.RateLimiter.LimitClient(wrapped)
		}
		wrapped = authMW(wrapped)
		if opts.RateLimiter != nil {
			wrapped = opts.RateLimiter.LimitUnauthenticated(wrapped)
		}
		return wrapped
	}

	mux.Handle("POST /api/v1/payments", protect(http.HandlerFunc(paymentH.CreatePayment)))
	mux.Handle("GET /api/v1/payments/{payment_id}", protect(http.HandlerFunc(paymentH.GetPayment)))
	mux.Handle("GET /api/v1/payments/{payment_id}/timeline", protect(http.HandlerFunc(paymentH.GetPaymentTimeline)))
	mux.Handle("GET /api/v1/payments/{payment_id}/webhook-deliveries", protect(http.HandlerFunc(paymentH.GetWebhookDeliveries)))

	return middleware.RequestContext(logger, opts.Metrics)(mux)
}
