package models

import (
	"time"
)

type PaymentRequest struct {
	Amount          int64  `json:"amount"`
	Currency        string `json:"currency"`
	ClientReference string `json:"client_reference"`
	CallbackURL     string `json:"callback_url"`
}

type PaymentResponse struct {
	PaymentID string `json:"payment_id"`
	RequestID string `json:"request_id"`
	Status    string `json:"status"`
	Message   string `json:"message"`
}

type Payment struct {
	ID              string    `json:"id"`
	RequestID       string    `json:"request_id"`
	ClientReference string    `json:"client_reference"`
	Amount          int64     `json:"amount"`
	Currency        string `json:"currency"`
	CallbackURL     string `json:"callback_url"`
	Status          string `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
}

type WebhookPayload struct {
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

type Merchant struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	APITokenHash string `json:"api_token_hash"`
	CallbackURL  string `json:"callback_url"`
	Active       bool   `json:"active"`
}

const (
	StatusPending    = "pending"
	StatusProcessing = "processing"
	StatusSucceeded  = "succeeded"
	StatusFailed     = "failed"
	StatusUnknown    = "unknown"
)

const (
	EventPaymentSucceeded = "payment.succeeded"
	EventPaymentFailed    = "payment.failed"
)