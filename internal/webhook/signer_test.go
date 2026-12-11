package webhook

import (
	"errors"
	"testing"
	"time"
)

func TestSignAndVerify(t *testing.T) {
	secret := []byte("whsec_test_signing_secret_12345")
	payload := []byte(`{"event_id":"11111111-1111-1111-1111-111111111111","event":"payment.succeeded"}`)
	ts := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)

	sig := Sign(secret, ts, payload)
	tsHeader := "1796641200" // 2026-12-07T11:00:00Z

	if err := Verify(secret, tsHeader, sig, payload, ts.Add(30*time.Second), 5*time.Minute); err != nil {
		t.Fatalf("Verify() valid signature error = %v", err)
	}

	// Tampered payload
	if err := Verify(secret, tsHeader, sig, []byte(`{"tampered":true}`), ts, 5*time.Minute); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("expected ErrSignatureMismatch, got %v", err)
	}

	// Wrong secret
	if err := Verify([]byte("wrong_secret"), tsHeader, sig, payload, ts, 5*time.Minute); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("expected ErrSignatureMismatch on wrong secret, got %v", err)
	}

	// Replay outside skew window
	if err := Verify(secret, tsHeader, sig, payload, ts.Add(10*time.Minute), 5*time.Minute); !errors.Is(err, ErrTimestampOutOfWindow) {
		t.Fatalf("expected ErrTimestampOutOfWindow, got %v", err)
	}
}

func TestCalculateBackoff(t *testing.T) {
	b1 := CalculateBackoff(time.Second, 30*time.Second, 1, func() float64 { return 0.5 })
	b2 := CalculateBackoff(time.Second, 30*time.Second, 2, func() float64 { return 0.5 })
	b5 := CalculateBackoff(time.Second, 30*time.Second, 10, func() float64 { return 0.5 })

	if b1 != 1*time.Second {
		t.Fatalf("attempt 1 = %v, want 1s", b1)
	}
	if b2 != 2*time.Second {
		t.Fatalf("attempt 2 = %v, want 2s", b2)
	}
	if b5 != 30*time.Second {
		t.Fatalf("capped attempt = %v, want 30s", b5)
	}
}
