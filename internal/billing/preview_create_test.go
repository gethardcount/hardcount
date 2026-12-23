package billing

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// stubCustomers is a CustomerLookup that returns a canned customer for
// known IDs and ErrNotFound otherwise. Tests assert RLS-by-construction
// by setting unknown IDs.
type stubCustomers struct {
	known map[string]domain.Customer
}

func (s *stubCustomers) Get(_ context.Context, _, id string) (domain.Customer, error) {
	if c, ok := s.known[id]; ok {
		return c, nil
	}
	return domain.Customer{}, errs.ErrNotFound
}

// stubSubscriptions answers the active subscription of each customer.
type stubSubscriptions struct {
	byCustomerID map[string]domain.Subscription
}

func (s *stubSubscriptions) ActiveByCustomer(_ context.Context, _, customerID string) (domain.Subscription, bool, error) {
	sub, ok := s.byCustomerID[customerID]
	return sub, ok, nil
}

// timePtr returns a pointer to its argument — handy for setting
// CurrentBillingPeriodStart / CurrentBillingPeriodEnd on test fixtures
// without local variables.
func timePtr(t time.Time) *time.Time { return &t }

// TestCreatePreview_CustomerHasNoPeriod: an active subscription with no
// current period (old data) answers customer_has_no_plan, as no plan does
// (TestCreatePreview_CustomerHasNoPlan).
func TestCreatePreview_CustomerHasNoPeriod(t *testing.T) {
	svc := &PreviewService{
		customers:     &stubCustomers{known: map[string]domain.Customer{"hc_cus_abc": {}}},
		subscriptions: &stubSubscriptions{byCustomerID: map[string]domain.Subscription{"hc_cus_abc": {ID: "hc_sub_old", Status: domain.SubscriptionActive}}},
	}
	if _, err := svc.CreatePreview(context.Background(), "t1", "hc_cus_abc"); errs.Code(err) != "customer_has_no_plan" {
		t.Errorf("err = %v (code %q), want customer_has_no_plan", err, errs.Code(err))
	}
}

// TestCreatePreview_BlankCustomerID surfaces the customer_id required
// error before any store calls — keeps the error shape symmetric with
// the customer-usage surface (errs.Required("customer_id")).
func TestCreatePreview_BlankCustomerID(t *testing.T) {
	svc := &PreviewService{
		customers:     &stubCustomers{},
		subscriptions: &stubSubscriptions{},
	}
	_, err := svc.CreatePreview(context.Background(), "t1", "  ")
	if err == nil {
		t.Fatal("expected error")
	}
	if errs.Field(err) != "customer_id" {
		t.Errorf("field: got %q want customer_id", errs.Field(err))
	}
}

// TestCreatePreview_CustomerNotFound is the RLS-by-construction case:
// cross-tenant IDs return ErrNotFound at the customer lookup, which the
// handler maps to 404. No subscription / pricing reads happen.
func TestCreatePreview_CustomerNotFound(t *testing.T) {
	svc := &PreviewService{
		customers:     &stubCustomers{known: map[string]domain.Customer{}},
		subscriptions: &stubSubscriptions{},
	}
	_, err := svc.CreatePreview(context.Background(), "t1", "hc_cus_other")
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

// TestDecodeCreatePreviewRequest: the body names a customer and nothing
// else. An empty body decodes as {}, and period and subscription_id, which
// v0.15.0 took, are refused as unknown keys, not ignored.
func TestDecodeCreatePreviewRequest(t *testing.T) {
	for _, tc := range []struct {
		body    string
		wantErr bool
		want    string
	}{
		{body: ""},
		{body: `{"customer_id":"hc_cus_abc"}`, want: "hc_cus_abc"},
		{body: `{`, wantErr: true},
		{body: `{"customer_id":"hc_cus_abc","subscription_id":"hc_sub_xyz"}`, wantErr: true},
		{body: `{"customer_id":"hc_cus_abc","period":{"from":"2026-04-01T00:00:00Z","to":"2026-05-01T00:00:00Z"}}`, wantErr: true},
	} {
		var wire CreatePreviewWireRequest
		err := respond.DecodeBody(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body)), &wire, respond.EmptyBodyOK)
		if (err != nil) != tc.wantErr || (!tc.wantErr && wire.CustomerID != tc.want) {
			t.Errorf("body %q: customer_id %q, err %v; want %q, error %v", tc.body, wire.CustomerID, err, tc.want, tc.wantErr)
		}
	}
}

// TestComputePreviewTotals exercises the per-currency rollup —
// insertion-stable order, single-currency one-entry, multi-currency
// distinct entries, blank-currency lines (e.g. zero-fee plans) excluded.
func TestComputePreviewTotals(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		totals := mustPreviewTotals(t, nil)
		if len(totals) != 0 {
			t.Errorf("expected empty totals, got %d", len(totals))
		}
	})

	t.Run("single currency", func(t *testing.T) {
		totals := mustPreviewTotals(t, []PreviewLine{
			{Currency: "USD", AmountCents: 100},
			{Currency: "USD", AmountCents: 250},
		})
		if len(totals) != 1 {
			t.Fatalf("expected 1 entry, got %d", len(totals))
		}
		if totals[0].Currency != "USD" || totals[0].AmountCents != 350 {
			t.Errorf("got %+v", totals[0])
		}
	})

	t.Run("multi currency stable order", func(t *testing.T) {
		totals := mustPreviewTotals(t, []PreviewLine{
			{Currency: "USD", AmountCents: 100},
			{Currency: "EUR", AmountCents: 200},
			{Currency: "USD", AmountCents: 50},
		})
		if len(totals) != 2 {
			t.Fatalf("expected 2 entries, got %d", len(totals))
		}
		// USD seen first → position 0
		if totals[0].Currency != "USD" || totals[0].AmountCents != 150 {
			t.Errorf("totals[0]: got %+v", totals[0])
		}
		if totals[1].Currency != "EUR" || totals[1].AmountCents != 200 {
			t.Errorf("totals[1]: got %+v", totals[1])
		}
	})

	t.Run("blank-currency lines excluded", func(t *testing.T) {
		totals := mustPreviewTotals(t, []PreviewLine{
			{Currency: "", AmountCents: 999},
			{Currency: "USD", AmountCents: 100},
		})
		if len(totals) != 1 {
			t.Fatalf("expected 1 entry, got %d", len(totals))
		}
		if totals[0].AmountCents != 100 {
			t.Errorf("expected 100, got %d", totals[0].AmountCents)
		}
	})
}

func mustPreviewTotals(t *testing.T, lines []PreviewLine) []PreviewTotal {
	t.Helper()
	totals, err := computePreviewTotals(lines)
	if err != nil {
		t.Fatalf("computePreviewTotals: %v", err)
	}
	return totals
}
