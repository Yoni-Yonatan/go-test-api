package config

import (
	"testing"
)

func mapLookup(vals map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := vals[k]
		return v, ok
	}
}

const strongProdKey = "f8c3a1d94b72e60593c1a2d4e6f80123456789abcdef9876543210fedcba4321"

func TestLoadDevelopmentDefaults(t *testing.T) {
	cfg, err := Load(mapLookup(map[string]string{
		"DATABASE_URL": "postgres://postgres:postgres@127.0.0.1:5432/payments?sslmode=disable",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.AppEnv != EnvDevelopment {
		t.Fatalf("AppEnv = %q, want %q", cfg.AppEnv, EnvDevelopment)
	}
	if cfg.PaymentMockMinDuration.Milliseconds() < 4000 || cfg.PaymentMockMaxDuration.Milliseconds() > 5000 {
		t.Fatalf("mock duration window [%v, %v] outside [4s, 5s]", cfg.PaymentMockMinDuration, cfg.PaymentMockMaxDuration)
	}
	if cfg.RequireIdempotencyKey {
		t.Fatal("expected RequireIdempotencyKey=false in development default")
	}
}

func TestLoadRejectsUnsafeProductionFlags(t *testing.T) {
	base := map[string]string{
		"APP_ENV":                "production",
		"DATABASE_URL":           "postgres://postgres:postgres@db:5432/payments?sslmode=require",
		"WEBHOOK_ENCRYPTION_KEY": strongProdKey,
		"PAYMENT_PROCESSOR_MODE": "real",
	}

	cfg, err := Load(mapLookup(base))
	if err != nil {
		t.Fatalf("valid production config returned error = %v", err)
	}
	if !cfg.RequireIdempotencyKey {
		t.Fatal("expected RequireIdempotencyKey=true in production")
	}

	badInsecure := cloneMap(base)
	badInsecure["WEBHOOK_ALLOW_INSECURE_HTTP"] = "true"
	if _, err := Load(mapLookup(badInsecure)); err == nil {
		t.Fatal("expected error when WEBHOOK_ALLOW_INSECURE_HTTP=true in production")
	}

	badPrivate := cloneMap(base)
	badPrivate["WEBHOOK_ALLOW_PRIVATE_IPS"] = "true"
	if _, err := Load(mapLookup(badPrivate)); err == nil {
		t.Fatal("expected error when WEBHOOK_ALLOW_PRIVATE_IPS=true in production")
	}

	badMock := cloneMap(base)
	badMock["PAYMENT_PROCESSOR_MODE"] = "mock"
	if _, err := Load(mapLookup(badMock)); err == nil {
		t.Fatal("expected error when PAYMENT_PROCESSOR_MODE=mock in production")
	}

	missingKey := cloneMap(base)
	delete(missingKey, "WEBHOOK_ENCRYPTION_KEY")
	if _, err := Load(mapLookup(missingKey)); err == nil {
		t.Fatal("expected error when WEBHOOK_ENCRYPTION_KEY is missing in production")
	}

	// Known example/default key must be rejected even if explicitly passed in production
	exampleKey := cloneMap(base)
	exampleKey["WEBHOOK_ENCRYPTION_KEY"] = DefaultDevelopmentEncryptionKey
	if _, err := Load(mapLookup(exampleKey)); err == nil {
		t.Fatal("expected error when DefaultDevelopmentEncryptionKey is used in production")
	}

	// sslmode=disable must be rejected in production unless DB_ALLOW_INSECURE_SSL=true
	insecureDB := cloneMap(base)
	insecureDB["DATABASE_URL"] = "postgres://postgres:postgres@db:5432/payments?sslmode=disable"
	if _, err := Load(mapLookup(insecureDB)); err == nil {
		t.Fatal("expected error when DATABASE_URL uses sslmode=disable in production")
	}

	// Pool budget enforcement
	smallPool := cloneMap(base)
	smallPool["DB_MAX_CONNS"] = "4"
	if _, err := Load(mapLookup(smallPool)); err == nil {
		t.Fatal("expected error when DB_MAX_CONNS is smaller than worker connection budget")
	}
}

func TestVersionedKeyRingLoad(t *testing.T) {
	key2 := "11223344556677889900aabbccddeeff00112233445566778899aabbccddeeff"
	cfg, err := Load(mapLookup(map[string]string{
		"APP_ENV":                 "production",
		"DATABASE_URL":            "postgres://postgres:postgres@db:5432/payments?sslmode=require",
		"PAYMENT_PROCESSOR_MODE":  "real",
		"WEBHOOK_ENCRYPTION_KEYS": "1:" + strongProdKey + ",2:" + key2,
	}))
	if err != nil {
		t.Fatalf("Load() keyring error = %v", err)
	}
	if cfg.WebhookEncryptionKeyVersion != 2 || len(cfg.WebhookEncryptionKeys) != 2 {
		t.Fatalf("unexpected keyring active version=%d len=%d", cfg.WebhookEncryptionKeyVersion, len(cfg.WebhookEncryptionKeys))
	}
}

func cloneMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
