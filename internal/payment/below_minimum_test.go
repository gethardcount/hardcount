package payment

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Stripe refuses a charge below its minimum (USD 0.50) with this reply, seen
// on a test-mode account on 2026-10-22: HTTP 400, invalid_request_error, code
// amount_too_small, and no PaymentIntent. Every reply here is decoded by
// stripe-go itself through stripeHTTPClient.
const stripeAmountTooSmall = `{"error":{"code":"amount_too_small","doc_url":"https://stripe.com/docs/error-codes/amount-too-small","message":"Amount must be at least $0.50 usd","param":"amount","type":"invalid_request_error"}}`

// A 400 with another code stays the definite failure it was (control).
const stripeBadParam = `{"error":{"code":"parameter_invalid_integer","message":"Invalid integer: abc","param":"amount","type":"invalid_request_error"}}`

func TestCreatePaymentIntent_BelowMinimumIsItsOwnOutcome(t *testing.T) {
	ctx := auth.WithTenantID(postgres.WithLivemode(context.Background(), true), "t1")
	withCannedStripe(t, http.StatusBadRequest, stripeAmountTooSmall)
	_, err := NewLiveStripeClient(NewStripeClients(fixedCreds{})).CreateUnconfirmedPaymentIntent(ctx, createParams())

	var bm *BelowMinimumError
	if !errors.As(err, &bm) || !strings.Contains(bm.Message, "at least $0.50") {
		t.Fatalf("err = %#v, want a BelowMinimumError carrying Stripe's sentence", err)
	}
	if !errors.Is(err, domain.ErrBelowMinimumCharge) {
		t.Errorf("err does not match domain.ErrBelowMinimumCharge, which billing tests for")
	}
	var pe *PaymentError
	if errors.As(err, &pe) {
		t.Errorf("err carries *PaymentError %+v: every charge caller would read it as a decline", pe)
	}
	if errors.Is(err, ErrPaymentTransient) {
		t.Errorf("err is a transient skip: the invoice would stay queued and Stripe be asked every tick")
	}

	t.Run("another 400 stays a definite failure", func(t *testing.T) {
		withCannedStripe(t, http.StatusBadRequest, stripeBadParam)
		_, err := NewLiveStripeClient(NewStripeClients(fixedCreds{})).CreateUnconfirmedPaymentIntent(ctx, createParams())
		var pe *PaymentError
		if !errors.As(err, &pe) || pe.Unknown || errors.Is(err, domain.ErrBelowMinimumCharge) {
			t.Fatalf("err = %#v, want a definite PaymentError that is not below-minimum", err)
		}
	})
}

