package worker

import (
	"context"
	"errors"
	"testing"

	"payment-service/internal/payment"
)

func TestClassifyOutcomeSafety(t *testing.T) {
	cases := []struct {
		name     string
		res      payment.PaymentResult
		err      error
		want     payment.Status
		wantCode string
	}{
		{
			name: "authoritative success",
			res:  payment.PaymentResult{Status: payment.StatusSucceeded, ProviderReference: "ref_1"},
			err:  nil,
			want: payment.StatusSucceeded,
		},
		{
			name:     "authoritative decline",
			res:      payment.PaymentResult{Status: payment.StatusFailed, FailureCode: "card_declined", FailureReason: "declined"},
			err:      payment.ErrProcessorDeclined,
			want:     payment.StatusFailed,
			wantCode: "card_declined",
		},
		{
			name:     "timeout becomes unknown not failed",
			res:      payment.PaymentResult{},
			err:      context.DeadlineExceeded,
			want:     payment.StatusUnknown,
			wantCode: "processing_timeout",
		},
		{
			name:     "unclassified network error becomes unknown not failed",
			res:      payment.PaymentResult{},
			err:      errors.New("connection reset by peer"),
			want:     payment.StatusUnknown,
			wantCode: "ambiguous_processor_error",
		},
		{
			name:     "missing confirmation without error becomes unknown",
			res:      payment.PaymentResult{},
			err:      nil,
			want:     payment.StatusUnknown,
			wantCode: "ambiguous_result",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, code, _ := classifyOutcome(tc.res, tc.err)
			if got != tc.want {
				t.Fatalf("classifyOutcome() status = %s, want %s", got, tc.want)
			}
			if tc.wantCode != "" {
				if code == nil || *code != tc.wantCode {
					t.Fatalf("classifyOutcome() code = %v, want %q", code, tc.wantCode)
				}
			}
		})
	}
}
