package invoice_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// seedOpenClaim inserts an open checkout claim for the invoice (raw SQL —
// the payment package owns the store; these tests lock the INVOICE store's
// choke-point behavior).
func seedOpenClaim(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, invoiceID string) string {
	t.Helper()
	id := postgres.NewID("hc_cks")
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO checkout_sessions (id, tenant_id, invoice_id, livemode, amount_cents, currency, status)
		VALUES ($1, $2, $3, false, 1000, 'USD', 'open')
	`, id, tenantID, invoiceID); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return id
}

func claimStatus(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, claimID string) string {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM checkout_sessions WHERE id = $1`, claimID).Scan(&status); err != nil {
		t.Fatalf("read claim: %v", err)
	}
	return status
}

// TestChokePointCloses locks the ADR-068 rule that EVERY exit from the
// payable state closes open checkout claims IN the exiting transaction —
// at the store choke points, not per-call-site hooks. Mutation seam: strip
// any of the three close statements and its subtest fails with status
// 'open' (the pre-fix "stored open session for a settled invoice" race).
func TestChokePointCloses(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("mark paid settles claims", func(t *testing.T) {
		tenantID := testutil.CreateTestTenant(t, db, "Choke MarkPaid")
		store := invoice.NewPostgresStore(db)
		invID := seedFinalizedInvoice(t, db, ctx, tenantID)
		claimID := seedOpenClaim(t, db, ctx, tenantID, invID)
		if _, err := store.MarkPaid(ctx, tenantID, invID, "pi_x", now); err != nil {
			t.Fatalf("mark paid: %v", err)
		}
		if got := claimStatus(t, db, ctx, tenantID, claimID); got != "invoice_settled" {
			t.Fatalf("claim after MarkPaid = %q, want invoice_settled (in-tx choke close)", got)
		}
	})

	t.Run("void settles claims", func(t *testing.T) {
		tenantID := testutil.CreateTestTenant(t, db, "Choke Void")
		store := invoice.NewPostgresStore(db)
		invID := seedFinalizedInvoice(t, db, ctx, tenantID)
		claimID := seedOpenClaim(t, db, ctx, tenantID, invID)
		if _, err := store.UpdateStatusWithReversalPrior(ctx, tenantID, invID, domain.InvoiceVoided, nil); err != nil {
			t.Fatalf("void: %v", err)
		}
		if got := claimStatus(t, db, ctx, tenantID, claimID); got != "invoice_settled" {
			t.Fatalf("claim after void = %q, want invoice_settled", got)
		}
	})

	t.Run("credit application supersedes claims", func(t *testing.T) {
		tenantID := testutil.CreateTestTenant(t, db, "Choke Credit")
		store := invoice.NewPostgresStore(db)
		invID := seedFinalizedInvoice(t, db, ctx, tenantID)
		claimID := seedOpenClaim(t, db, ctx, tenantID, invID)
		// Credit pays only a usage invoice. An open claim on one is a payment
		// page opened before usage invoices stopped taking cards.
		markUsageInvoice(t, db, ctx, tenantID, invID)

		// Partial credit through the LIVE balance-credit writer
		// (credit.ApplyToInvoiceAtomic): the open claim's minted amount is
		// now stale — it must supersede in the same tx (ADR-068). Pre-fix
		// (2026-07-21 derived-data audit) the supersede lived only on the
		// CN-issue writer and the since-deleted invoice.ApplyCredits, so a
		// customer paying the stale session after a credit overpaid.
		inv, err := store.Get(ctx, tenantID, invID)
		if err != nil {
			t.Fatalf("get invoice: %v", err)
		}
		creditStore := credit.NewPostgresStore(db)
		if _, err := creditStore.AppendEntry(ctx, tenantID, domain.CreditLedgerEntry{
			Currency:    "USD",
			CustomerID:  inv.CustomerID,
			EntryType:   domain.CreditGrant,
			AmountCents: 400,
			Description: "choke-close test grant",
		}); err != nil {
			t.Fatalf("grant credit: %v", err)
		}
		applied, err := creditStore.ApplyToInvoiceAtomic(ctx, tenantID, inv.CustomerID, invID, inv.InvoiceNumber, inv.AmountDueCents, time.Now())
		if err != nil {
			t.Fatalf("apply credits: %v", err)
		}
		if applied != 400 {
			t.Fatalf("applied = %d, want 400 (full balance)", applied)
		}
		if got := claimStatus(t, db, ctx, tenantID, claimID); got != "superseded" {
			t.Fatalf("claim after partial credit = %q, want superseded", got)
		}
	})
}

// countRows runs a count query on the tenant's rows.
func countRows(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, query string, args ...any) int {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var n int
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&n); err != nil && err != sql.ErrNoRows {
		t.Fatalf("count: %v", err)
	}
	return n
}
