package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	HeaderWebhookID        = "X-Webhook-ID"
	HeaderWebhookTimestamp = "X-Webhook-Timestamp"
	HeaderWebhookSignature = "X-Webhook-Signature"

	signaturePrefix = "v1="
)

var (
	ErrMissingSignatureHeader = errors.New("missing webhook signature or timestamp header")
	ErrInvalidSignatureFormat = errors.New("invalid webhook signature header format")
	ErrTimestampOutOfWindow   = errors.New("webhook timestamp outside allowed replay window")
	ErrSignatureMismatch      = errors.New("webhook HMAC signature verification failed")
)

// Sign computes the v1 HMAC-SHA256 signature over "<unix_timestamp>.<payload>".
func Sign(secret []byte, timestamp time.Time, payload []byte) string {
	ts := strconv.FormatInt(timestamp.UTC().Unix(), 10)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(ts))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(payload)
	return signaturePrefix + hex.EncodeToString(mac.Sum(nil))
}

// Verify checks timestamp replay bounds (when maxSkew > 0) and constant-time HMAC equality.
func Verify(secret []byte, timestampHeader, signatureHeader string, payload []byte, now time.Time, maxSkew time.Duration) error {
	tsRaw := strings.TrimSpace(timestampHeader)
	sigRaw := strings.TrimSpace(signatureHeader)
	if tsRaw == "" || sigRaw == "" {
		return ErrMissingSignatureHeader
	}

	tsUnix, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: invalid timestamp", ErrInvalidSignatureFormat)
	}
	if maxSkew > 0 {
		tsTime := time.Unix(tsUnix, 0).UTC()
		diff := now.UTC().Sub(tsTime)
		if diff < 0 {
			diff = -diff
		}
		if diff > maxSkew {
			return ErrTimestampOutOfWindow
		}
	}

	if !strings.HasPrefix(sigRaw, signaturePrefix) {
		return ErrInvalidSignatureFormat
	}
	providedHex := strings.TrimPrefix(sigRaw, signaturePrefix)
	providedMAC, err := hex.DecodeString(providedHex)
	if err != nil || len(providedMAC) != sha256.Size {
		return ErrInvalidSignatureFormat
	}

	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(tsRaw))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(payload)
	expectedMAC := mac.Sum(nil)

	if !hmac.Equal(providedMAC, expectedMAC) {
		return ErrSignatureMismatch
	}
	return nil
}
