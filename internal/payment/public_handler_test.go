package payment

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gethardcount/hardcount/internal/errs"
)

// TestSetupReturnURLs: success and cancel land on the same public page with
// a distinguishing ?status=. A trailing / on PAYMENT_UPDATE_RETURN_URL is
// kept, and a query on it stays beside ?status=, with no second ?.
func TestSetupReturnURLs(t *testing.T) {
	for _, c := range []struct{ base, success, cancel string }{
		{"http://localhost:5173/payment-method-added",
			"http://localhost:5173/payment-method-added?status=success", "http://localhost:5173/payment-method-added?status=cancel"},
		{"https://app.example.com/payment-method-added/",
			"https://app.example.com/payment-method-added/?status=success", "https://app.example.com/payment-method-added/?status=cancel"},
		{"https://app.example.com/account?ref=email",
			"https://app.example.com/account?ref=email&status=success", "https://app.example.com/account?ref=email&status=cancel"},
	} {
		success, cancel, err := setupReturnURLs(c.base)
		if err != nil || success != c.success || cancel != c.cancel {
			t.Errorf("setupReturnURLs(%q) = %q, %q, %v; want %q, %q", c.base, success, cancel, err, c.success, c.cancel)
		}
	}
}

// TestCustomerReadFailed_NotFoundIs404: a payment-update link whose customer
// is gone answers 404 customer_not_found. The customer store reports a
// missing row as errs.ErrNotFound (customer.PostgresStore.Get maps
// sql.ErrNoRows to it), and the handler used to test for sql.ErrNoRows, so
// the case answered 500. Any other read error stays a 500.
// Mutation-verify: test for sql.ErrNoRows again → the not-found cases get 500.
func TestCustomerReadFailed_NotFoundIs404(t *testing.T) {
	for _, c := range []struct {
		name     string
		err      error
		wantCode int
		wantErr  string
	}{
		{"the store's not-found", errs.ErrNotFound, http.StatusNotFound, "customer_not_found"},
		{"a wrapped not-found", fmt.Errorf("customer: %w", errs.ErrNotFound), http.StatusNotFound, "customer_not_found"},
		{"a read that failed", errors.New("dial tcp: connection refused"), http.StatusInternalServerError, "internal_error"},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/public/payment-updates/tok", nil)
			rec := httptest.NewRecorder()
			customerReadFailed(req.Context(), rec, req, "hc_cus_gone", c.err)
			var env struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode %s: %v", rec.Body.String(), err)
			}
			if rec.Code != c.wantCode || env.Error.Code != c.wantErr {
				t.Fatalf("answer %d %q, want %d %q; body %s", rec.Code, env.Error.Code, c.wantCode, c.wantErr, rec.Body.String())
			}
		})
	}
}
