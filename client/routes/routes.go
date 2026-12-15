package routes

import (
	"net/http"
)

type WebhookHandlerFunc func(http.ResponseWriter, *http.Request)

func SetupMerchantRoutes(webhookHandler WebhookHandlerFunc) http.Handler {
	mux := http.NewServeMux()

	// Health endpoint (public)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok","service":"merchant"}`))
	})

	// Webhook endpoint (receives webhooks from Chapa)
	mux.HandleFunc("POST /webhook", webhookHandler)

	return mux
}

func NewMerchantRouter(webhookHandler WebhookHandlerFunc) http.Handler {
	return SetupMerchantRoutes(webhookHandler)
}