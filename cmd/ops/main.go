package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"payment-service/internal/config"
	"payment-service/internal/database"
	"payment-service/internal/id"
	"payment-service/internal/payment"
	"payment-service/internal/security"
	"payment-service/internal/webhook"
	"payment-service/migrations"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	cfg, err := config.LoadFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := database.NewPoolWithConfig(ctx, database.PoolConfig{
		DatabaseURL:      cfg.DatabaseURL,
		MaxConns:         cfg.DBMaxConns,
		MinConns:         1,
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

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	payRepo := payment.NewPostgresRepositoryWithTimeout(pool, cfg.DBQueryTimeout)
	whRepo := webhook.NewPostgresRepositoryWithTimeout(pool, cfg.DBQueryTimeout)
	paySvc := payment.NewServiceWithOptions(payRepo, nil, logger, payment.ServiceOptions{
		WebhookMaxAttempts: cfg.WebhookMaxAttempts,
	})

	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "list-unknown":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		limit := fs.Int("limit", 50, "Maximum rows to return")
		_ = fs.Parse(args)
		items, err := payRepo.ListUnknownPayments(ctx, *limit)
		mustJSON(items, err)

	case "list-expired-jobs":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		limit := fs.Int("limit", 50, "Maximum rows to return")
		_ = fs.Parse(args)
		items, err := payRepo.ListExpiredJobs(ctx, *limit)
		mustJSON(items, err)

	case "list-failed-webhooks":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		limit := fs.Int("limit", 50, "Maximum rows to return")
		_ = fs.Parse(args)
		items, err := whRepo.ListFailedEvents(ctx, *limit)
		mustJSON(items, err)

	case "inspect-payment":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		pid := fs.String("payment-id", "", "Payment UUID")
		_ = fs.Parse(args)
		parsed, err := id.Parse(*pid)
		if err != nil {
			exitErr("invalid --payment-id")
		}
		tl, err := payRepo.GetPaymentByIDAdmin(ctx, parsed)
		mustJSON(tl, err)

	case "reconcile":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		pid := fs.String("payment-id", "", "Unknown payment UUID")
		outcomeStr := fs.String("outcome", "", "Authoritative outcome: succeeded or failed")
		provRef := fs.String("provider-ref", "", "Authoritative provider transaction reference")
		failCode := fs.String("failure-code", "", "Failure code (when outcome=failed)")
		reason := fs.String("reason", "", "Mandatory audit reason")
		operator := fs.String("operator", os.Getenv("OPERATOR_ID"), "Operator identifier")
		_ = fs.Parse(args)

		parsed, err := id.Parse(*pid)
		if err != nil {
			exitErr("invalid --payment-id")
		}
		op := requireOperator(*operator, *reason)
		outcome := payment.Status(strings.ToLower(strings.TrimSpace(*outcomeStr)))
		if outcome != payment.StatusSucceeded && outcome != payment.StatusFailed {
			exitErr("--outcome must be 'succeeded' or 'failed'")
		}
		var provPtr, codePtr, reasonPtr *string
		if strings.TrimSpace(*provRef) != "" {
			v := strings.TrimSpace(*provRef)
			provPtr = &v
		}
		if outcome == payment.StatusFailed {
			c := strings.TrimSpace(*failCode)
			if c == "" {
				c = "reconciled_failed"
			}
			codePtr = &c
			r := strings.TrimSpace(*reason)
			reasonPtr = &r
		}
		err = paySvc.ReconcileUnknownAudited(ctx, parsed, outcome, provPtr, codePtr, reasonPtr, op, strings.TrimSpace(*reason))
		mustJSON(map[string]string{"status": "reconciled", "payment_id": parsed, "outcome": string(outcome)}, err)

	case "retry-webhook":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		eid := fs.String("event-id", "", "Failed webhook event UUID")
		extra := fs.Int("extra-attempts", 3, "Additional retry attempts to grant")
		reason := fs.String("reason", "", "Mandatory audit reason")
		operator := fs.String("operator", os.Getenv("OPERATOR_ID"), "Operator identifier")
		_ = fs.Parse(args)

		parsed, err := id.Parse(*eid)
		if err != nil {
			exitErr("invalid --event-id")
		}
		op := requireOperator(*operator, *reason)
		err = whRepo.RetryFailedEventAudited(ctx, parsed, *extra, op, strings.TrimSpace(*reason))
		mustJSON(map[string]any{"status": "requeued", "event_id": parsed, "extra_attempts": *extra}, err)

	case "rotate-api-key":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		cid := fs.String("client-id", "", "Client UUID")
		label := fs.String("label", "rotated", "Key label")
		ttlHours := fs.Int("ttl-hours", 0, "Optional expiration in hours (0 = no expiry)")
		reason := fs.String("reason", "", "Mandatory audit reason")
		operator := fs.String("operator", os.Getenv("OPERATOR_ID"), "Operator identifier")
		_ = fs.Parse(args)

		parsed, err := id.Parse(*cid)
		if err != nil {
			exitErr("invalid --client-id")
		}
		op := requireOperator(*operator, *reason)
		rawKey, prefix, hash, err := security.GenerateAPIKey()
		if err != nil {
			exitErr(err.Error())
		}
		var expiresAt *time.Time
		if *ttlHours > 0 {
			t := time.Now().UTC().Add(time.Duration(*ttlHours) * time.Hour)
			expiresAt = &t
		}
		err = payRepo.AddClientAPIKey(ctx, parsed, prefix, hash, *label, expiresAt, op, strings.TrimSpace(*reason))
		mustJSON(map[string]any{
			"client_id":      parsed,
			"api_key_prefix": prefix,
			"api_key":        rawKey,
			"expires_at":     expiresAt,
		}, err)

	case "revoke-api-key":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		prefix := fs.String("prefix", "", "API key prefix to revoke")
		reason := fs.String("reason", "", "Mandatory audit reason")
		operator := fs.String("operator", os.Getenv("OPERATOR_ID"), "Operator identifier")
		_ = fs.Parse(args)

		if strings.TrimSpace(*prefix) == "" {
			exitErr("--prefix is required")
		}
		op := requireOperator(*operator, *reason)
		err := payRepo.RevokeClientAPIKey(ctx, strings.TrimSpace(*prefix), op, strings.TrimSpace(*reason))
		mustJSON(map[string]string{"status": "revoked", "api_key_prefix": strings.TrimSpace(*prefix)}, err)

	case "rotate-encryption-keys":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		reason := fs.String("reason", "", "Mandatory audit reason")
		operator := fs.String("operator", os.Getenv("OPERATOR_ID"), "Operator identifier")
		_ = fs.Parse(args)
		op := requireOperator(*operator, *reason)

		kr, err := security.NewKeyRing(cfg.WebhookEncryptionKeys, cfg.WebhookEncryptionKeyVersion)
		if err != nil {
			exitErr(err.Error())
		}
		clients, err := payRepo.ListClientsForKeyRotation(ctx, kr.CurrentVersion())
		if err != nil {
			exitErr(err.Error())
		}
		rotated := 0
		for _, c := range clients {
			plain, decErr := kr.Decrypt(c.WebhookSecretVersion, c.WebhookSecretEncrypted)
			if decErr != nil {
				exitErr(fmt.Sprintf("decrypt client %s secret (v%d): %v", c.ID, c.WebhookSecretVersion, decErr))
			}
			newVer, newCiphertext, encErr := kr.Encrypt(plain)
			if encErr != nil {
				exitErr(encErr.Error())
			}
			if updErr := payRepo.UpdateClientEncryptedSecret(ctx, c.ID, newVer, newCiphertext, op, strings.TrimSpace(*reason)); updErr != nil {
				exitErr(updErr.Error())
			}
			rotated++
		}
		mustJSON(map[string]any{"rotated_clients": rotated, "active_version": kr.CurrentVersion()}, nil)

	default:
		printUsage()
		os.Exit(2)
	}
}

