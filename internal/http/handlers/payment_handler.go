package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"payment-service/internal/http/middleware"
	"payment-service/internal/id"
	"payment-service/internal/payment"
	"payment-service/internal/webhook"
)

const defaultMaxPaymentBodyBytes int64 = 64 * 1024 // 64 KiB

// PaymentHandler handles HTTP payment creation, status, timeline, and delivery queries.
type PaymentHandler struct {
	service      *payment.Service
	webhookRepo  webhook.Repository
	maxBodyBytes int64
}

// NewPaymentHandler constructs a PaymentHandler with default 64 KiB JSON body limit.
func NewPaymentHandler(service *payment.Service, webhookRepo webhook.Repository) *PaymentHandler {
	return NewPaymentHandlerWithLimit(service, webhookRepo, defaultMaxPaymentBodyBytes)
}

// NewPaymentHandlerWithLimit constructs a PaymentHandler with an explicit max request body size.
func NewPaymentHandlerWithLimit(service *payment.Service, webhookRepo webhook.Repository, maxBodyBytes int64) *PaymentHandler {
	if maxBodyBytes <= 0 {
		maxBodyBytes = defaultMaxPaymentBodyBytes
	}
	return &PaymentHandler{
		service:      service,
		webhookRepo:  webhookRepo,
		maxBodyBytes: maxBodyBytes,
	}
}

type createPaymentRequest struct {
	Amount          int64  `json:"amount"`
	Currency        string `json:"currency"`
	ClientReference string `json:"client_reference"`
	CallbackURL     string `json:"callback_url"`
}

type createPaymentResponse struct {
	PaymentID string         `json:"payment_id"`
	RequestID string         `json:"request_id"`
	Status    payment.Status `json:"status"`
	Message   string         `json:"message"`
}

// CreatePayment handles POST /api/v1/payments and returns HTTP 202 Accepted immediately.
func (h *PaymentHandler) CreatePayment(w http.ResponseWriter, r *http.Request) {
	client, ok := middleware.ClientFromContext(r.Context())
	if !ok {
		WriteError(w, r, http.StatusUnauthorized, "unauthorized", "missing authenticated client")
		return
	}

	var idemKeyPtr *string
	if vals, exists := r.Header["Idempotency-Key"]; exists {
		raw := ""
		if len(vals) > 0 {
			raw = strings.TrimSpace(vals[0])
		}
		if raw == "" {
			WriteError(w, r, http.StatusBadRequest, "validation_error", "Idempotency-Key header cannot be empty when provided")
			return
		}
		idemKeyPtr = &raw
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	var req createPaymentRequest
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			WriteError(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum allowed size")
			return
		}
		WriteError(w, r, http.StatusBadRequest, "invalid_json", "request body must be valid JSON with allowed fields")
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			WriteError(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum allowed size")
			return
		}
		WriteError(w, r, http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
		return
	}

	requestID := middleware.RequestIDFromContext(r.Context())
	receivedAt := middleware.RequestReceivedAtFromContext(r.Context())

	res, err := h.service.CreatePayment(r.Context(), payment.CreatePaymentInput{
		RequestID:         requestID,
		Client:            client,
		ClientReference:   req.ClientReference,
		IdempotencyKey:    idemKeyPtr,
		Amount:            req.Amount,
		Currency:          req.Currency,
		CallbackURL:       req.CallbackURL,
		RequestReceivedAt: receivedAt,
	})
	if err != nil {
		h.handleServiceError(w, r, err)
		return
	}

	msg := "Payment accepted and queued for background processing."
	if res.IdempotentReplay {
		msg = "Idempotent replay: payment already recorded."
	}

	WriteJSON(w, http.StatusAccepted, createPaymentResponse{
		PaymentID: res.Payment.ID,
		RequestID: requestID,
		Status:    res.Payment.Status,
		Message:   msg,
	})
}

// GetPayment handles GET /api/v1/payments/{payment_id}.
func (h *PaymentHandler) GetPayment(w http.ResponseWriter, r *http.Request) {
	client, ok := middleware.ClientFromContext(r.Context())
	if !ok {
		WriteError(w, r, http.StatusUnauthorized, "unauthorized", "missing authenticated client")
		return
	}
	paymentID := r.PathValue("payment_id")
	p, err := h.service.GetPayment(r.Context(), client.ID, paymentID)
	if err != nil {
		h.handleServiceError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, p)
}

// GetPaymentTimeline handles GET /api/v1/payments/{payment_id}/timeline.
func (h *PaymentHandler) GetPaymentTimeline(w http.ResponseWriter, r *http.Request) {
	client, ok := middleware.ClientFromContext(r.Context())
	if !ok {
		WriteError(w, r, http.StatusUnauthorized, "unauthorized", "missing authenticated client")
		return
	}
	paymentID := r.PathValue("payment_id")
	tl, err := h.service.GetTimeline(r.Context(), client.ID, paymentID)
	if err != nil {
		h.handleServiceError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, tl)
}

// GetWebhookDeliveries handles GET /api/v1/payments/{payment_id}/webhook-deliveries.
func (h *PaymentHandler) GetWebhookDeliveries(w http.ResponseWriter, r *http.Request) {
	client, ok := middleware.ClientFromContext(r.Context())
	if !ok {
		WriteError(w, r, http.StatusUnauthorized, "unauthorized", "missing authenticated client")
		return
	}
	normalizedID, err := id.Parse(r.PathValue("payment_id"))
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "validation_error", "payment_id: must be a valid UUID")
		return
	}
	history, err := h.webhookRepo.GetDeliveryHistoryByPayment(r.Context(), client.ID, normalizedID)
	if err != nil {
		h.handleServiceError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, history)
}

func (h *PaymentHandler) handleServiceError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, payment.ErrValidation), errors.Is(err, payment.ErrInvalidCallbackURL):
		WriteError(w, r, http.StatusBadRequest, "validation_error", err.Error())
	case errors.Is(err, payment.ErrIdempotencyConflict):
		WriteError(w, r, http.StatusConflict, "idempotency_conflict", err.Error())
	case errors.Is(err, payment.ErrPaymentNotFound):
		WriteError(w, r, http.StatusNotFound, "not_found", "payment not found")
	default:
		middleware.LoggerFromContext(r.Context()).Error("payment http handler error", slog.String("error", err.Error()))
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "an internal error occurred")
	}
}
