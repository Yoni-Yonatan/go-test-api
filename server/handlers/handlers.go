package handlers

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"handler"
	"server/models"
	"server/store"
	"server/webhook"
)

type PaymentHandler struct {
	store   *store.MemoryStore
	webhook *webhook.Dispatcher
	logger  *slog.Logger
}

func NewPaymentHandler(store *store.MemoryStore, webhook *webhook.Dispatcher, logger *slog.Logger) *PaymentHandler {
	return &PaymentHandler{
		store:   store,
		webhook: webhook,
		logger:  logger,
	}
}

func (h *PaymentHandler) Health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (h *PaymentHandler) Ready(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ready"})
}

func (h *PaymentHandler) CreatePayment(w http.ResponseWriter, r *http.Request) {
	var req models.PaymentRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}

	// Use shared validation
	if err := handler.ValidatePaymentRequest(req.Amount, req.Currency, req.ClientReference, req.CallbackURL); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	paymentID := store.GenerateID()
	requestID := store.GenerateID()

	payment := &models.Payment{
		ID:              paymentID,
		RequestID:       requestID,
		ClientReference: req.ClientReference,
		Amount:          req.Amount,
		Currency:        strings.ToUpper(req.Currency),
		CallbackURL:     req.CallbackURL,
		Status:          models.StatusPending,
		CreatedAt:       time.Now().UTC(),
	}

	h.store.Create(payment)

	// Process synchronously - wait for completion and webhook
	h.processPaymentSync(payment)

	// Return final status
	resp := models.PaymentResponse{
		PaymentID: paymentID,
		RequestID: requestID,
		Status:    payment.Status,
		Message:   "Payment processed: " + payment.Status,
	}
	w.Header().Set("Content-Type", "application/json")
	if payment.Status == models.StatusSucceeded {
		w.WriteHeader(http.StatusOK)
	} else {
		w.WriteHeader(http.StatusAccepted)
	}
	json.NewEncoder(w).Encode(resp)
}

func (h *PaymentHandler) processPaymentSync(payment *models.Payment) {
	// Simulate processing time
	time.Sleep(4500 * time.Millisecond)

	status := models.StatusSucceeded
	ref := strings.ToUpper(payment.ClientReference)
	if strings.HasPrefix(ref, "FAIL-") {
		status = models.StatusFailed
	} else if strings.HasPrefix(ref, "AMBIGUOUS-") || strings.HasPrefix(ref, "TIMEOUT-") {
		status = models.StatusUnknown
	}

	h.store.UpdateStatus(payment.ID, status)
	payment.Status = status

	if status == models.StatusSucceeded || status == models.StatusFailed {
		h.webhook.Send(payment, status)
	}
}

func (h *PaymentHandler) GetPayment(w http.ResponseWriter, r *http.Request) {
	paymentID := r.PathValue("payment_id")
	payment, ok := h.store.Get(paymentID)
	if !ok {
		http.Error(w, "payment not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(payment)
}