func requireOperator(op, reason string) string {
	trimmedOp := strings.TrimSpace(op)
	trimmedReason := strings.TrimSpace(reason)
	if trimmedOp == "" {
		exitErr("--operator (or OPERATOR_ID env var) is required for audited operations")
	}
	if trimmedReason == "" {
		exitErr("--reason is required for operator audit trail")
	}
	return trimmedOp
}

func mustJSON(v any, err error) {
	if err != nil {
		if errors.Is(err, payment.ErrPaymentNotFound) || errors.Is(err, webhook.ErrEventNotFound) {
			exitErr(err.Error())
		}
		exitErr(err.Error())
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func exitErr(msg string) {
	fmt.Fprintf(os.Stderr, "error: %s\n", msg)
	os.Exit(1)
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `Usage: ops <command> [flags]
Commands:
  list-unknown          List payments in 'unknown' state
  list-expired-jobs     List expired or reconcile-required payment_jobs
  list-failed-webhooks  List exhausted failed webhook_events
  inspect-payment       Inspect full timeline for --payment-id
  reconcile             Resolve an unknown payment (succeeded|failed) with audit log
  retry-webhook         Re-queue a failed webhook event with audit log
  rotate-api-key        Issue an overlapping API key for a client
  revoke-api-key        Revoke a client API key by prefix
  rotate-encryption-keys Re-encrypt client webhook secrets to active key version`)
}
