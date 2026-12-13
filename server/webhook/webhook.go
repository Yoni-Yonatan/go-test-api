package webhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"server/models"
	"server/store"
)

const (
	WebhookSecret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type Dispatcher struct {
	client *http.Client
}

func NewDispatcher() *Dispatcher {
	return &Dispatcher{
		client: &http.Client{Timeout: 5 * time.Second},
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

	body, _ := json.Marshal(payload)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sig := Sign([]byte(WebhookSecret), ts, body)

	req, _ := http.NewRequest(http.MethodPost, payment.CallbackURL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "payment-service-webhook/1.0")
	req.Header.Set("X-Chapa-Event-ID", eventID)
	req.Header.Set("X-Chapa-Timestamp", ts)
	req.Header.Set("X-Chapa-Signature", sig)

	resp, err := d.client.Do(req)
	if err != nil {
		log.Printf("webhook delivery failed: %v", err)
		return
	}
	defer resp.Body.Close()
	log.Printf("webhook delivered: event=%s status=%d", eventID, resp.StatusCode)
}

func Sign(secret []byte, timestamp string, payload []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(payload)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}