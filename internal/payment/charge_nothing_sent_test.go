package payment

import (
	"context"
	"errors"
	"github.com/gethardcount/hardcount/internal/domain"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/payment/breaker"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// A charge that sends nothing to Stripe releases its hold (ADR-127). The
// breaker refusing the call and credentials that could not be read both stop
// the charge before any request leaves, so the hold speaks for no lost
// charge. Kept, it blocked the invoice (every charge, the hosted page, void,
// offline payment) until the stale-hold sweep asked Stripe: an hour
// or more, for every invoice charged while the shared breaker was open.
//
// A 429 on the create releases the hold too: at most an unconfirmed
// PaymentIntent exists. A 429 on the confirm is the control: the hold stays,
// because stripe-go may have resent the confirm after a network error, and
// the first one can still be running at Stripe.
func TestChargeInvoice_NothingSent_ReleasesTheHold(t *testing.T) {
	for _, tc := range []struct {
		name         string
		change       func(*domain.Invoice)
		customer, pm string
		noMode       bool
	}{
		{name: "the invoice is not open", change: func(i *domain.Invoice) { i.Status = domain.InvoiceVoided }, customer: "cus_stripe", pm: "pm_test"},
		{name: "no amount due", change: func(i *domain.Invoice) { i.AmountDueCents = 0 }, customer: "cus_stripe", pm: "pm_test"},
		{name: "no Stripe customer", pm: "pm_test"},
		{name: "no payment method", customer: "cus_stripe"},
		{name: "no mode", customer: "cus_stripe", pm: "pm_test", noMode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockStripeClient{}
			invoices := newMockInvoiceUpdater()
			inv := pendingSnapshot()
			if tc.change != nil {
				tc.change(&inv)
			}
			ctx := context.Background()
			if !tc.noMode {
				ctx = postgres.WithLivemode(ctx, true)
			}
			s := NewStripe(client, invoices, newMockWebhookStore(), nil)
			if _, err := s.ChargeInvoice(ctx, "t1", inv, testHold, tc.customer, tc.pm); err == nil {
				t.Fatal("the charge was not refused")
			}
			if client.createCalls != 0 {
				t.Fatalf("Stripe received %d creates", client.createCalls)
			}
			if got := len(invoices.leaseReleases); got != 1 {
				t.Errorf("releases = %d, want 1: nothing was sent, so the hold must not wait for the stale-hold sweep", got)
			}
		})
	}

	t.Run("breaker open", func(t *testing.T) {
		client := &mockStripeClient{shouldFail: true, failErr: &PaymentError{Message: "An unknown error occurred", Unknown: true}}
		invoices := newMockInvoiceUpdater()
		inv := pendingSnapshot()
		invoices.invoices[inv.ID] = inv
		s := NewStripe(client, invoices, newMockWebhookStore(), nil)
		b := breaker.New(breaker.Config{Countable: IsUnknownPaymentFailure, FailureThreshold: 5, Cooldown: time.Hour})
		s.SetBreaker(b)
		for i := 0; i < 5; i++ {
			invoices.invoices[inv.ID] = inv // each unclear outcome is another invoice's, in effect
			if _, err := s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", inv, testHold, "cus_stripe", "pm_test"); err == nil {
				t.Fatalf("setup: charge %d succeeded, want an unclear outcome", i+1)
			}
		}
		if st := b.State(); st != breaker.StateOpen {
			t.Fatalf("setup: breaker is %s after five unclear outcomes, want open", st)
		}
		invoices.invoices[inv.ID] = inv
		creates, releases := client.createCalls, len(invoices.leaseReleases)

		_, err := s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", inv, testHold, "cus_stripe", "pm_test")
		if !errors.Is(err, ErrPaymentTransient) {
			t.Fatalf("err = %v, want ErrPaymentTransient", err)
		}
		if !errors.Is(err, domain.ErrChargeNotConfirmed) {
			t.Errorf("err = %v, want domain.ErrChargeNotConfirmed: the breaker stopped it", err)
		}
		if !strings.Contains(err.Error(), "circuit breaker") {
			t.Errorf("err = %v, want it to name the circuit breaker", err)
		}
		if client.createCalls != creates {
			t.Fatalf("Stripe received %d creates while the breaker was open", client.createCalls-creates)
		}
		if got := len(invoices.leaseReleases) - releases; got != 1 {
			t.Errorf("releases = %d, want 1: nothing was sent, so the hold must not wait for the stale-hold sweep", got)
		}
	})

	t.Run("the hold's re-check refuses", func(t *testing.T) {
		client := &mockStripeClient{}
		invoices := newMockInvoiceUpdater()
		invoices.confirmRefused = true
		inv := pendingSnapshot()
		invoices.invoices[inv.ID] = inv
		s := NewStripe(client, invoices, newMockWebhookStore(), nil)

		_, err := s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", inv, testHold, "cus_stripe", "pm_test")
		if !errors.Is(err, ErrPaymentTransient) || !errors.Is(err, domain.ErrChargeNotConfirmed) {
			t.Fatalf("err = %v, want ErrPaymentTransient and domain.ErrChargeNotConfirmed", err)
		}
		if !strings.Contains(err.Error(), "hold") {
			t.Errorf("err = %v, want it to name the hold's re-check", err)
		}
		if client.createCalls != 0 {
			t.Fatalf("Stripe received %d creates", client.createCalls)
		}
		if got := len(invoices.leaseReleases); got != 1 {
			t.Errorf("releases = %d, want 1: nothing was sent, so the hold must not wait for the stale-hold sweep", got)
		}
	})

	t.Run("credentials could not be read", func(t *testing.T) {
		stub := withRoutedStripe(t, map[string]func(*http.Request) (int, string){})
		creds := &stubCredentials{err: map[string]error{"t1|live": errors.New("read tenant stripe secret: connection reset by peer")}}
		invoices := newMockInvoiceUpdater()
		inv := pendingSnapshot()
		invoices.invoices[inv.ID] = inv
		s := NewStripe(NewLiveStripeClient(NewStripeClients(creds)), invoices, newMockWebhookStore(), nil)

		_, err := s.ChargeInvoice(auth.WithTenantID(postgres.WithLivemode(context.Background(), true), "t1"), "t1", inv, testHold, "cus_stripe", "pm_test")
		if !errors.Is(err, ErrPaymentTransient) {
			t.Fatalf("err = %v, want ErrPaymentTransient", err)
		}
		if n := len(stub.requests); n != 0 {
			t.Fatalf("Stripe received %d requests without credentials", n)
		}
		if !errors.Is(err, domain.ErrChargeNotConfirmed) {
			t.Errorf("err = %v, want domain.ErrChargeNotConfirmed: no request left", err)
		}
		if !strings.Contains(err.Error(), "credentials") || !strings.Contains(err.Error(), "connection reset by peer") {
			t.Errorf("err = %v, want it to name the credentials and the failed read", err)
		}
		if got := len(invoices.leaseReleases); got != 1 {
			t.Errorf("releases = %d, want 1: nothing was sent, so the hold must not wait for the stale-hold sweep", got)
		}
	})

	t.Run("429 on the create releases the hold", func(t *testing.T) {
		// At most an unconfirmed PaymentIntent exists, which can take
		// nothing (ADR-137, review 3).
		withCannedStripe(t, http.StatusTooManyRequests, stripe429)
		invoices := newMockInvoiceUpdater()
		inv := pendingSnapshot()
		invoices.invoices[inv.ID] = inv
		s := NewStripe(NewLiveStripeClient(NewStripeClients(fixedCreds{})), invoices, newMockWebhookStore(), nil)

		_, err := s.ChargeInvoice(auth.WithTenantID(postgres.WithLivemode(context.Background(), true), "t1"), "t1", inv, testHold, "cus_stripe", "pm_test")
		if !errors.Is(err, ErrPaymentTransient) {
			t.Fatalf("err = %v, want ErrPaymentTransient", err)
		}
		if !errors.Is(err, domain.ErrChargeNotConfirmed) {
			t.Errorf("err = %v, want domain.ErrChargeNotConfirmed: no confirm was sent", err)
		}
		if got := len(invoices.leaseReleases); got != 1 {
			t.Errorf("releases = %d, want 1: no money can have moved before the confirm", got)
		}
	})

	t.Run("429 on the confirm keeps the hold (control)", func(t *testing.T) {
		withRoutedStripe(t, map[string]func(*http.Request) (int, string){
			"POST /v1/payment_intents": func(*http.Request) (int, string) {
				return http.StatusOK, `{"id":"pi_429","object":"payment_intent","status":"requires_confirmation"}`
			},
			"POST /v1/payment_intents/pi_429/confirm": func(*http.Request) (int, string) {
				return http.StatusTooManyRequests, stripe429
			},
		})
		invoices := newMockInvoiceUpdater()
		inv := pendingSnapshot()
		invoices.invoices[inv.ID] = inv
		s := NewStripe(NewLiveStripeClient(NewStripeClients(fixedCreds{})), invoices, newMockWebhookStore(), nil)

		// stripe-go may have resent the confirm after a network error, and
		// the first send can still be running at Stripe. The invoice already
		// says unknown on the PaymentIntent, so the answer is "unknown", the
		// hold stays, and the unknown sweep reads the PaymentIntent.
		_, err := s.ChargeInvoice(auth.WithTenantID(postgres.WithLivemode(context.Background(), true), "t1"), "t1", inv, testHold, "cus_stripe", "pm_test")
		var pe *PaymentError
		if !errors.As(err, &pe) || !pe.Unknown || pe.PaymentIntentID != "pi_429" {
			t.Fatalf("err = %v, want an unknown outcome naming pi_429", err)
		}
		if errors.Is(err, domain.ErrChargeNotConfirmed) {
			t.Errorf("err = %v matches domain.ErrChargeNotConfirmed, but the confirm was sent", err)
		}
		if got := len(invoices.leaseReleases); got != 0 {
			t.Errorf("releases = %d, want 0: the confirm may be running at Stripe", got)
		}
		if got := invoices.invoices[inv.ID]; got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != "pi_429" {
			t.Errorf("invoice %s on %q, want unknown on pi_429", got.PaymentStatus, got.StripePaymentIntentID)
		}
	})
}

