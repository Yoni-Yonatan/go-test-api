package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

const (
	// APIKeyPrefixLen is the fixed prefix length stored unhashed for indexed lookups.
	APIKeyPrefixLen = 12
	// MinAPIKeyLen guards against low-entropy or truncated keys.
	MinAPIKeyLen = 16
	// EncryptionKeyLen enforces 256-bit keys for AES-256-GCM.
	EncryptionKeyLen = 32
)

var (
	ErrInvalidAPIKey        = errors.New("invalid API key format")
	ErrInvalidEncryptionKey = errors.New("webhook encryption key must decode to 32 bytes")
	ErrCiphertextCorrupted  = errors.New("encrypted secret is invalid or corrupted")
	ErrUnknownKeyVersion    = errors.New("unknown webhook encryption key version")
)

// HashAPIKey derives the lookup prefix and SHA-256 digest of a raw client API key.
func HashAPIKey(rawKey string) (prefix string, hash []byte, err error) {
	trimmed := strings.TrimSpace(rawKey)
	if len(trimmed) < MinAPIKeyLen {
		return "", nil, ErrInvalidAPIKey
	}
	prefix = trimmed[:APIKeyPrefixLen]
	sum := sha256.Sum256([]byte(trimmed))
	return prefix, sum[:], nil
}

// ExtractAPIKeyPrefix returns the lookup prefix from a raw API key without exposing the secret suffix.
func ExtractAPIKeyPrefix(rawKey string) (string, error) {
	trimmed := strings.TrimSpace(rawKey)
	if len(trimmed) < MinAPIKeyLen {
		return "", ErrInvalidAPIKey
	}
	return trimmed[:APIKeyPrefixLen], nil
}

// VerifyAPIKey compares a raw API key against a stored SHA-256 digest in constant time.
func VerifyAPIKey(rawKey string, expectedHash []byte) bool {
	if len(expectedHash) != sha256.Size {
		return false
	}
	trimmed := strings.TrimSpace(rawKey)
	if len(trimmed) < MinAPIKeyLen {
		return false
	}
	sum := sha256.Sum256([]byte(trimmed))
	return subtle.ConstantTimeCompare(sum[:], expectedHash) == 1
}

// GenerateAPIKey creates a high-entropy API key ("pay_<8hex>_<48hex>") plus its prefix and SHA-256 hash.
func GenerateAPIKey() (rawKey string, prefix string, hash []byte, err error) {
	var buf [28]byte // 4 bytes prefix hex (8 chars) + 24 bytes secret hex (48 chars)
	if _, err := rand.Read(buf[:]); err != nil {
		return "", "", nil, fmt.Errorf("generate api key entropy: %w", err)
	}
	rawKey = fmt.Sprintf("pay_%s_%s", hex.EncodeToString(buf[:4]), hex.EncodeToString(buf[4:]))
	prefix, hash, err = HashAPIKey(rawKey)
	if err != nil {
		return "", "", nil, err
	}
	return rawKey, prefix, hash, nil
}

// GenerateWebhookSecret creates a random 32-byte hex-encoded webhook signing secret ("whsec_...").
func GenerateWebhookSecret() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate webhook secret entropy: %w", err)
	}
	return "whsec_" + hex.EncodeToString(buf[:]), nil
}

// ParseEncryptionKey decodes a 32-byte master key from either 64-character hex or base64.
func ParseEncryptionKey(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, ErrInvalidEncryptionKey
	}
	if len(trimmed) == EncryptionKeyLen*2 {
		if decoded, err := hex.DecodeString(trimmed); err == nil && len(decoded) == EncryptionKeyLen {
			return decoded, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding} {
		if decoded, err := enc.DecodeString(trimmed); err == nil && len(decoded) == EncryptionKeyLen {
			return decoded, nil
		}
	}
	return nil, ErrInvalidEncryptionKey
}

// IsWeakEncryptionKey rejects known example/dev keys and degenerate repeated-byte keys.
func IsWeakEncryptionKey(key []byte, knownDevHex string) bool {
	if len(key) != EncryptionKeyLen {
		return true
	}
	if knownDevHex != "" && strings.EqualFold(hex.EncodeToString(key), strings.TrimSpace(knownDevHex)) {
		return true
	}
	first := key[0]
	allSame := true
	for _, b := range key[1:] {
		if b != first {
			allSame = false
			break
		}
	}
	return allSame
}

