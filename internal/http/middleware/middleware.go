package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"payment-service/internal/id"
	"payment-service/internal/metrics"
	"payment-service/internal/payment"
	"payment-service/internal/security"
)

type ctxKey int

const (
	requestIDKey ctxKey = iota + 1
	requestReceivedAtKey
	clientKey
	loggerKey
)

// RequestIDFromContext returns the generated request UUID attached to ctx.
func RequestIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(requestIDKey).(string)
	return v
}

// RequestReceivedAtFromContext returns the UTC timestamp captured at HTTP entry.
func RequestReceivedAtFromContext(ctx context.Context) time.Time {
	v, _ := ctx.Value(requestReceivedAtKey).(time.Time)
	return v
}

// ClientFromContext returns the authenticated payment.Client stored by AuthenticateClient.
func ClientFromContext(ctx context.Context) (payment.Client, bool) {
	v, ok := ctx.Value(clientKey).(payment.Client)
	return v, ok
}

// LoggerFromContext returns the request-scoped slog.Logger.
func LoggerFromContext(ctx context.Context) *slog.Logger {
	if v, ok := ctx.Value(loggerKey).(*slog.Logger); ok && v != nil {
		return v
	}
	return slog.Default()
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (sr *statusRecorder) WriteHeader(code int) {
	if sr.wroteHeader {
		return
	}
	sr.status = code
	sr.wroteHeader = true
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(p []byte) (int, error) {
	if !sr.wroteHeader {
		sr.WriteHeader(http.StatusOK)
	}
	return sr.ResponseWriter.Write(p)
}

// RequestContext assigns a fresh request_id, sets defensive HTTP security headers,
// recovers panics safely, emits structured access logs, and records HTTP metrics.
func RequestContext(baseLogger *slog.Logger, reg *metrics.Registry) func(http.Handler) http.Handler {
	if baseLogger == nil {
		baseLogger = slog.Default()
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			receivedAt := time.Now().UTC()
			reqID, err := id.New()
			if err != nil {
				reqID = "req-id-unavailable"
			}

			w.Header().Set("X-Request-ID", reqID)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Cache-Control", "no-store")

			reqLogger := baseLogger.With(slog.String("request_id", reqID))

			ctx := context.WithValue(r.Context(), requestIDKey, reqID)
			ctx = context.WithValue(ctx, requestReceivedAtKey, receivedAt)
			ctx = context.WithValue(ctx, loggerKey, reqLogger)

			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			defer func() {
				if recErr := recover(); recErr != nil {
					reqLogger.Error("panic recovered in http handler",
						slog.Any("panic", recErr),
						slog.String("stack", string(debug.Stack())),
					)
					if !rec.wroteHeader {
						writeJSONError(rec, http.StatusInternalServerError, "internal_error", "an internal error occurred", reqID)
					}
				}
				elapsed := time.Since(receivedAt)
				routeLabel := normalizeRouteLabel(r)
				reg.ObserveHTTPRequest(r.Method, routeLabel, rec.status, elapsed)

				fields := []any{
					slog.String("method", r.Method),
					slog.String("route", routeLabel),
					slog.Int("status", rec.status),
					slog.Int64("duration_ms", elapsed.Milliseconds()),
				}
				if client, ok := ClientFromContext(ctx); ok {
					fields = append(fields, slog.String("client_id", client.ID))
				}
				reqLogger.Info("http request completed", fields...)
			}()

			next.ServeHTTP(rec, r.WithContext(ctx))
		})
	}
}

func normalizeRouteLabel(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}
	return r.URL.Path
}

// AuthenticateClient validates Bearer / X-API-Key credentials in constant time without
// ever leaking credential material or distinguishing missing prefixes from wrong secrets.
func AuthenticateClient(repo payment.Repository) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqID := RequestIDFromContext(r.Context())
			rawKey := extractAPIKey(r)
			if rawKey == "" {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid or missing client credentials", reqID)
				return
			}

			prefix, err := security.ExtractAPIKeyPrefix(rawKey)
			if err != nil {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid or missing client credentials", reqID)
				return
			}

			client, err := repo.FindClientByAPIKeyPrefix(r.Context(), prefix)
			if err != nil {
				if !errors.Is(err, payment.ErrUnauthorizedClient) {
					LoggerFromContext(r.Context()).Error("client lookup failed", slog.String("error", err.Error()))
				}
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid or missing client credentials", reqID)
				return
			}

			if !client.IsActive || !security.VerifyAPIKey(rawKey, client.APIKeyHash) {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid or missing client credentials", reqID)
				return
			}

			ctx := context.WithValue(r.Context(), clientKey, client)
			ctx = context.WithValue(ctx, loggerKey, LoggerFromContext(ctx).With(slog.String("client_id", client.ID)))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func extractAPIKey(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if apiKey := strings.TrimSpace(r.Header.Get("X-API-Key")); apiKey != "" {
		return apiKey
	}
	return ""
}

type jsonErrEnvelope struct {
	Error struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id,omitempty"`
	} `json:"error"`
}

func writeJSONError(w http.ResponseWriter, status int, code, message, reqID string) {
	var env jsonErrEnvelope
	env.Error.Code = code
	env.Error.Message = message
	env.Error.RequestID = reqID
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(env)
}
