package payment

import (
	"log/slog"
	"testing"
)

// A declined card is logged at INFO or WARN. ERROR is for what an operator
// must act on.
func TestPaymentError_LogLevel(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  PaymentError
		want slog.Level
	}{
		{"declined with a code", PaymentError{Card: true, DeclineCode: "insufficient_funds"}, slog.LevelInfo},
		{"the bank wants the customer to confirm", PaymentError{Card: true, DeclineCode: "authentication_required"}, slog.LevelInfo},
		{"declined with no code", PaymentError{Card: true}, slog.LevelWarn},
		{"an invalid request", PaymentError{Message: "No such customer"}, slog.LevelError},
		{"an unknown outcome", PaymentError{Unknown: true}, slog.LevelError},
	} {
		if got := tc.err.LogLevel(); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}
