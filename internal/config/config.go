package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"payment-service/internal/security"
)

const (
	EnvDevelopment = "development"
	EnvTest        = "test"
	EnvProduction  = "production"

	ProcessorModeMock = "mock"
	ProcessorModeReal = "real"
)

// DefaultDevelopmentEncryptionKey is used ONLY when APP_ENV is development or test and no key is supplied.
const DefaultDevelopmentEncryptionKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// Config captures validated application settings loaded from environment variables.
type Config struct {
	AppEnv                      string
	HTTPAddr                    string
	MaxPaymentBodyBytes         int64
	RequireIdempotencyKey       bool
	DatabaseURL                 string
	DBMaxConns                  int32
	DBMinConns                  int32
	DBAcquireTimeout            time.Duration
	DBQueryTimeout              time.Duration
	DBStatementTimeout          time.Duration
	DBLockTimeout               time.Duration
	DBAllowInsecureSSL          bool
	WebhookEncryptionKey        []byte
	WebhookEncryptionKeys       map[int16][]byte
	WebhookEncryptionKeyVersion int16

	PaymentWorkerCount      int
	PaymentPollInterval     time.Duration
	PaymentJobLease         time.Duration
	PaymentProcessorTimeout time.Duration
	PaymentProcessorMode    string
	PaymentMockMinDuration  time.Duration
	PaymentMockMaxDuration  time.Duration

	WebhookWorkerCount         int
	WebhookPollInterval        time.Duration
	WebhookJobLease            time.Duration
	WebhookHTTPTimeout         time.Duration
	WebhookMaxAttempts         int
	WebhookBaseBackoff         time.Duration
	WebhookMaxBackoff          time.Duration
	WebhookAllowInsecureHTTP   bool
	WebhookAllowPrivateIPs     bool
	WebhookCaptureResponseBody bool

	RateLimitUnauthRPS   float64
	RateLimitUnauthBurst int
	RateLimitClientRPS   float64
	RateLimitClientBurst int
	TrustedProxies       []netip.Prefix

	MetricsEnabled     bool
	MetricsBearerToken string

	ShutdownTimeout time.Duration
}

// LoadFromEnv reads configuration from OS environment variables and validates safety invariants.
func LoadFromEnv() (Config, error) {
	return Load(os.LookupEnv)
}

