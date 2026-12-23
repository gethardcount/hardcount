package invoice_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// An invoice's lines share their created_at: one action writes them on its
// one instant. They come back in one order on every read, by id, which is the
// order they were written in (ids are xids). Each read runs with the rows
// stored in both orders: a tie the query leaves open comes back in the order
// Postgres reads the rows, so one of the two orders shows it.
func TestInvoiceLineItems_ATieOnCreatedAtSortsByID(t *testing.T) {
	db := testutil.SetupTestDB(t)
	at := time.Date(2026, 4, 1, 0, 0, 1, 0, time.UTC)
	ctx := clock.WithEffectiveNow(postgres.WithLivemode(context.Background(), false), at)
	tenantID := testutil.CreateTestTenant(t, db, "Line Ties")
	store := invoice.NewPostgresStore(db)

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{ExternalID: "cus_line_ties", DisplayName: "Line Ties"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	ps := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	line := func(desc string) domain.InvoiceLineItem {
		return domain.InvoiceLineItem{LineType: domain.LineTypeBaseFee, Description: desc, Quantity: 1,
			UnitAmountCents: 1000, AmountCents: 1000, TotalAmountCents: 1000, Currency: "USD"}
	}
	inv, err := testutil.CreateInvoice(ctx, store, tenantID, domain.Invoice{
		CustomerID: cust.ID, InvoiceNumber: "HC-LINE-TIES", Status: domain.InvoiceDraft,
		PaymentStatus: domain.PaymentPending, Currency: "USD",
		SubtotalCents: 2000, TotalAmountCents: 2000, AmountDueCents: 2000,
		BillingPeriodStart: ps, BillingPeriodEnd: ps.AddDate(0, 1, 0),
	}, []domain.InvoiceLineItem{line("first"), line("second")})
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}
	items, err := store.ListLineItems(ctx, tenantID, inv.ID)
	if err != nil || len(items) != 2 {
		t.Fatalf("ListLineItems: %d lines, %v; want 2", len(items), err)
	}
	if !items[0].CreatedAt.Equal(items[1].CreatedAt) {
		t.Fatalf("lines created at %v and %v; want one shared instant", items[0].CreatedAt, items[1].CreatedAt)
	}
	lo, hi := items[0].ID, items[1].ID
	if hi < lo {
		lo, hi = hi, lo
	}

	for _, o := range []struct{ name, first, second string }{
		{"the lower id stored first", lo, hi},
		{"the higher id stored first", hi, lo},
	} {
		reinsert(t, db, ctx, tenantID, "invoice_line_items", o.first)
		reinsert(t, db, ctx, tenantID, "invoice_line_items", o.second)
		got, err := store.ListLineItems(ctx, tenantID, inv.ID)
		if err != nil {
			t.Fatalf("ListLineItems: %v", err)
		}
		if ids := []string{got[0].ID, got[1].ID}; !equalIDs(ids, []string{lo, hi}) {
			t.Errorf("%s: got %v; want %v", o.name, ids, []string{lo, hi})
		}
	}
}

// reinsert deletes a row and inserts it again, unchanged, in one statement:
// its new version is stored after every other row, with new index entries.
// It runs in the tenant's transaction, so the row's mode trigger sees the
// session's mode.
func reinsert(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, table, id string) {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `WITH d AS (DELETE FROM `+table+` WHERE id = $1 RETURNING *) INSERT INTO `+table+` SELECT * FROM d`, id); err != nil {
		t.Fatalf("reinsert %s %s: %v", table, id, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func equalIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
