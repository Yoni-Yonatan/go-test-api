package security

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"testing"
)

func TestAPIKeyGenerationAndVerification(t *testing.T) {
	raw, prefix, hash, err := GenerateAPIKey()
	if err != nil {
		t.Fatalf("GenerateAPIKey() error = %v", err)
	}
	if len(prefix) != APIKeyPrefixLen {
		t.Fatalf("prefix length = %d, want %d", len(prefix), APIKeyPrefixLen)
	}
	if !VerifyAPIKey(raw, hash) {
		t.Fatal("VerifyAPIKey() = false for matching key")
	}
	if VerifyAPIKey(raw+"x", hash) {
		t.Fatal("VerifyAPIKey() = true for modified key")
	}
	if VerifyAPIKey("short", hash) {
		t.Fatal("VerifyAPIKey() = true for short key")
	}
}

func TestSecretCipherAndKeyRingRotation(t *testing.T) {
	key1 := bytes.Repeat([]byte{0x42}, EncryptionKeyLen)
	key2 := bytes.Repeat([]byte{0x7b}, EncryptionKeyLen)

	krV1, err := NewKeyRing(map[int16][]byte{1: key1}, 1)
	if err != nil {
		t.Fatalf("NewKeyRing(v1) error = %v", err)
	}
	secret := []byte("whsec_super_secret_test_key")
	ver, encryptedV1, err := krV1.Encrypt(secret)
	if err != nil || ver != 1 {
		t.Fatalf("Encrypt(v1) ver=%d err=%v", ver, err)
	}

	// Rotate to v2 while retaining v1 for decryption of existing clients
	krV2, err := NewKeyRing(map[int16][]byte{1: key1, 2: key2}, 2)
	if err != nil {
		t.Fatalf("NewKeyRing(v2) error = %v", err)
	}
	got, err := krV2.Decrypt(1, encryptedV1)
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("Decrypt(v1) after rotation mismatch: err=%v", err)
	}

	ver2, encryptedV2, err := krV2.Encrypt(secret)
	if err != nil || ver2 != 2 {
		t.Fatalf("Encrypt(v2) ver=%d err=%v", ver2, err)
	}
	got2, err := krV2.Decrypt(2, encryptedV2)
	if err != nil || !bytes.Equal(got2, secret) {
		t.Fatalf("Decrypt(v2) mismatch: err=%v", err)
	}

	tampered := append([]byte(nil), encryptedV2...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := krV2.Decrypt(2, tampered); err == nil {
		t.Fatal("Decrypt() succeeded on tampered ciphertext")
	}
	if _, err := krV2.Decrypt(99, encryptedV2); err == nil {
		t.Fatal("Decrypt() succeeded on unknown key version")
	}
}

func TestParseEncryptionKeyAndWeakCheck(t *testing.T) {
	raw := bytes.Repeat([]byte{0x1a}, EncryptionKeyLen)
	hexKey := hex.EncodeToString(raw)
	b64Key := base64.StdEncoding.EncodeToString(raw)

	for _, in := range []string{hexKey, b64Key} {
		got, err := ParseEncryptionKey(in)
		if err != nil {
			t.Fatalf("ParseEncryptionKey(%q) error = %v", in, err)
		}
		if !bytes.Equal(got, raw) {
			t.Fatalf("decoded key mismatch")
		}
	}

	if !IsWeakEncryptionKey(raw, "") {
		t.Fatal("expected repeated-byte key to be rejected as weak")
	}
	if _, err := ParseEncryptionKey("too-short"); err == nil {
		t.Fatal("expected error for invalid encryption key")
	}
}