// Load parses and validates configuration using the supplied lookup function (facilitating unit tests).
func Load(lookup func(string) (string, bool)) (Config, error) {
	get := func(key, fallback string) string {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return fallback
	}

	appEnv := strings.ToLower(get("APP_ENV", EnvDevelopment))
	cfg := Config{
		AppEnv:                     appEnv,
		HTTPAddr:                   get("HTTP_ADDR", ":8080"),
		MaxPaymentBodyBytes:        64 * 1024,
		RequireIdempotencyKey:      appEnv == EnvProduction,
		DatabaseURL:                get("DATABASE_URL", ""),
		DBMaxConns:                 25,
		DBMinConns:                 4,
		DBAcquireTimeout:           3 * time.Second,
		DBQueryTimeout:             5 * time.Second,
		DBStatementTimeout:         10 * time.Second,
		DBLockTimeout:              3 * time.Second,
		PaymentWorkerCount:         4,
		PaymentPollInterval:        100 * time.Millisecond,
		PaymentJobLease:            30 * time.Second,
		PaymentProcessorTimeout:    12 * time.Second,
		PaymentProcessorMode:       strings.ToLower(get("PAYMENT_PROCESSOR_MODE", ProcessorModeMock)),
		PaymentMockMinDuration:     4100 * time.Millisecond,
		PaymentMockMaxDuration:     4800 * time.Millisecond,
		WebhookWorkerCount:         4,
		WebhookPollInterval:        100 * time.Millisecond,
		WebhookJobLease:            30 * time.Second,
		WebhookHTTPTimeout:         5 * time.Second,
		WebhookMaxAttempts:         5,
		WebhookBaseBackoff:         1 * time.Second,
		WebhookMaxBackoff:          60 * time.Second,
		WebhookCaptureResponseBody: true,
		RateLimitUnauthRPS:         20,
		RateLimitUnauthBurst:       40,
		RateLimitClientRPS:         50,
		RateLimitClientBurst:       100,
		MetricsEnabled:             true,
		MetricsBearerToken:         get("METRICS_BEARER_TOKEN", ""),
		ShutdownTimeout:            15 * time.Second,
	}

	var err error
	if cfg.MaxPaymentBodyBytes, err = parsePositiveInt64(lookup, "MAX_PAYMENT_BODY_BYTES", cfg.MaxPaymentBodyBytes); err != nil {
		return Config{}, err
	}
	if cfg.RequireIdempotencyKey, err = parseBool(lookup, "REQUIRE_IDEMPOTENCY_KEY", cfg.RequireIdempotencyKey); err != nil {
		return Config{}, err
	}
	var dbMax, dbMin int
	if dbMax, err = parsePositiveInt(lookup, "DB_MAX_CONNS", int(cfg.DBMaxConns)); err != nil {
		return Config{}, err
	}
	cfg.DBMaxConns = int32(dbMax)
	if dbMin, err = parseNonNegativeInt(lookup, "DB_MIN_CONNS", int(cfg.DBMinConns)); err != nil {
		return Config{}, err
	}
	cfg.DBMinConns = int32(dbMin)
	if cfg.DBAcquireTimeout, err = parsePositiveDuration(lookup, "DB_ACQUIRE_TIMEOUT", cfg.DBAcquireTimeout); err != nil {
		return Config{}, err
	}
	if cfg.DBQueryTimeout, err = parsePositiveDuration(lookup, "DB_QUERY_TIMEOUT", cfg.DBQueryTimeout); err != nil {
		return Config{}, err
	}
	if cfg.DBStatementTimeout, err = parsePositiveDuration(lookup, "DB_STATEMENT_TIMEOUT", cfg.DBStatementTimeout); err != nil {
		return Config{}, err
	}
	if cfg.DBLockTimeout, err = parsePositiveDuration(lookup, "DB_LOCK_TIMEOUT", cfg.DBLockTimeout); err != nil {
		return Config{}, err
	}
	if cfg.DBAllowInsecureSSL, err = parseBool(lookup, "DB_ALLOW_INSECURE_SSL", false); err != nil {
		return Config{}, err
	}
	if cfg.PaymentWorkerCount, err = parsePositiveInt(lookup, "PAYMENT_WORKER_COUNT", cfg.PaymentWorkerCount); err != nil {
		return Config{}, err
	}
	if cfg.PaymentPollInterval, err = parsePositiveDuration(lookup, "PAYMENT_POLL_INTERVAL", cfg.PaymentPollInterval); err != nil {
		return Config{}, err
	}
	if cfg.PaymentJobLease, err = parsePositiveDuration(lookup, "PAYMENT_JOB_LEASE", cfg.PaymentJobLease); err != nil {
		return Config{}, err
	}
	if cfg.PaymentProcessorTimeout, err = parsePositiveDuration(lookup, "PAYMENT_PROCESSOR_TIMEOUT", cfg.PaymentProcessorTimeout); err != nil {
		return Config{}, err
	}
	if cfg.PaymentMockMinDuration, err = parsePositiveDuration(lookup, "PAYMENT_MOCK_MIN_DURATION", cfg.PaymentMockMinDuration); err != nil {
		return Config{}, err
	}
	if cfg.PaymentMockMaxDuration, err = parsePositiveDuration(lookup, "PAYMENT_MOCK_MAX_DURATION", cfg.PaymentMockMaxDuration); err != nil {
		return Config{}, err
	}
	if cfg.WebhookWorkerCount, err = parsePositiveInt(lookup, "WEBHOOK_WORKER_COUNT", cfg.WebhookWorkerCount); err != nil {
		return Config{}, err
	}
	if cfg.WebhookPollInterval, err = parsePositiveDuration(lookup, "WEBHOOK_POLL_INTERVAL", cfg.WebhookPollInterval); err != nil {
		return Config{}, err
	}
	if cfg.WebhookJobLease, err = parsePositiveDuration(lookup, "WEBHOOK_JOB_LEASE", cfg.WebhookJobLease); err != nil {
		return Config{}, err
	}
	if cfg.WebhookHTTPTimeout, err = parsePositiveDuration(lookup, "WEBHOOK_HTTP_TIMEOUT", cfg.WebhookHTTPTimeout); err != nil {
		return Config{}, err
	}
	if cfg.WebhookMaxAttempts, err = parsePositiveInt(lookup, "WEBHOOK_MAX_ATTEMPTS", cfg.WebhookMaxAttempts); err != nil {
		return Config{}, err
	}
	if cfg.WebhookBaseBackoff, err = parsePositiveDuration(lookup, "WEBHOOK_BASE_BACKOFF", cfg.WebhookBaseBackoff); err != nil {
		return Config{}, err
	}
	if cfg.WebhookMaxBackoff, err = parsePositiveDuration(lookup, "WEBHOOK_MAX_BACKOFF", cfg.WebhookMaxBackoff); err != nil {
		return Config{}, err
	}
	if cfg.WebhookAllowInsecureHTTP, err = parseBool(lookup, "WEBHOOK_ALLOW_INSECURE_HTTP", false); err != nil {
		return Config{}, err
	}
	if cfg.WebhookAllowPrivateIPs, err = parseBool(lookup, "WEBHOOK_ALLOW_PRIVATE_IPS", false); err != nil {
		return Config{}, err
	}
	if cfg.WebhookCaptureResponseBody, err = parseBool(lookup, "WEBHOOK_CAPTURE_RESPONSE_BODY", true); err != nil {
		return Config{}, err
	}
	if cfg.RateLimitUnauthRPS, err = parsePositiveFloat(lookup, "RATE_LIMIT_UNAUTH_RPS", cfg.RateLimitUnauthRPS); err != nil {
		return Config{}, err
	}
	if cfg.RateLimitUnauthBurst, err = parsePositiveInt(lookup, "RATE_LIMIT_UNAUTH_BURST", cfg.RateLimitUnauthBurst); err != nil {
		return Config{}, err
	}
	if cfg.RateLimitClientRPS, err = parsePositiveFloat(lookup, "RATE_LIMIT_CLIENT_RPS", cfg.RateLimitClientRPS); err != nil {
		return Config{}, err
	}
	if cfg.RateLimitClientBurst, err = parsePositiveInt(lookup, "RATE_LIMIT_CLIENT_BURST", cfg.RateLimitClientBurst); err != nil {
		return Config{}, err
	}
	if cfg.TrustedProxies, err = parseCIDRList(get("TRUSTED_PROXIES", "")); err != nil {
		return Config{}, err
	}
	if cfg.MetricsEnabled, err = parseBool(lookup, "METRICS_ENABLED", true); err != nil {
		return Config{}, err
	}
	if cfg.ShutdownTimeout, err = parsePositiveDuration(lookup, "SHUTDOWN_TIMEOUT", cfg.ShutdownTimeout); err != nil {
		return Config{}, err
	}

	rawEncKey := get("WEBHOOK_ENCRYPTION_KEY", "")
	rawEncKeys := get("WEBHOOK_ENCRYPTION_KEYS", "")
	if rawEncKey == "" && rawEncKeys == "" && cfg.AppEnv != EnvProduction {
		rawEncKey = DefaultDevelopmentEncryptionKey
	}
	activeVerInt, err := parseNonNegativeInt(lookup, "WEBHOOK_ENCRYPTION_KEY_VERSION", 0)
	if err != nil {
		return Config{}, err
	}
	keyMap, activeVer, err := security.ParseEncryptionKeyRing(rawEncKey, rawEncKeys, int16(activeVerInt))
	if err != nil {
		return Config{}, fmt.Errorf("webhook encryption keys: %w", err)
	}
	cfg.WebhookEncryptionKeys = keyMap
	cfg.WebhookEncryptionKeyVersion = activeVer
	cfg.WebhookEncryptionKey = keyMap[activeVer]

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate enforces structural, timing, pool-budget, and production-security invariants.
func (c Config) Validate() error {
	switch c.AppEnv {
	case EnvDevelopment, EnvTest, EnvProduction:
	default:
		return fmt.Errorf("invalid APP_ENV %q", c.AppEnv)
	}
	if strings.TrimSpace(c.DatabaseURL) == "" {
		return errors.New("DATABASE_URL is required")
	}
	if len(c.WebhookEncryptionKey) != security.EncryptionKeyLen {
		return errors.New("WEBHOOK_ENCRYPTION_KEY must be 32 bytes")
	}
	minBudget := int32(c.PaymentWorkerCount + c.WebhookWorkerCount + 4)
	if c.DBMaxConns < minBudget {
		return fmt.Errorf("DB_MAX_CONNS (%d) must be >= PAYMENT_WORKER_COUNT + WEBHOOK_WORKER_COUNT + 4 (%d)", c.DBMaxConns, minBudget)
	}
	if c.DBMinConns > c.DBMaxConns {
		return fmt.Errorf("DB_MIN_CONNS (%d) cannot exceed DB_MAX_CONNS (%d)", c.DBMinConns, c.DBMaxConns)
	}
	if c.PaymentProcessorTimeout <= 5*time.Second {
		return errors.New("PAYMENT_PROCESSOR_TIMEOUT must exceed 5s to accommodate the 4-5s processing requirement")
	}
	if c.PaymentJobLease <= c.PaymentProcessorTimeout {
		return errors.New("PAYMENT_JOB_LEASE must exceed PAYMENT_PROCESSOR_TIMEOUT")
	}
	if c.PaymentMockMinDuration > c.PaymentMockMaxDuration {
		return errors.New("PAYMENT_MOCK_MIN_DURATION cannot exceed PAYMENT_MOCK_MAX_DURATION")
	}
	if c.WebhookJobLease <= c.WebhookHTTPTimeout {
		return errors.New("WEBHOOK_JOB_LEASE must exceed WEBHOOK_HTTP_TIMEOUT")
	}
	if c.WebhookBaseBackoff > c.WebhookMaxBackoff {
		return errors.New("WEBHOOK_BASE_BACKOFF cannot exceed WEBHOOK_MAX_BACKOFF")
	}
	switch c.PaymentProcessorMode {
	case ProcessorModeMock, ProcessorModeReal:
	default:
		return fmt.Errorf("invalid PAYMENT_PROCESSOR_MODE %q", c.PaymentProcessorMode)
	}

	if c.AppEnv == EnvProduction {
		if c.WebhookAllowInsecureHTTP {
			return errors.New("WEBHOOK_ALLOW_INSECURE_HTTP cannot be enabled in production")
		}
		if c.WebhookAllowPrivateIPs {
			return errors.New("WEBHOOK_ALLOW_PRIVATE_IPS cannot be enabled in production")
		}
		if c.PaymentProcessorMode == ProcessorModeMock {
			return errors.New("PAYMENT_PROCESSOR_MODE=mock cannot be used in production")
		}
		for ver, k := range c.WebhookEncryptionKeys {
			if security.IsWeakEncryptionKey(k, DefaultDevelopmentEncryptionKey) {
				return fmt.Errorf("encryption key version %d uses a weak or known example/default key forbidden in production", ver)
			}
		}
		if !c.DBAllowInsecureSSL && hasInsecureDBSSL(c.DatabaseURL) {
			return errors.New("DATABASE_URL uses sslmode=disable in production; enable TLS or explicitly set DB_ALLOW_INSECURE_SSL=true")
		}
	}
	return nil
}

func hasInsecureDBSSL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err == nil {
		sslMode := strings.ToLower(strings.TrimSpace(u.Query().Get("sslmode")))
		if sslMode == "disable" || sslMode == "allow" {
			return true
		}
	}
	return strings.Contains(strings.ToLower(rawURL), "sslmode=disable")
}

