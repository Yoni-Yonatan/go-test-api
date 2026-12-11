package payment

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCanTransitionStateMachine(t *testing.T) {
	valid := [][2]Status{
		{StatusPending, StatusProcessing},
		{StatusProcessing, StatusSucceeded},
		{StatusProcessing, StatusFailed},
		{StatusProcessing, StatusUnknown},
		{StatusUnknown, StatusSucceeded},
		{StatusUnknown, StatusFailed},
	}
	for _, pair := range valid {
		if !CanTransition(pair[0], pair[1]) {
			t.Errorf("expected transition %s -> %s to be valid", pair[0], pair[1])
		}
	}

	invalid := [][2]Status{
		{StatusPending, StatusSucceeded},
		{StatusPending, StatusFailed},
		{StatusPending, StatusUnknown},
		{StatusUnknown, StatusProcessing}, // Must reconcile, never blindly re-charge.
		{StatusSucceeded, StatusFailed},
		{StatusSucceeded, StatusProcessing},
		{StatusFailed, StatusSucceeded},
		{StatusFailed, StatusProcessing},
	}
	for _, pair := range invalid {
		if CanTransition(pair[0], pair[1]) {
			t.Errorf("expected transition %s -> %s to be invalid", pair[0], pair[1])
		}
	}
}

func TestConfigurableMockProcessorTimingAndContextCancellation(t *testing.T) {
	proc, err := NewConfigurableMockProcessor(MockProcessorConfig{
		MinDuration: 60 * time.Millisecond,
		MaxDuration: 90 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewConfigurableMockProcessor() error = %v", err)
	}

	p := Payment{
		ID:              "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		ClientReference: "ORDER-1",
		Amount:          2000,
		Currency:        "ETB",
	}

	start := time.Now()
	res, err := proc.Process(context.Background(), p)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Process() error = %v", err)
	}
	if res.Status != StatusSucceeded {
		t.Fatalf("Status = %s, want %s", res.Status, StatusSucceeded)
	}
	if elapsed < 55*time.Millisecond {
		t.Fatalf("elapsed = %v, expected at least ~60ms", elapsed)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	res, err = proc.Process(ctx, p)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if res.Status != StatusUnknown {
		t.Fatalf("timeout status = %s, want %s", res.Status, StatusUnknown)
	}
}
