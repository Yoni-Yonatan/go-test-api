package routes

import (
	"log/slog"
	"net/http"

	"server/auth"
	"server/handlers"
	"server/store"
	"server/webhook"
)

func SetupRoutes(paymentHandler *handlers.PaymentHandler, authMiddleware func(http.Handler) http.Handler) http.Handler {
	mux := http.NewServeMux()

	// Health & readiness (public)
	mux.HandleFunc("GET /health", paymentHandler.Health)
	mux.HandleFunc("GET /ready", paymentHandler.Ready)

	// Protected payment endpoints
	protected := http.NewServeMux()
	protected.HandleFunc("POST /api/v1/payments", paymentHandler.CreatePayment)
	protected.HandleFunc("GET /api/v1/payments/{payment_id}", paymentHandler.GetPayment)

	mux.Handle("/api/v1/", authMiddleware(protected))

	return mux
}

func NewRouter(store *store.MemoryStore, webhookDispatcher *webhook.Dispatcher, merchantStore *auth.MerchantStore, logger *slog.Logger) http.Handler {
	paymentHandler := handlers.NewPaymentHandler(store, webhookDispatcher, logger)
	authMiddleware := auth.AuthMiddleware(merchantStore, logger)
	return SetupRoutes(paymentHandler, authMiddleware)
}