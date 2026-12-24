package invoice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// fixedGrant is the grant a paid top-up funded, as the credit store reads it.
type fixedGrant struct {
	cents     int64
	expiresAt *time.Time
}

func (g fixedGrant) TopupGrant(context.Context, string, string) (int64, *time.Time, bool, error) {
	return g.cents, g.expiresAt, true, nil
}

// TestGetInvoice_PaidTopupReadsItsGrant: once a top-up is paid its credit is
// the grant it funded, so the invoice's read carries the grant's amount and
// expiry. A top-up from v0.10.0, made a top-up on upgrade, has no validity
// on its line but a grant that expires: it must not read as never expiring.
func TestGetInvoice_PaidTopupReadsItsGrant(t *testing.T) {
	mem := newMemStore()
	paid := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	inv, err := mem.Create(context.Background(), "t1", domain.Invoice{
		CustomerID: "cus_1", Currency: "USD", Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
		BillingReason: domain.BillingReasonTopup, TotalAmountCents: 9000, AmountPaidCents: 9000, PaidAt: &paid,
	})
	if err != nil {
		t.Fatal(err)
	}
	grant := int64(10000)
	mem.lineItems = map[string][]domain.InvoiceLineItem{inv.ID: {{InvoiceID: inv.ID, LineType: domain.LineTypeAddOn, Description: "Prepaid credit",
		Quantity: 1, UnitAmountCents: 9000, AmountCents: 9000, TotalAmountCents: 9000, CommitGrantedCents: &grant}}}
	expires := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	h := testparts.Fill(&Handler{svc: testparts.Fill(NewService(mem, nil, newMemNumberer())), topupGrants: fixedGrant{cents: 10000, expiresAt: &expires}})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", inv.ID)
	ctx := context.WithValue(auth.WithTenantID(req.Context(), "t1"), chi.RouteCtxKey, rctx)
	rr := httptest.NewRecorder()
	h.get(rr, req.WithContext(ctx))
	var resp struct {
		CreditGrant *struct {
			CreditCents int64      `json:"credit_cents"`
			ExpiresAt   *time.Time `json:"expires_at"`
		} `json:"credit_grant"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("%d: %s", rr.Code, rr.Body.String())
	}
	if g := resp.CreditGrant; rr.Code != http.StatusOK || g == nil || g.CreditCents != 10000 || g.ExpiresAt == nil || !g.ExpiresAt.Equal(expires) {
		t.Errorf("GET %d, credit_grant %+v; want 10000 of credit expiring %s", rr.Code, resp.CreditGrant, expires)
	}
}
