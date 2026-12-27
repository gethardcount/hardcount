package tax

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stripe/stripe-go/v82"
)

func TestClassify_TableDriven(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want ErrorCode
	}{
		{"nil", nil, ""},
		{"stripe-postal-code-422", errors.New("stripe tax: For addresses with country=US, you must provide `postal_code`. (HTTP 400, param customer_details[address][postal_code])"), ErrCodeCustomerDataInvalid},
		{"stripe-missing-country", errors.New(`stripe tax: customer_details.address.country must be set`), ErrCodeCustomerDataInvalid},
		{"jurisdiction-not-supported", errors.New("not supported in this jurisdiction"), ErrCodeJurisdictionUnsupported},
		{"not-registered", errors.New("seller not registered for this region"), ErrCodeJurisdictionUnsupported},
		{"503-service-unavailable", errors.New("stripe: 503 service unavailable"), ErrCodeProviderOutage},
		{"http-503", errors.New("the Stripe call failed without a readable answer (HTTP 503)"), ErrCodeProviderOutage},
		{"http-500", errors.New("the Stripe call failed without a readable answer (HTTP 500)"), ErrCodeProviderOutage},
		{"request-id-holds-503", errors.New("Stripe refused the request (HTTP 400, request req_a503b)"), ErrCodeUnknown},
		{"timed-out", errors.New("request timed out"), ErrCodeProviderOutage},
		{"context-deadline", errors.New("context deadline exceeded"), ErrCodeProviderOutage},
		{"invalid-api-key", errors.New("Invalid API Key provided: sk_test_***"), ErrCodeProviderAuth},
		{"unauthorized", errors.New("401 unauthorized"), ErrCodeProviderAuth},
		{"unknown-blob", errors.New("an unexpected error happened"), ErrCodeUnknown},
		// Not-configured: must match the actual messages tax/stripe.go emits.
		// Pre-fix the regex was written against a drifted "no client configured
		// for livemode" string, so these fell through to ErrCodeUnknown and
		// triggered futile auto-retries with the wrong operator remediation.
		{"stripe-calculate-no-credentials", errors.New("stripe tax: no Stripe credentials connected for livemode=true — connect Stripe in Settings → Payments or change tax provider"), ErrCodeProviderNotConfigured},
		{"stripe-reverse-no-client", errors.New("stripe tax: reverse: no client for context (livemode=false)"), ErrCodeProviderNotConfigured},
		{"legacy-no-client-configured", errors.New("no client configured for livemode=true"), ErrCodeProviderNotConfigured},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Classify(tc.err)
			if got != tc.want {
				t.Errorf("Classify(%q) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestClassify_OrderingPostalBeats5xx(t *testing.T) {
	// A 503 response that mentions postal_code should still classify as
	// customer-data — the customer-data check sits above the outage check.
	err := errors.New("503 service unavailable: postal_code missing")
	if got := Classify(err); got != ErrCodeCustomerDataInvalid {
		t.Errorf("got %q, want %q (customer-data must take priority over outage)",
			got, ErrCodeCustomerDataInvalid)
	}
}

func TestClassify_ContextCanceled(t *testing.T) {
	// Real context.Canceled error must classify as outage.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ctx.Err()
	if got := Classify(err); got != ErrCodeProviderOutage {
		t.Errorf("got %q, want %q for context.Canceled", got, ErrCodeProviderOutage)
	}
}

// The dashboard shows a failed reversal in Stripe's own words, not the JSON
// the SDK's error prints; an error from elsewhere shows its own text.
func TestFailureText(t *testing.T) {
	refused := &stripe.Error{Type: stripe.ErrorTypeInvalidRequest, Msg: "You've already created 30 partial reversals of transaction 'tax_1'."}
	if got := FailureText(fmt.Errorf("stripe tax: reverse transaction tax_1 for credit note cn_1: %w", refused)); got != refused.Msg {
		t.Errorf("Stripe's refusal: %q, want %q", got, refused.Msg)
	}
	if got, want := FailureText(errors.New("manual: rate not configured")), "rate not configured"; got != want {
		t.Errorf("the manual provider's error: %q, want %q", got, want)
	}
	if got, want := FailureText(errors.New("stripe tax: reverse: no Stripe credentials connected for this mode")), "reverse: no Stripe credentials connected for this mode"; got != want {
		t.Errorf("another error: %q, want %q", got, want)
	}
}
