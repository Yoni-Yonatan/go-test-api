package auth

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"server/models"
)

type contextKey string

const MerchantContextKey contextKey = "merchant"

func AuthMiddleware(merchantStore *MerchantStore, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Skip auth for health endpoints
			if r.URL.Path == "/health" || r.URL.Path == "/ready" {
				next.ServeHTTP(w, r)
				return
			}

			authHeader := r.Header.Get("Authorization")
			if authHeader == "" {
				logger.Warn("missing authorization header", "path", r.URL.Path)
				http.Error(w, `{"error":"missing authorization header"}`, http.StatusUnauthorized)
				return
			}

			// Expect "Bearer <token>"
			parts := strings.SplitN(authHeader, " ", 2)
			if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
				logger.Warn("invalid authorization header format", "path", r.URL.Path)
				http.Error(w, `{"error":"invalid authorization header format"}`, http.StatusUnauthorized)
				return
			}

			token := parts[1]
			merchant, err := merchantStore.VerifyToken(token)
			if err != nil {
				logger.Warn("invalid API token", "path", r.URL.Path, "error", err)
				http.Error(w, `{"error":"invalid API token"}`, http.StatusUnauthorized)
				return
			}

			// Add merchant to request context
			ctx := r.Context()
			ctx = context.WithValue(ctx, MerchantContextKey, merchant)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func GetMerchantFromContext(r *http.Request) (*models.Merchant, bool) {
	merchant, ok := r.Context().Value(MerchantContextKey).(*models.Merchant)
	return merchant, ok
}