// A charge that stopped after its create and before its confirm returns an
// error that matches domain.ErrChargeNotConfirmed, which Collect answers 503:
// no confirm was sent. The first two rows are such stops: an unclear answer
// to the create, and a PaymentIntent that could not be recorded (stamped) on
// the invoice. (A 429 on the create is checked in
// TestChargeInvoice_NothingSent_ReleasesTheHold.) Their error also matches
// ErrPaymentTransient, which makes the billing run's automatic charge skip
// the invoice until its next run. The third row, a refused key, must not
// match domain.ErrChargeNotConfirmed: a person has to fix the key before a
// resend can work, and Collect keeps the key error's 502.
//
// Mutation: return beforeConfirmError's errors without
// domain.ErrChargeNotConfirmed → the first two rows fail.
func TestChargeInvoice_StoppedBeforeConfirm_IsNotConfirmed(t *testing.T) {
	created := func(*http.Request) (int, string) {
		return http.StatusOK, `{"id":"pi_1","object":"payment_intent","status":"requires_confirmation"}`
	}
	answer := func(status int, body string) func(*http.Request) (int, string) {
		return func(*http.Request) (int, string) { return status, body }
	}
	for _, tc := range []struct {
		name     string
		routes   map[string]func(*http.Request) (int, string)
		stampErr error
		want     bool
	}{
		{name: "an unclear answer to the create", routes: map[string]func(*http.Request) (int, string){
			"POST /v1/payment_intents": answer(http.StatusInternalServerError, stripe500)}, want: true},
		{name: "a stamp that failed", routes: map[string]func(*http.Request) (int, string){
			"POST /v1/payment_intents": created}, stampErr: errors.New("connection reset by peer"), want: true},
		{name: "a refused key on the create", routes: map[string]func(*http.Request) (int, string){
			"POST /v1/payment_intents": answer(http.StatusUnauthorized, stripe401BadKey)}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withRoutedStripe(t, tc.routes)
			invoices := newMockInvoiceUpdater()
			invoices.stampErr = tc.stampErr
			inv := pendingSnapshot()
			invoices.invoices[inv.ID] = inv
			s := NewStripe(NewLiveStripeClient(NewStripeClients(fixedCreds{})), invoices, newMockWebhookStore(), nil)

			_, err := s.ChargeInvoice(auth.WithTenantID(postgres.WithLivemode(context.Background(), true), "t1"), "t1", inv, testHold, "cus_stripe", "pm_test")
			if err == nil {
				t.Fatal("the charge succeeded")
			}
			if got := errors.Is(err, domain.ErrChargeNotConfirmed); got != tc.want {
				t.Errorf("errors.Is(err, domain.ErrChargeNotConfirmed) = %v, want %v (err = %v)", got, tc.want, err)
			}
			if tc.want && !errors.Is(err, ErrPaymentTransient) {
				t.Errorf("err = %v, want ErrPaymentTransient too: the automatic charge skips the invoice", err)
			}
		})
	}
}
