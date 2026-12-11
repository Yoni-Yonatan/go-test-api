package id

import (
	"strings"
	"testing"
)

func TestNewAndParse(t *testing.T) {
	seen := make(map[string]struct{}, 100)
	for i := 0; i < 100; i++ {
		u, err := New()
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if len(u) != 36 {
			t.Fatalf("expected length 36, got %d (%q)", len(u), u)
		}
		if u[14] != '4' {
			t.Fatalf("expected version 4 nibble at index 14, got %c (%q)", u[14], u)
		}
		if !strings.ContainsRune("89ab", rune(u[19])) {
			t.Fatalf("expected RFC variant nibble [89ab] at index 19, got %c (%q)", u[19], u)
		}
		if _, dup := seen[u]; dup {
			t.Fatalf("duplicate UUID generated: %q", u)
		}
		seen[u] = struct{}{}

		parsed, err := Parse(strings.ToUpper(u))
		if err != nil {
			t.Fatalf("Parse(upper) error = %v", err)
		}
		if parsed != u {
			t.Fatalf("Parse() = %q, want %q", parsed, u)
		}
	}
}

func TestParseRejectsInvalid(t *testing.T) {
	invalid := []string{
		"",
		"not-a-uuid",
		"12345678-1234-1234-1234-12345678901",
		"12345678-1234-1234-1234-1234567890123",
		"12345678_1234_1234_1234_123456789012",
		"zzzzzzzz-1234-1234-1234-123456789012",
	}
	for _, s := range invalid {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) expected error, got nil", s)
		}
		if IsValid(s) {
			t.Errorf("IsValid(%q) = true, want false", s)
		}
	}
}
