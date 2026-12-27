package payment

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

// refusedPayment is the payment Stripe puts on a refused confirm, with the
// customer's data where a real test-mode decline had it (2026-12-25).
const refusedPayment = `"payment_intent":{"id":"pi_x","object":"payment_intent","receipt_email":"ada@example.com"},
 "payment_method":{"id":"pm_x","object":"payment_method","billing_details":{"email":"ada@example.com","name":"Ada Lovelace","phone":"+15550100"},"card":{"last4":"4242"}}`

var customerData = []string{"ada@example.com", "Ada Lovelace", "+15550100", "4242"}

// A refused charge leaves none of the customer's data in the log, on stderr
// (where stripe-go's own logger writes), in the attempt's note or in the answer.
func TestChargeInvoice_ARefusalLeaksNoCustomerData(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		note   string
	}{
		{"decline", http.StatusPaymentRequired, `{"error":{"type":"card_error","code":"card_declined","decline_code":"generic_decline","message":"Your card was declined.",` + refusedPayment + `}}`, "Your card was declined."},
		{"429", http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error","code":"rate_limit","message":"Request rate limit exceeded.",` + refusedPayment + `}}`, "Request rate limit exceeded. (HTTP 429, code rate_limit)"},
		{"400", http.StatusBadRequest, `{"error":{"type":"invalid_request_error","code":"parameter_invalid_empty","message":"A description is required.",` + refusedPayment + `}}`, "A description is required."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			written := captureOutput(t)
			invoices := newMockInvoiceUpdater()
			snapshot := pendingSnapshot()
			invoices.invoices["inv_1"] = snapshot
			withCannedConfirm(t, tc.status, tc.body)
			s := NewStripe(NewLiveStripeClient(NewStripeClients(fixedCreds{})), invoices, newMockWebhookStore(), nil)

			_, err := s.ChargeInvoice(auth.WithTenantID(postgres.WithLivemode(context.Background(), true), "t1"), "t1", snapshot, testHold, "cus_stripe", "pm_on_file")
			if err == nil {
				t.Fatal("charge succeeded, want the refusal")
			}
			if len(invoices.chargeAttempts) != 1 {
				t.Fatalf("attempt rows %+v, want one", invoices.chargeAttempts)
			}
			note := invoices.chargeAttempts[0].ProviderReason
			if !strings.Contains(note, tc.note) {
				t.Errorf("attempt note %q, want Stripe's sentence %q", note, tc.note)
			}
			for place, text := range map[string]string{"log and stderr": written(), "attempt note": note, "answer": err.Error()} {
				for _, private := range customerData {
					if strings.Contains(text, private) {
						t.Errorf("%s holds %q: %s", place, private, text)
					}
				}
			}
		})
	}
}

// captureOutput collects what the test logs and what is written to stderr.
func captureOutput(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, logger := os.Stderr, slog.Default()
	os.Stderr = w
	var logged bytes.Buffer
	// No time in the log: its nanoseconds can hold "4242", the card number the
	// tests look for.
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})))
	restore := func() { os.Stderr = stderr; slog.SetDefault(logger) }
	t.Cleanup(restore)
	return func() string {
		restore()
		_ = w.Close()
		out, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return logged.String() + string(out)
	}
}

// Each kind of failed call gets its safe text, and tax.Classify still puts it
// in the right class.
func TestStripeClient_ErrorText(t *testing.T) {
	ctx := context.Background()
	createCustomer := func(sc *stripe.Client) error {
		_, err := sc.V1Customers.Create(ctx, &stripe.CustomerCreateParams{Email: stripe.String("ada@")})
		return err
	}
	updateCustomer := func(sc *stripe.Client) error {
		_, err := sc.V1Customers.Update(ctx, "cus_x", &stripe.CustomerUpdateParams{Email: stripe.String("ada@")})
		return err
	}
	listTaxIDs := func(sc *stripe.Client) error {
		for _, err := range sc.V1TaxIDs.List(ctx, &stripe.TaxIDListParams{Customer: stripe.String("cus_x")}) {
			return err
		}
		return nil
	}
	calculateTax := func(sc *stripe.Client) error {
		_, err := sc.V1TaxCalculations.Create(ctx, &stripe.TaxCalculationCreateParams{})
		return err
	}
	for _, tc := range []struct {
		name   string
		call   func(*stripe.Client) error
		status int
		body   string
		want   string
		class  tax.ErrorCode
	}{
		{"a customer write leaves out the message, which repeats the email", createCustomer, 400,
			`{"error":{"type":"invalid_request_error","code":"email_invalid","param":"email","message":"Invalid email address: ada@"}}`,
			"Stripe refused the request (HTTP 400, code email_invalid, param email, request req_1)", tax.ErrCodeUnknown},
		{"so does a customer update", updateCustomer, 400,
			`{"error":{"type":"invalid_request_error","code":"email_invalid","param":"email","message":"Invalid email address: ada@"}}`,
			"Stripe refused the request (HTTP 400, code email_invalid, param email, request req_1)", tax.ErrCodeUnknown},
		{"a list", listTaxIDs, 404,
			`{"error":{"type":"invalid_request_error","code":"resource_missing","param":"id","message":"No such customer: 'cus_x'"}}`,
			"No such customer: 'cus_x' (HTTP 404, code resource_missing, param id, request req_1)", tax.ErrCodeUnknown},
		{"a tax refusal names the field", calculateTax, 400,
			`{"error":{"type":"invalid_request_error","code":"customer_tax_location_invalid","param":"customer_details[address]","message":"The location is not valid."}}`,
			"The location is not valid. (HTTP 400, code customer_tax_location_invalid, param customer_details[address], request req_1)", tax.ErrCodeCustomerDataInvalid},
		{"a gateway's page is not quoted", calculateTax, 502, `<html>ada@example.com</html>`,
			"the Stripe call failed without a readable answer (HTTP 502)", tax.ErrCodeProviderOutage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newStripeClient("sk_test_fake", &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status,
					Header:     http.Header{"Request-Id": {"req_1"}, "Stripe-Should-Retry": {"false"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})})
			err := tc.call(sc)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if got := tax.Classify(err); got != tc.class {
				t.Errorf("tax class = %q, want %q", got, tc.class)
			}
			var se *stripe.Error
			if found := errors.As(err, &se); found != strings.HasPrefix(tc.body, "{") {
				t.Errorf("errors.As found the *stripe.Error: %v", found)
			}
		})
	}
}

// A call that got no answer keeps its own text, which the tax provider's
// outage class reads.
func TestStripeClient_NoAnswerKeepsItsText(t *testing.T) {
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled} {
		// The answer's headers arrive and its body does not.
		sc := newStripeClient("sk_test_fake", &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Stripe-Should-Retry": {"false"}}, Body: io.NopCloser(iotest.ErrReader(cause))}, nil
		})})
		_, err := sc.V1TaxCalculations.Create(context.Background(), &stripe.TaxCalculationCreateParams{})
		if err == nil || err.Error() != cause.Error() || tax.Classify(err) != tax.ErrCodeProviderOutage {
			t.Errorf("error = %v (class %q), want %q as an outage", err, tax.Classify(err), cause)
		}
	}
}
