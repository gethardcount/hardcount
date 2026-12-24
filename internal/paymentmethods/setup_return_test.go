package paymentmethods

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// returnStripe counts the Stripe calls a setup session makes and keeps the
// return URLs it was given.
type returnStripe struct {
	ensures, sessions     int
	successURL, cancelURL string
}

func (f *returnStripe) CreateSetupCheckoutSession(_ context.Context, _, successURL, cancelURL string, _ map[string]string) (string, string, error) {
	f.sessions++
	f.successURL, f.cancelURL = successURL, cancelURL
	return "https://checkout.stripe.com/fake", "cs_fake", nil
}
func (f *returnStripe) EnsureStripeCustomer(context.Context, string, string) (string, error) {
	f.ensures++
	return "cus_fake", nil
}
func (f *returnStripe) DetachPaymentMethod(context.Context, string) error { return nil }
func (f *returnStripe) FetchPaymentMethod(context.Context, string) (MethodDetails, error) {
	return MethodDetails{}, errors.New("not used")
}
func (f *returnStripe) SetDefaultPaymentMethod(context.Context, string, string, string) error {
	return nil
}

// With no return_url and no HOSTED_INVOICE_BASE_URL, Stripe would have no page
// to send the customer back to. The session is refused with a stable code,
// before any Stripe call: no Stripe customer is created for nothing. It used
// to return the customer to http://localhost:5173.
func TestCreateSetupSession_NoReturnAddress_Refused(t *testing.T) {
	stripe := &returnStripe{}
	svc := NewService(newMemStore(), stripe, nil)
	ctx := postgres.WithLivemode(context.Background(), false)

	_, _, err := svc.CreateSetupSession(ctx, "ten_1", "cus_1", "")
	if errs.Code(err) != errs.CodeReturnAddressNotSet {
		t.Fatalf("err = %v (code %q), want code %q", err, errs.Code(err), errs.CodeReturnAddressNotSet)
	}
	if stripe.ensures != 0 || stripe.sessions != 0 {
		t.Errorf("Stripe calls: ensure=%d session=%d, want none", stripe.ensures, stripe.sessions)
	}
}

// With HOSTED_INVOICE_BASE_URL set, the session returns the customer to the
// public success page on that address. A trailing / on the address changes
// nothing, and a query on it stays beside ?status=.
func TestCreateSetupSession_CustomerPagesAddress_Used(t *testing.T) {
	const page = "https://app.example.test/payment-method-added"
	for _, c := range []struct{ base, success, cancel string }{
		{"https://app.example.test/", page + "?status=success", page + "?status=cancel"},
		{"https://app.example.test?ref=hc", page + "?ref=hc&status=success", page + "?ref=hc&status=cancel"},
	} {
		stripe := &returnStripe{}
		svc := NewService(newMemStore(), stripe, nil)
		svc.SetCustomerPagesURL(c.base)
		ctx := postgres.WithLivemode(context.Background(), false)

		if _, _, err := svc.CreateSetupSession(ctx, "ten_1", "cus_1", ""); err != nil {
			t.Fatalf("base %q: CreateSetupSession: %v", c.base, err)
		}
		if stripe.successURL != c.success || stripe.cancelURL != c.cancel {
			t.Errorf("base %q: success=%q cancel=%q, want %q and %q", c.base, stripe.successURL, stripe.cancelURL, c.success, c.cancel)
		}
	}
}

// A caller's own return_url needs no HOSTED_INVOICE_BASE_URL.
func TestCreateSetupSession_CallerReturnURL_NoAddressNeeded(t *testing.T) {
	stripe := &returnStripe{}
	svc := NewService(newMemStore(), stripe, nil)
	ctx := postgres.WithLivemode(context.Background(), false)

	if _, _, err := svc.CreateSetupSession(ctx, "ten_1", "cus_1", "https://app.example.test/customers/cus_1"); err != nil {
		t.Fatalf("CreateSetupSession: %v", err)
	}
	if stripe.successURL != "https://app.example.test/customers/cus_1?status=success" {
		t.Errorf("success = %q, want the caller's return_url with ?status=success", stripe.successURL)
	}
}

// A caller's return_url that is not a full http or https URL is the
// caller's error: the route answers 422 naming return_url, before any Stripe
// call, so no Stripe customer is created.
func TestCreateSetupSession_BadReturnURL_Refused(t *testing.T) {
	for _, bad := range []string{"https://app.example.test:port/done", "app.example.test/done", "ftp://app.example.test/done", "https:///done"} {
		stripe := &returnStripe{}
		r := chi.NewRouter()
		r.Mount("/customers/{customer_id}/payment-methods", NewHandler(NewService(newMemStore(), stripe, nil)).OperatorRoutes())
		ctx := postgres.WithLivemode(auth.WithTenantID(context.Background(), "ten_1"), false)
		req := httptest.NewRequest(http.MethodPost, "/customers/cus_1/payment-methods/setup-session",
			strings.NewReader(`{"return_url":"`+bad+`"}`)).WithContext(ctx)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		var body struct {
			Error struct {
				Param string `json:"param"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusUnprocessableEntity || body.Error.Param != "return_url" {
			t.Errorf("return_url %q: %d %s, want 422 with param return_url", bad, rec.Code, rec.Body.String())
		}
		if stripe.ensures != 0 || stripe.sessions != 0 {
			t.Errorf("return_url %q: Stripe calls ensure=%d session=%d, want none", bad, stripe.ensures, stripe.sessions)
		}
	}
}
