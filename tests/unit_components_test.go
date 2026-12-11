package tests

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"payment-service/internal/config"
	"payment-service/internal/id"
	"payment-service/internal/payment"
	"payment-service/internal/security"
	"payment-service/internal/webhook"
)

func TestUnitComponentsInConsolidatedSuite(t *testing.T) {
	t.Run("uuid generation and validation", func(t *testing.T) {
		u, err := id.New()
		if err != nil {
			t.Fatalf("id.New: %v", err)
		}
		if !id.IsValid(u) {
			t.Fatalf("id.IsValid(%q) = false", u)
		}
		if id.IsValid("not-a-uuid") {
			t.Fatal("expected invalid UUID rejection")
		}
	})

	t.Run("api key hashing and AES-GCM webhook secret cipher", func(t *testing.T) {
		raw, prefix, hash, err := security.GenerateAPIKey()
		if err != nil {
			t.Fatalf("GenerateAPIKey: %v", err)
		}
		if len(prefix) != security.APIKeyPrefixLen || !security.VerifyAPIKey(raw, hash) {
			t.Fatal("API key verification failed")
		}
		if security.VerifyAPIKey(raw+"tamper", hash) {
			t.Fatal("API key verification succeeded for tampered key")
		}

		key, err := security.ParseEncryptionKey(config.DefaultDevelopmentEncryptionKey)
		if err != nil {
			t.Fatalf("ParseEncryptionKey: %v", err)
		}
		cipher, err := security.NewSecretCipher(key)
		if err != nil {
			t.Fatalf("NewSecretCipher: %v", err)
		}
		plain := []byte("whsec_unit_test_secret")
		sealed, err := cipher.Encrypt(plain)
		if err != nil {
			t.Fatalf("Encrypt: %v", err)
		}
		got, err := cipher.Decrypt(sealed)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("Decrypt mismatch: %v", err)
		}
		sealed[len(sealed)-1] ^= 0xff
		if _, err := cipher.Decrypt(sealed); err == nil {
			t.Fatal("expected tamper error on corrupted ciphertext")
		}
	})

	t.Run("payment state machine transitions", func(t *testing.T) {
		if !payment.CanTransition(payment.StatusPending, payment.StatusProcessing) ||
			!payment.CanTransition(payment.StatusProcessing, payment.StatusSucceeded) ||
			!payment.CanTransition(payment.StatusProcessing, payment.StatusFailed) ||
			!payment.CanTransition(payment.StatusProcessing, payment.StatusUnknown) ||
			!payment.CanTransition(payment.StatusUnknown, payment.StatusSucceeded) ||
			!payment.CanTransition(payment.StatusUnknown, payment.StatusFailed) {
			t.Fatal("expected valid state transitions to be permitted")
		}
		if payment.CanTransition(payment.StatusUnknown, payment.StatusProcessing) ||
			payment.CanTransition(payment.StatusPending, payment.StatusSucceeded) ||
			payment.CanTransition(payment.StatusSucceeded, payment.StatusFailed) {
			t.Fatal("expected invalid state transitions to be rejected")
		}
	})

	t.Run("mock processor context cancellation", func(t *testing.T) {
		proc, err := payment.NewConfigurableMockProcessor(payment.MockProcessorConfig{
			MinDuration: 80 * time.Millisecond,
			MaxDuration: 100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewConfigurableMockProcessor: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()
		res, err := proc.Process(ctx, payment.Payment{ID: "11111111-1111-1111-1111-111111111111", Currency: "ETB", Amount: 100})
		if !errors.Is(err, context.DeadlineExceeded) || res.Status != payment.StatusUnknown {
			t.Fatalf("expected timeout->unknown, got status=%s err=%v", res.Status, err)
		}
	})

	t.Run("keyring versioned rotation, weak key detection, and SSRF IP checks", func(t *testing.T) {
		k1 := bytes.Repeat([]byte{0x12}, security.EncryptionKeyLen)
		k2 := bytes.Repeat([]byte{0x34}, security.EncryptionKeyLen)
		if !security.IsWeakEncryptionKey(k1, "") {
			t.Fatal("expected repeated-byte key to be flagged weak")
		}
		kr, err := security.NewKeyRing(map[int16][]byte{1: k1, 2: k2}, 2)
		if err != nil {
			t.Fatalf("NewKeyRing: %v", err)
		}
		kr1Only, _ := security.NewKeyRing(map[int16][]byte{1: k1}, 1)
		v, sealed, _ := kr1Only.Encrypt([]byte("whsec_rotate_me"))
		plain, err := kr.Decrypt(v, sealed)
		if err != nil || string(plain) != "whsec_rotate_me" {
			t.Fatalf("KeyRing Decrypt(v1) failed: %v", err)
		}

		if webhook.IsPublicRoutableAddr(netip.MustParseAddr("0.1.2.3")) {
			t.Fatal("0.1.2.3 must not be public routable")
		}
		if webhook.IsPublicRoutableAddr(netip.MustParseAddr("fe80::1%eth0")) {
			t.Fatal("IPv6 zone address must not be public routable")
		}
		if !webhook.IsPublicRoutableAddr(netip.MustParseAddr("93.184.216.34")) {
			t.Fatal("93.184.216.34 should be public routable")
		}
	})
}
