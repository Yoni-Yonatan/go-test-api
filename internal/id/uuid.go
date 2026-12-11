package id

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

var ErrInvalidUUID = errors.New("invalid UUID format")

// New generates a cryptographically random RFC 9562 version 4 UUID string.
func New() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("read random bytes for uuid: %w", err)
	}
	// Set version (4) and variant (RFC 4122/9562) bits.
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80

	var dst [36]byte
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst[:]), nil
}

// Parse validates and normalizes a canonical 36-character UUID string to lowercase.
func Parse(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) != 36 {
		return "", ErrInvalidUUID
	}
	if trimmed[8] != '-' || trimmed[13] != '-' || trimmed[18] != '-' || trimmed[23] != '-' {
		return "", ErrInvalidUUID
	}

	var out [36]byte
	for i := 0; i < 36; i++ {
		c := trimmed[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			out[i] = '-'
			continue
		}
		switch {
		case c >= '0' && c <= '9':
			out[i] = c
		case c >= 'a' && c <= 'f':
			out[i] = c
		case c >= 'A' && c <= 'F':
			out[i] = c + ('a' - 'A')
		default:
			return "", ErrInvalidUUID
		}
	}
	return string(out[:]), nil
}

// IsValid reports whether raw is a valid canonical UUID string.
func IsValid(raw string) bool {
	_, err := Parse(raw)
	return err == nil
}
