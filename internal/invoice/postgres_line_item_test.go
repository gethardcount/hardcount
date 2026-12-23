package invoice_test

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestPostgresLineItem_TaxabilityReasonRoundTrip is the regression test for
// issue #4 at the persistence boundary: the per-line `tax_reason` column
// stores Stripe's structured taxability_reason verbatim, and ListLineItems
// reads it back into the domain struct without normalization. The end-to-end
// chain is tested separately in the engine; this test pins the SQL itself.
func TestPostgresLineItem_TaxabilityReasonRoundTrip(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	store := invoice.NewPostgresStore(db)
	tenantID := testutil.CreateTestTenant(t, db, "TaxReason RoundTrip")

	// Three lines, each carrying a different Stripe-canonical reason to
	// prove the column doesn't collapse them onto a single value, and to
	// cover the cases that drive different PDF legends (customer_exempt
	// triggers the exemption legend; standard_rated and not_collecting
	// don't, which the dashboard relies on). CreateWithLineItems writes them,
	// as billing writes taxed lines.
	want := []string{"customer_exempt", "standard_rated", "not_collecting"}
	var lines []domain.InvoiceLineItem
	for _, reason := range want {
		lines = append(lines, domain.InvoiceLineItem{
			LineType:         domain.LineTypeBaseFee,
			Description:      "line " + reason,
			Quantity:         1,
			UnitAmountCents:  100,
			AmountCents:      100,
			TotalAmountCents: 100,
			Currency:         "USD",
			TaxabilityReason: reason,
		})
	}
	inv := seedDraftInvoiceWithLines(t, db, tenantID, lines)

	got, err := store.ListLineItems(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("list line items: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("ListLineItems returned %d items, want %d", len(got), len(want))
	}
	// One insert transaction gives the lines one created_at, so match them by
	// description, not by position.
	gotReasons := make(map[string]string, len(got))
	for _, it := range got {
		gotReasons[it.Description] = it.TaxabilityReason
	}
	for _, w := range want {
		if g := gotReasons["line "+w]; g != w {
			t.Errorf("line %q TaxabilityReason = %q, want %q (column must round-trip the Stripe-canonical reason)", "line "+w, g, w)
		}
	}
}

// TestPostgresLineItem_QuantityDecimalRoundTrip is the regression test for the
// fractional-usage quantity fix: a usage line's exact decimal quantity (e.g.
// 1.5 GPU-hours) must survive the store round-trip, while the integer Quantity
// column keeps the truncated value for back-compat (Stripe quantity_decimal
// parity). The line amount stays whole cents.
func TestPostgresLineItem_QuantityDecimalRoundTrip(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	store := invoice.NewPostgresStore(db)
	tenantID := testutil.CreateTestTenant(t, db, "QtyDecimal RoundTrip")

	// CreateWithLineItems writes the line, as billing writes usage lines.
	qty := decimal.RequireFromString("1.5")
	inv := seedDraftInvoiceWithLines(t, db, tenantID, []domain.InvoiceLineItem{{
		LineType:         domain.LineTypeUsage,
		Description:      "GPU-hours",
		Quantity:         qty.IntPart(), // 1 (truncated, back-compat)
		QuantityDecimal:  qty,           // 1.5 (exact)
		UnitAmountCents:  1000,
		AmountCents:      1500,
		TotalAmountCents: 1500,
		Currency:         "USD",
	}})

	got, err := store.ListLineItems(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("list line items: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ListLineItems returned %d items, want 1", len(got))
	}
	if !got[0].QuantityDecimal.Equal(qty) {
		t.Errorf("QuantityDecimal = %s, want 1.5 (decimal quantity must round-trip, not truncate to %d)", got[0].QuantityDecimal, got[0].Quantity)
	}
	if got[0].Quantity != 1 {
		t.Errorf("Quantity = %d, want 1 (truncated int kept for back-compat)", got[0].Quantity)
	}
}

// seedDraftInvoice creates the minimum fixture chain (customer → plan →
// subscription → invoice) and returns the draft invoice ID.
func seedDraftInvoice(t *testing.T, db *postgres.DB, tenantID string) string {
	t.Helper()
	return seedDraftInvoiceWithLines(t, db, tenantID, nil).ID
}

// seedDraftInvoiceWithLines is seedDraftInvoice with the invoice's line items
// written in the same insert. It returns the invoice.
func seedDraftInvoiceWithLines(t *testing.T, db *postgres.DB, tenantID string, lines []domain.InvoiceLineItem) domain.Invoice {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_add_line_item_test", DisplayName: "Line Item Tester",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	plan, err := pricing.NewPostgresStore(db).CreatePlan(ctx, tenantID, domain.Plan{
		Code: "line-item-plan", Name: "Line Item Plan", Currency: "USD",
		Status: domain.PlanActive,
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}

	periodStart := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	sub, err := subscription.NewPostgresStore(db).Create(ctx, tenantID, domain.Subscription{
		Code: "sub-line-item", DisplayName: "Line Item Sub",
		CustomerID:                cust.ID,
		Status:                    domain.SubscriptionActive,
		StartedAt:                 &periodStart,
		CurrentBillingPeriodStart: &periodStart, CurrentBillingPeriodEnd: bivPE(periodStart),
		PlanID: plan.ID,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}

	issuedAt := periodStart
	dueAt := periodStart.AddDate(0, 0, 30)
	inv, err := testutil.CreateInvoice(ctx, invoice.NewPostgresStore(db), tenantID, domain.Invoice{
		CustomerID: cust.ID, SubscriptionID: sub.ID,
		InvoiceNumber:      "HC-LINEITEM-001",
		Status:             domain.InvoiceDraft,
		PaymentStatus:      domain.PaymentPending,
		Currency:           "USD",
		BillingPeriodStart: periodStart,
		BillingPeriodEnd:   periodStart.AddDate(0, 1, 0),
		IssuedAt:           &issuedAt,
		DueAt:              &dueAt,
		NetPaymentTermDays: 30,
	}, lines)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}
	return inv
}