// ParseEncryptionKeyRing parses either versioned "1:<key1>,2:<key2>" entries or a single key.
func ParseEncryptionKeyRing(singleRaw, multiRaw string, explicitActive int16) (map[int16][]byte, int16, error) {
	keys := make(map[int16][]byte)
	trimmedMulti := strings.TrimSpace(multiRaw)
	if trimmedMulti != "" {
		for _, part := range strings.Split(trimmedMulti, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			verStr, keyRaw, ok := strings.Cut(part, ":")
			if !ok {
				return nil, 0, fmt.Errorf("WEBHOOK_ENCRYPTION_KEYS entry %q must use <version>:<key>", part)
			}
			verNum, err := strconv.ParseInt(strings.TrimSpace(verStr), 10, 16)
			if err != nil || verNum <= 0 {
				return nil, 0, fmt.Errorf("WEBHOOK_ENCRYPTION_KEYS invalid version %q", verStr)
			}
			ver := int16(verNum)
			if _, exists := keys[ver]; exists {
				return nil, 0, fmt.Errorf("WEBHOOK_ENCRYPTION_KEYS duplicate version %d", ver)
			}
			decoded, err := ParseEncryptionKey(keyRaw)
			if err != nil {
				return nil, 0, fmt.Errorf("WEBHOOK_ENCRYPTION_KEYS version %d: %w", ver, err)
			}
			keys[ver] = decoded
		}
		if len(keys) == 0 {
			return nil, 0, ErrInvalidEncryptionKey
		}
		if explicitActive == 0 {
			var maxVer int16
			for v := range keys {
				if v > maxVer {
					maxVer = v
				}
			}
			explicitActive = maxVer
		}
		if _, ok := keys[explicitActive]; !ok {
			return nil, 0, fmt.Errorf("active encryption key version %d not present in WEBHOOK_ENCRYPTION_KEYS", explicitActive)
		}
		return keys, explicitActive, nil
	}

	decoded, err := ParseEncryptionKey(singleRaw)
	if err != nil {
		return nil, 0, err
	}
	ver := explicitActive
	if ver <= 0 {
		ver = 1
	}
	keys[ver] = decoded
	return keys, ver, nil
}

// SecretCipher encrypts and decrypts client webhook secrets using AES-256-GCM.
type SecretCipher struct {
	aead cipher.AEAD
}

// NewSecretCipher constructs an AES-256-GCM cipher from a 32-byte key.
func NewSecretCipher(key []byte) (*SecretCipher, error) {
	if len(key) != EncryptionKeyLen {
		return nil, ErrInvalidEncryptionKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create gcm cipher: %w", err)
	}
	return &SecretCipher{aead: aead}, nil
}

// Encrypt seals plaintext using a fresh random nonce prepended to the ciphertext.
func (c *SecretCipher) Encrypt(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate gcm nonce: %w", err)
	}
	return c.aead.Seal(nonce, nonce, plaintext, nil), nil
}

// Decrypt authenticates and decrypts a nonce-prefixed ciphertext created by Encrypt.
func (c *SecretCipher) Decrypt(sealed []byte) ([]byte, error) {
	nonceSize := c.aead.NonceSize()
	if len(sealed) <= nonceSize {
		return nil, ErrCiphertextCorrupted
	}
	nonce, ciphertext := sealed[:nonceSize], sealed[nonceSize:]
	plaintext, err := c.aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, ErrCiphertextCorrupted
	}
	return plaintext, nil
}

// KeyRing manages versioned AES-256-GCM ciphers so master keys can rotate without downtime.
type KeyRing struct {
	currentVersion int16
	ciphers        map[int16]*SecretCipher
}

// NewKeyRing builds a KeyRing from versioned 32-byte keys and an active version.
func NewKeyRing(keys map[int16][]byte, currentVersion int16) (*KeyRing, error) {
	if len(keys) == 0 {
		return nil, ErrInvalidEncryptionKey
	}
	ciphers := make(map[int16]*SecretCipher, len(keys))
	for ver, raw := range keys {
		if ver <= 0 {
			return nil, fmt.Errorf("encryption key version %d must be positive", ver)
		}
		c, err := NewSecretCipher(raw)
		if err != nil {
			return nil, fmt.Errorf("key version %d: %w", ver, err)
		}
		ciphers[ver] = c
	}
	if _, ok := ciphers[currentVersion]; !ok {
		return nil, fmt.Errorf("%w: active version %d", ErrUnknownKeyVersion, currentVersion)
	}
	return &KeyRing{
		currentVersion: currentVersion,
		ciphers:        ciphers,
	}, nil
}

// NewSingleKeyRing wraps a single SecretCipher at version 1.
func NewSingleKeyRing(cipher *SecretCipher) *KeyRing {
	return &KeyRing{
		currentVersion: 1,
		ciphers:        map[int16]*SecretCipher{1: cipher},
	}
}

// CurrentVersion returns the active encryption key version used for new secrets.
func (kr *KeyRing) CurrentVersion() int16 {
	return kr.currentVersion
}

// Versions returns sorted available key versions.
func (kr *KeyRing) Versions() []int16 {
	out := make([]int16, 0, len(kr.ciphers))
	for v := range kr.ciphers {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Encrypt seals plaintext using the active key version.
func (kr *KeyRing) Encrypt(plaintext []byte) (int16, []byte, error) {
	c, ok := kr.ciphers[kr.currentVersion]
	if !ok {
		return 0, nil, ErrUnknownKeyVersion
	}
	sealed, err := c.Encrypt(plaintext)
	if err != nil {
		return 0, nil, err
	}
	return kr.currentVersion, sealed, nil
}

// Decrypt decrypts sealed bytes using the specified historical or current key version.
func (kr *KeyRing) Decrypt(version int16, sealed []byte) ([]byte, error) {
	if version <= 0 {
		version = 1
	}
	c, ok := kr.ciphers[version]
	if !ok {
		return nil, fmt.Errorf("%w: %d", ErrUnknownKeyVersion, version)
	}
	return c.Decrypt(sealed)
}
