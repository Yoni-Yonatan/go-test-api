package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"server/auth"
	"server/models"
	"server/routes"
	"server/store"
	"server/webhook"
)

const (
	listenAddr  = ":8080"
	logFileName = "server.log"
)

func main() {
	// The server is linked as a GUI-subsystem executable because an Application
	// Control policy on this machine refuses to start console-subsystem ones
	// (see AGENT.md). Windows therefore gives the process no console, and every
	// log line would be written into an invalid handle and lost. Borrow the
	// console of the terminal that launched us so the logs are visible again.
	attachToParentConsole()

	logger, closeLog, logPath := newLogger()
	defer closeLog()

	payments := store.NewMemoryStore()
	merchantStore := auth.NewMerchantStore()
	webhookDispatcher := webhook.NewDispatcher(logger)

	// Create default merchant for testing
	defaultMerchant := &models.Merchant{
		ID:           "merchant_001",
		Name:         "Test Merchant",
		APITokenHash: "chapa_test_token_12345", // hashed by the store on insert
		CallbackURL:  "http://localhost:8081/webhook",
		Active:       true,
	}
	merchantStore.Create(defaultMerchant)

	mux := routes.NewRouter(payments, webhookDispatcher, merchantStore, logger)

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           loggingMiddleware(logger, mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	logger.Info("starting payment API server", "addr", srv.Addr, "log_file", logPath)

	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	select {
	case err := <-serveErr:
		// Fail loudly and exit instead of lingering. A previous instance that
		// could not bind used to log the error and then keep waiting for a
		// signal forever, leaving invisible zombie processes behind and making
		// the "port already in use" error look like a silent failure.
		logger.Error("server failed to start", "addr", srv.Addr, "error", err, "hint", bindHint(err))
		closeLog()
		os.Exit(1)
	case <-ctx.Done():
	}

	logger.Info("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown error", "error", err)
	}
	logger.Info("server stopped")
}

// bindHint turns a bind failure into something actionable. The common case in
// this project is a second instance started while an earlier one is still
// listening: the earlier one keeps serving, so the client still gets its 200,
// while the new one dies with a "port in use" error.
func bindHint(err error) string {
	if errors.Is(err, syscall.EADDRINUSE) || strings.Contains(err.Error(), "Only one usage of each socket address") {
		return "port already in use - another server.exe is still running; stop it with stop_server.bat and start this one again"
	}
	return "check that the port is free and that this process is allowed to bind it"
}

// newLogger returns a logger that writes JSON records both to the terminal and
// to server.log next to the executable.
//
// The file is the dependable channel. The server may be started with no console
// at all (double-clicked, scheduled, launched by run_all.bat) where there is
// nowhere for the terminal output to go, and "the logs are invisible" is
// exactly the bug this is meant to avoid.
func newLogger() (*slog.Logger, func(), string) {
	logPath := resolveLogPath()

	out := io.Writer(os.Stdout)
	var logFile *os.File
	if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "warning: cannot open log file %s: %v\n", logPath, err)
	} else {
		logFile = f
		out = io.MultiWriter(os.Stdout, f)
	}

	handler := slog.NewJSONHandler(out, &slog.HandlerOptions{Level: slog.LevelInfo})
	logger := slog.New(handler)

	closeLog := func() {
		if logFile != nil {
			logFile.Close()
		}
	}
	return logger, closeLog, logPath
}

// resolveLogPath keeps the log beside the executable rather than in the
// current directory, so the same file is used no matter which directory the
// server was started from.
func resolveLogPath() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), logFileName)
	}
	return logFileName
}

func loggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		logger.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status   int
	wroteHdr bool
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.wroteHdr = true
	r.ResponseWriter.WriteHeader(code)
}
