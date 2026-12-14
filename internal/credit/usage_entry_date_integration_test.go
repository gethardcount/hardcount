package credit_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestApplyToInvoice_DatedNoEarlierThanTheNewestEntry: a draw whose instant
// was read before a top-up was written, and which spends that top-up, is
// dated just after the top-up. Dated at its own instant, it would come first
// in the ledger and show a balance below zero.
//
// Mutation: drop the GREATEST from ApplyToInvoiceAtomic's insert; the usage
// row comes before the top-up, at -$39.00.
func TestApplyToInvoice_DatedNoEarlierThanTheNewestEntry(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	svc := credit.NewService(credit.NewPostgresStore(db))
	tenantID := testutil.CreateTestTenant(t, db, "Usage entry date")
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{ExternalID: "cus_entry_date", DisplayName: "Entry Date"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	drawAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	for _, g := range []struct {
		at    time.Time
		cents int64
	}{{drawAt.Add(-time.Hour), 1000}, {drawAt.Add(time.Second), 10000}} {
		if _, err := svc.Grant(clock.WithEffectiveNow(ctx, g.at), tenantID, credit.GrantInput{
			Currency: "USD", CustomerID: cust.ID, AmountCents: g.cents, Description: "grant",
		}); err != nil {
			t.Fatalf("grant: %v", err)
		}
	}
	inv := createOpenInvoice(t, ctx, invoice.NewPostgresStore(db), tenantID, cust.ID, 4900)

	if _, err := svc.ApplyToInvoice(clock.WithEffectiveNow(ctx, drawAt), tenantID, cust.ID, inv.ID, 4900, inv.InvoiceNumber); err != nil {
		t.Fatalf("apply: %v", err)
	}

	rows, err := svc.ListEntries(ctx, credit.ListFilter{TenantID: tenantID, CustomerID: cust.ID, Sort: "created_at", SortDir: "asc", Limit: 10})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprintf("%s %d %d", r.EntryType, r.AmountCents, r.BalanceAfter))
	}
	if want := "grant 1000 1000; grant 10000 11000; usage -4900 6100"; strings.Join(got, "; ") != want {
		t.Errorf("ledger = %s, want %s", strings.Join(got, "; "), want)
	}
	if top, use := rows[1].CreatedAt, rows[2].CreatedAt; !use.Equal(top.Add(time.Microsecond)) {
		t.Errorf("usage dated %v, want just after the top-up at %v", use, top)
	}
}

// TestApplyToInvoice_PeriodInTheTenantZone: an invoice with no zone of its
// own (made before ADR-077) names its period in the tenant's zone, as its
// page does. In UTC, Asia/Kolkata's March starts on Feb 28.
//
// Mutation: read only i.billing_timezone; the text says Feb 28.
func TestApplyToInvoice_PeriodInTheTenantZone(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	svc := credit.NewService(credit.NewPostgresStore(db))
	tenantID := testutil.CreateTestTenant(t, db, "Period zone")
	tx, err := db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin bypass: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO tenant_settings (tenant_id, timezone) VALUES ($1, 'Asia/Kolkata')
		ON CONFLICT (tenant_id) DO UPDATE SET timezone = 'Asia/Kolkata'`, tenantID); err != nil {
		t.Fatalf("set zone: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{ExternalID: "cus_period_zone", DisplayName: "Period Zone"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	if _, err := svc.Grant(ctx, tenantID, credit.GrantInput{Currency: "USD", CustomerID: cust.ID, AmountCents: 1000, Description: "grant"}); err != nil {
		t.Fatalf("grant: %v", err)
	}
	kolkata, _ := time.LoadLocation("Asia/Kolkata")
	issuedAt := time.Date(2026, 4, 1, 0, 0, 0, 0, kolkata)
	inv, err := invoice.NewPostgresStore(db).CreateWithLineItems(ctx, tenantID, domain.Invoice{
		BillingReason: domain.BillingReasonSubscriptionCycle, InvoiceNumber: "ZONE-1", CustomerID: cust.ID,
		Status: domain.InvoiceDraft, PaymentStatus: domain.PaymentPending, Currency: "USD",
		SubtotalCents: 500, TotalAmountCents: 500, AmountDueCents: 500,
		BillingPeriodStart: time.Date(2026, 3, 1, 0, 0, 0, 0, kolkata), BillingPeriodEnd: issuedAt, IssuedAt: &issuedAt,
	}, nil)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}

	if _, err := svc.ApplyToInvoice(ctx, tenantID, cust.ID, inv.ID, 500, inv.InvoiceNumber); err != nil {
		t.Fatalf("apply: %v", err)
	}

	rows, err := svc.ListEntries(ctx, credit.ListFilter{TenantID: tenantID, CustomerID: cust.ID, Sort: "created_at", SortDir: "asc", Limit: 10})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if got, want := rows[len(rows)-1].Description, "Applied to invoice ZONE-1 for Mar 1, 2026 – Mar 31, 2026"; got != want {
		t.Errorf("usage entry = %q, want %q", got, want)
	}
}
