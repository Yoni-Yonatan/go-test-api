
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"payment-service/internal/config"
	"payment-service/internal/database"
	"payment-service/internal/id"
	"payment-service/internal/payment"
	"payment-service/internal/security"
	"payment-service/migrations"
)

func main() {
	clientName := flag.String("name", "local-demo-client", "Human-readable name for the registered client")
	allowedHosts := flag.String("allowed-hosts", "", "Comma-separated list of allowed callback hostnames (optional)")
	flag.Parse()

	cfg, err := config.LoadFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pool, err := database.NewPoolWithConfig(ctx, database.PoolConfig{
		DatabaseURL:      cfg.DatabaseURL,
		MaxConns:         cfg.DBMaxConns,
		MinConns:         cfg.DBMinConns,
		AcquireTimeout:   cfg.DBAcquireTimeout,
		StatementTimeout: cfg.DBStatementTimeout,
		LockTimeout:      cfg.DBLockTimeout,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "database error: %v\n", err)
		os.Exit(1)
	}
	defer pool.Close()

	if err := database.RunMigrations(ctx, pool, migrations.FS); err != nil {
		fmt.Fprintf(os.Stderr, "migration error: %v\n", err)
		os.Exit(1)
	}

	keyRing, err := security.NewKeyRing(cfg.WebhookEncryptionKeys, cfg.WebhookEncryptionKeyVersion)
	if err != nil {
		fmt.Fprintf(os.Stderr, "keyring error: %v\n", err)
		os.Exit(1)
	}

	clientID, err := id.New()
	if err != nil {
		fmt.Fprintf(os.Stderr, "uuid error: %v\n", err)
		os.Exit(1)
	}
	rawAPIKey, prefix, keyHash, err := security.GenerateAPIKey()
	if err != nil {
		fmt.Fprintf(os.Stderr, "api key error: %v\n", err)
		os.Exit(1)
	}
	rawSecret, err := security.GenerateWebhookSecret()
	if err != nil {
		fmt.Fprintf(os.Stderr, "webhook secret error: %v\n", err)
		os.Exit(1)
	}
	secretVer, encryptedSecret, err := keyRing.Encrypt([]byte(rawSecret))
	if err != nil {
		fmt.Fprintf(os.Stderr, "encrypt webhook secret error: %v\n", err)
		os.Exit(1)
	}

	var hosts []string
	for _, h := range strings.Split(*allowedHosts, ",") {
		if trimmed := strings.TrimSpace(h); trimmed != "" {
			hosts = append(hosts, trimmed)
		}
	}

	repo := payment.NewPostgresRepositoryWithTimeout(pool, cfg.DBQueryTimeout)
	err = repo.CreateClient(ctx, payment.Client{
		ID:                     clientID,
		Name:                   strings.TrimSpace(*clientName),
		APIKeyPrefix:           prefix,
		APIKeyHash:             keyHash,
		WebhookSecretEncrypted: encryptedSecret,
		WebhookSecretVersion:   secretVer,
		AllowedCallbackHosts:   hosts,
		IsActive:               true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "create client error: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("Registered client successfully (store these credentials safely; they are not retrievable again):")
	fmt.Printf("  CLIENT_ID=%s\n", clientID)
	fmt.Printf("  API_KEY=%s\n", rawAPIKey)
	fmt.Printf("  WEBHOOK_SECRET=%s\n", rawSecret)
	fmt.Printf("  WEBHOOK_SECRET_VERSION=%d\n", secretVer)
}