// Whichever charge gets the refusal (the auto-charge sweep or finalize,
// Collect payment), it is recorded as any charge Stripe refuses: the invoice
// is failed with Stripe's sentence and no PaymentIntent; nothing emails the
// customer; and the hold is released.
func TestChargeInvoice_BelowMinimum_IsARefusedCharge(t *testing.T) {
	type charge func(s *Stripe, ctx context.Context, inv domain.Invoice) (domain.Invoice, error)
	for _, tc := range []struct {
		name    string
		charge  charge
		trigger domain.ChargeAttemptTrigger
		from    domain.InvoicePaymentStatus
	}{
		{"auto-charge", func(s *Stripe, ctx context.Context, inv domain.Invoice) (domain.Invoice, error) {
			return s.ChargeInvoice(ctx, "t1", inv, testHold, "cus_stripe", "pm_test")
		}, domain.ChargeTriggerAutoCharge, domain.PaymentPending},
		{"collect payment on a failed invoice", func(s *Stripe, ctx context.Context, inv domain.Invoice) (domain.Invoice, error) {
			return s.ChargeInvoiceNow(ctx, "t1", inv, testHold, "cus_stripe", "pm_test")
		}, domain.ChargeTriggerChargeNow, domain.PaymentFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withCannedStripe(t, http.StatusBadRequest, stripeAmountTooSmall)
			invoices := newMockInvoiceUpdater()
			inv := pendingSnapshot()
			inv.AmountDueCents = 30
			inv.PaymentStatus = tc.from
			inv.ChargeAttemptSeq = 4
			invoices.invoices[inv.ID] = inv
			emails := &recordingFailedEmail{}
			s := NewStripe(NewLiveStripeClient(NewStripeClients(fixedCreds{})), invoices, newMockWebhookStore(), nil)
			s.SetEmailPaymentFailed(emails, staticCustomerEmail{})

			_, err := tc.charge(s, auth.WithTenantID(postgres.WithLivemode(context.Background(), true), "t1"), inv)
			if !errors.Is(err, domain.ErrBelowMinimumCharge) {
				t.Fatalf("err = %v, want ErrBelowMinimumCharge", err)
			}
			got := invoices.invoices[inv.ID]
			if got.PaymentStatus != domain.PaymentFailed || got.StripePaymentIntentID != "" {
				t.Errorf("invoice payment_status=%s on %q, want failed with no PaymentIntent", got.PaymentStatus, got.StripePaymentIntentID)
			}
			if !strings.Contains(got.LastPaymentError, "at least $0.50") || got.ChargeAttemptSeq != 5 {
				t.Errorf("last_payment_error %q seq %d, want Stripe's sentence and the seq moved to 5", got.LastPaymentError, got.ChargeAttemptSeq)
			}
			if emails.sends != 0 {
				t.Errorf("payment-failed emails %d, want none", emails.sends)
			}
			if len(invoices.holdReleases) != 1 {
				t.Errorf("hold releases %d, want 1: the answer is final", len(invoices.holdReleases))
			}
			if n := len(invoices.chargeAttempts); n != 1 || invoices.chargeAttempts[0].Outcome != domain.ChargeAttemptFailed ||
				invoices.chargeAttempts[0].Trigger != tc.trigger || !strings.Contains(invoices.chargeAttempts[0].ProviderReason, "at least $0.50") {
				t.Errorf("attempt rows %+v, want one failed %s attempt with Stripe's sentence", invoices.chargeAttempts, tc.trigger)
			}
		})
	}
}

// The hosted page's Checkout Session refusal (api/adapters.go) is read the
// same way, and IsDefiniteRefusal separates a refusal that made nothing
// from an answer that may hide a session.
func TestBelowMinimumOf_AndIsDefiniteRefusal(t *testing.T) {
	ctx := auth.WithTenantID(postgres.WithLivemode(context.Background(), true), "t1")
	// The raw stripe-go error, as api/adapters.go gets it from the create.
	refusal := func(status int, body string) error {
		t.Helper()
		withCannedStripe(t, status, body)
		sc, err := NewStripeClients(fixedCreds{}).ResolveCtx(ctx)
		if err != nil {
			t.Fatalf("stripe client: %v", err)
		}
		_, rawErr := sc.V1CheckoutSessions.Retrieve(ctx, "cs_x", nil)
		return rawErr
	}
	tooSmall := refusal(http.StatusBadRequest, stripeAmountTooSmall)
	if bm := BelowMinimumOf(tooSmall); bm == nil || !strings.Contains(bm.Message, "at least $0.50") {
		t.Errorf("BelowMinimumOf(amount_too_small) = %v, want Stripe's sentence", bm)
	}
	if !IsDefiniteRefusal(tooSmall) {
		t.Error("a 400 amount_too_small made nothing; it is a definite refusal")
	}
	if BelowMinimumOf(refusal(http.StatusBadRequest, stripeBadParam)) != nil {
		t.Error("another 400 read as below-minimum")
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"409 key in use", http.StatusConflict, `{"error":{"type":"invalid_request_error","message":"There is currently another in-progress request using this Stripe API key"}}`},
		{"429", http.StatusTooManyRequests, stripe429},
		{"500", http.StatusInternalServerError, `{"error":{"type":"api_error","message":"An unknown error occurred"}}`},
		{"idempotency_error", http.StatusBadRequest, `{"error":{"type":"idempotency_error","message":"Keys for idempotent requests can only be used with the same parameters they were first used with."}}`},
	} {
		if IsDefiniteRefusal(refusal(tc.status, tc.body)) {
			t.Errorf("%s read as a definite refusal: a session may exist", tc.name)
		}
	}
	if IsDefiniteRefusal(errors.New("dial tcp: connection reset")) {
		t.Error("a network error read as a definite refusal")
	}
}