func parsePositiveInt(lookup func(string) (string, bool), key string, fallback int) (int, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return n, nil
}

func parseNonNegativeInt(lookup func(string) (string, bool), key string, fallback int) (int, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", key)
	}
	return n, nil
}

func parsePositiveInt64(lookup func(string) (string, bool), key string, fallback int64) (int64, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return n, nil
}

func parsePositiveFloat(lookup func(string) (string, bool), key string, fallback float64) (float64, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive number", key)
	}
	return n, nil
}

func parsePositiveDuration(lookup func(string) (string, bool), key string, fallback time.Duration) (time.Duration, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", key)
	}
	return d, nil
}

func parseBool(lookup func(string) (string, bool), key string, fallback bool) (bool, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	b, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean", key)
	}
	return b, nil
}

func parseCIDRList(raw string) ([]netip.Prefix, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []netip.Prefix
	for _, item := range strings.Split(raw, ",") {
		part := strings.TrimSpace(item)
		if part == "" {
			continue
		}
		if p, err := netip.ParsePrefix(part); err == nil {
			out = append(out, p)
			continue
		}
		if addr, err := netip.ParseAddr(part); err == nil {
			bits := 32
			if addr.Is6() {
				bits = 128
			}
			out = append(out, netip.PrefixFrom(addr, bits))
			continue
		}
		return nil, fmt.Errorf("TRUSTED_PROXIES contains invalid IP/CIDR %q", part)
	}
	return out, nil
}
