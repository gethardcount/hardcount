package payment

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// TestDeclineCodeToOperatorMessage_CuratedCodes asserts the high-traffic
// codes resolve to their curated phrasings rather than the awkward
// title-case fallback. These are the codes operators see most often
// in production; their text is part of the customer-support surface
// and shouldn't drift accidentally.
func TestDeclineCodeToOperatorMessage_CuratedCodes(t *testing.T) {
	cases := map[string]string{
		"insufficient_funds": "Insufficient funds.",
		"expired_card":       "The card has expired.",
		"do_not_honor":       "The card was declined by the issuer.",
		"lost_card":          "The card has been reported lost. The customer should contact their bank.",
		"stolen_card":        "The card has been reported stolen. The customer should contact their bank.",
		"incorrect_cvc":      "The security code is incorrect.",
		"card_declined":      "The card was declined by the issuer.",
		"testmode_decline":   "Test card declined as expected.",
	}
	for code, want := range cases {
		t.Run(code, func(t *testing.T) {
			got := declineCodeToOperatorMessage(code)
			if got != want {
				t.Errorf("declineCodeToOperatorMessage(%q) = %q, want %q", code, got, want)
			}
		})
	}
}

// TestDeclineCodeToOperatorMessage_UnknownFallsBackToTitleCase asserts
// the title-case fallback fires for codes Stripe might add later that
// aren't in our curated map. The fallback's job is to keep the path
// readable without a curated entry.
func TestDeclineCodeToOperatorMessage_UnknownFallsBackToTitleCase(t *testing.T) {
	got := declineCodeToOperatorMessage("future_unknown_reason")
	want := "Future unknown reason."
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestHumanizeDeclineCode: underscores become spaces and the first letter is
// upper-cased, for any code Stripe sends, a leading "_" included.
func TestHumanizeDeclineCode(t *testing.T) {
	for code, want := range map[string]string{
		"_x":    " x",
		"x":     "X",
		"a_b_c": "A b c",
		"":      "",
	} {
		if got := humanizeDeclineCode(code); got != want {
			t.Errorf("humanizeDeclineCode(%q) = %q, want %q", code, got, want)
		}
	}
}

// TestDeclineCodeToOperatorMessage_EmptyReturnsEmpty asserts the empty
// string short-circuits — caller decides what to do (typically falls
// back to the "Payment provider rejected" generic message).
func TestDeclineCodeToOperatorMessage_EmptyReturnsEmpty(t *testing.T) {
	if got := declineCodeToOperatorMessage(""); got != "" {
		t.Errorf("expected empty, got %q", got)
	}
}

// TestPaymentError_OperatorSafeMessage_UsesCuratedMap asserts the
// PaymentError integration: when DeclineCode is set, the message
// flows through declineCodeToOperatorMessage. Catches regressions
// where someone reverts to the title-case-only path.
func TestPaymentError_OperatorSafeMessage_UsesCuratedMap(t *testing.T) {
	pe := &PaymentError{DeclineCode: "lost_card"}
	got := pe.OperatorSafeMessage()
	want := "Card was declined: The card has been reported lost. The customer should contact their bank."
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestPaymentError_OperatorSafeMessage_UnknownPaymentReturnsGeneric
// asserts non-decline (no DeclineCode, not Unknown) errors return the
// generic operator-safe message — never the raw SDK string.
func TestPaymentError_OperatorSafeMessage_UnknownPaymentReturnsGeneric(t *testing.T) {
	pe := &PaymentError{
		Message: "Keys for idempotent requests can only be used with the same parameters they were first used with",
	}
	got := pe.OperatorSafeMessage()
	if got != "Payment provider rejected the request. Please retry; if the problem persists, contact support." {
		t.Errorf("expected generic message, got %q", got)
	}
}

// What Collect payment answers for each answer Stripe gives a confirm,
// decoded by stripe-go and written by respond.FromError:
//
//   - a card error is 402 card_error, card_declined;
//   - the bank asking the customer to confirm is 402 authentication_required;
//   - a card error with no decline code gives Stripe's own sentence, or
//     "Card was declined." when it has none;
//   - a refused request stays 502 provider_error, and no answer 502
//     payment_outcome_unknown.
func TestPaymentError_CollectAnswer(t *testing.T) {
	ctx := auth.WithTenantID(postgres.WithLivemode(context.Background(), true), "t1")
	cases := []struct {
		name               string
		stripeStatus       int
		stripeBody         string
		status             int
		typ, code, message string
	}{
		{"declined with a decline code", 402, stripeDecline,
			402, "card_error", "card_declined", "Card was declined: The card was declined."},
		{"the bank asks the customer to confirm", 402,
			`{"error":{"code":"authentication_required","decline_code":"authentication_required","message":"This payment requires authentication.","type":"card_error"}}`,
			402, "card_error", "authentication_required", customerMustConfirmMessage},
		{"a card error with no decline code", 402,
			`{"error":{"code":"processing_error","message":"An error occurred while processing your card. Try again in a little bit.","type":"card_error"}}`,
			402, "card_error", "card_declined", "An error occurred while processing your card. Try again in a little bit."},
		{"a card error with no sentence", 402, `{"error":{"code":"processing_error","type":"card_error"}}`,
			402, "card_error", "card_declined", "Card was declined."},
		{"a refused request", 400, stripeAlreadyRefunded,
			502, "api_error", "provider_error", "Payment provider rejected the request. Please retry; if the problem persists, contact support."},
		{"no answer", 500, stripe500,
			502, "api_error", "payment_outcome_unknown", "Stripe didn't confirm whether the charge went through. Hardcount will check with Stripe and update the invoice; don't charge again until it does."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withCannedStripe(t, tc.stripeStatus, tc.stripeBody)
			_, err := NewLiveStripeClient(NewStripeClients(fixedCreds{})).ConfirmPaymentIntent(ctx, "pi_1", PaymentIntentParams{PaymentMethodID: "pm_1", IdempotencyKey: "k"})
			if err == nil {
				t.Fatal("the confirm returned no error")
			}
			rec := httptest.NewRecorder()
			respond.FromError(rec, httptest.NewRequest(http.MethodPost, "/", nil), fmt.Errorf("payment failed: %w", err), "payment")
			var got respond.ErrorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode %s: %v", rec.Body, err)
			}
			if rec.Code != tc.status || got.Error.Type != tc.typ || got.Error.Code != tc.code || got.Error.Message != tc.message {
				t.Errorf("answered %d %q %q %q, want %d %q %q %q",
					rec.Code, got.Error.Type, got.Error.Code, got.Error.Message, tc.status, tc.typ, tc.code, tc.message)
			}
		})
	}
}
