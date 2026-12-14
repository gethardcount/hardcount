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
