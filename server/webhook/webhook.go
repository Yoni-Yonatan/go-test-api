package webhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"server/models"
	"server/store"
)

// WebhookSecret signs outgoing webhooks. Set WEBHOOK_SECRET to override;
// falls back to the shared development secret when unset.
var WebhookSecret = func() string {
	if s := os.Getenv("WEBHOOK_SECRET"); s != "" {
		return s
	}
	return "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}()

type Dispatcher struct {
	client *http.Client
	logger *slog.Logger
}

func NewDispatcher(logger *slog.Logger) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{
		client: &http.Client{Timeout: 5 * time.Second},
		logger: logger,
	}
}

func (d *Dispatcher) Send(payment *models.Payment, status string) {
	eventID := store.GenerateID()
	payload := models.WebhookPayload{
		EventID:   eventID,
		Event:     "payment." + status,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	payload.Data.PaymentID = payment.ID
	payload.Data.ClientReference = payment.ClientReference
	payload.Data.Amount = payment.Amount
	payload.Data.Currency = payment.Currency
	payload.Data.Status = status

	body, err := json.Marshal(payload)
	if err != nil {
		d.logger.Error("webhook payload could not be encoded", "event_id", eventID, "error", err)
		return
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sig := Sign([]byte(WebhookSecret), ts, body)

	req, err := http.NewRequest(http.MethodPost, payment.CallbackURL, bytes.NewReader(body))
	if err != nil {
		d.logger.Error("webhook request could not be built",
			"event_id", eventID, "url", payment.CallbackURL, "error", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "payment-service-webhook/1.0")
	req.Header.Set("X-Chapa-Event-ID", eventID)
	req.Header.Set("X-Chapa-Timestamp", ts)
	req.Header.Set("X-Chapa-Signature", sig)

	// Delivery is logged through the same slog logger as the rest of the
	// server. It used to go to the standard log package, i.e. straight to
	// stderr, so a failed delivery was invisible in exactly the situation where
	// it mattered most.
	resp, err := d.client.Do(req)
	if err != nil {
		d.logger.Error("webhook delivery failed",
			"event_id", eventID, "event", payload.Event, "url", payment.CallbackURL, "error", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		d.logger.Warn("webhook rejected by client",
			"event_id", eventID, "event", payload.Event, "url", payment.CallbackURL, "status", resp.StatusCode)
		return
	}

	d.logger.Info("webhook delivered",
		"event_id", eventID, "event", payload.Event, "url", payment.CallbackURL, "status", resp.StatusCode)
}

func Sign(secret []byte, timestamp string, payload []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(payload)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}
