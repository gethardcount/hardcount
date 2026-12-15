package paymentmethods

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
)

// With no Stripe account connected for the caller's mode, the adapter must
// say so in a typed error. A bare error reached the API as a 500 "internal
// error", which told the operator nothing (seen walking the Stripe runbook
// on v0.6.1: card setup after a disconnect).
func TestStripeAdapter_NotConnectedIsATypedError(t *testing.T) {
	a := NewStripeAdapter(nil, nil)
	_, err := a.client(context.Background())
	if err == nil {
		t.Fatal("no client and no error")
	}
	if !errors.Is(err, errs.ErrInvalidState) {
		t.Fatalf("err = %v, want an invalid-state error (409), not an untyped one (500)", err)
	}
	var de *errs.DomainError
	if !errors.As(err, &de) || de.Code != errs.CodeStripeNotConnected {
		t.Fatalf("err = %#v, want code stripe_not_connected", err)
	}
}

// noStripeIDLink is a customer Hardcount has never sent to Stripe.
type noStripeIDLink struct{ CustomerStripeLink }

func (noStripeIDLink) Get(context.Context, string, string) (domain.Customer, error) {
	return domain.Customer{ID: "hc_cus_1"}, nil
}

// The first card setup for such a customer creates its Stripe customer, so
// it asks for a client before client() does. With none connected it must
// say so the same way, not with a bare error (a 500).
func TestStripeAdapter_EnsureCustomerNotConnectedIsATypedError(t *testing.T) {
	a := NewStripeAdapter(nil, noStripeIDLink{})
	ctx := postgres.WithLivemode(context.Background(), false)
	_, err := a.EnsureStripeCustomer(ctx, "hc_ten_1", "hc_cus_1")
	if errs.Code(err) != errs.CodeStripeNotConnected || !errors.Is(err, errs.ErrInvalidState) {
		t.Fatalf("err = %#v, want the 409 stripe_not_connected", err)
	}
}

// newProfileLink is a customer Hardcount has never sent to Stripe, with no
// billing profile.
type newProfileLink struct{ noStripeIDLink }

func (newProfileLink) GetBillingProfile(context.Context, string, string) (domain.CustomerBillingProfile, error) {
	return domain.CustomerBillingProfile{}, errs.ErrNotFound
}

type storedKey struct{}

func (storedKey) GetPlaintext(context.Context, string, bool) (tenantstripe.PlaintextSecrets, error) {
	return tenantstripe.PlaintextSecrets{SecretKey: "sk_test_fake"}, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A key Stripe refuses on the first card setup is answered as a charge on it
// is: a 502 stripe_key_unusable that names the fix. It was a 500 with no
// reason (seen on the new-user walk, 2026-12-15).
func TestStripeAdapter_EnsureCustomerRefusedKeyIsTheChargeAnswer(t *testing.T) {
	refused := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Invalid API Key provided: sk_test_****fake","type":"invalid_request_error"}}`)),
			Request:    r,
		}, nil
	})
	clients := payment.NewStripeClientsWithHTTPClient(storedKey{}, &http.Client{Transport: refused})
	a := NewStripeAdapter(clients, newProfileLink{})
	ctx := postgres.WithLivemode(context.Background(), false)
	_, err := a.EnsureStripeCustomer(ctx, "hc_ten_1", "hc_cus_1")

	rec := httptest.NewRecorder()
	respond.FromError(rec, httptest.NewRequest(http.MethodPost, "/", nil), err, "payment_method")
	body := rec.Body.String()
	if rec.Code != http.StatusBadGateway || !strings.Contains(body, `"stripe_key_unusable"`) ||
		!strings.Contains(body, "Update the key under Settings → Payments, then try again.") {
		t.Fatalf("answer = %d %s, want 502 stripe_key_unusable naming the fix", rec.Code, body)
	}
}
