package credit_test

import (
	"context"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A second ledger entry for the same source (here, one top-up's commit grant)
// with the same amount hits the source's unique index: "already exists". A
// different amount means two computations disagree, so it gets its own error
// (credit_source_amount_mismatch), which no caller can take for "already
// exists".
func TestAppendEntry_SameSourceDifferentAmountIsRefused(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Credit Same Source")
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{ExternalID: "cus_same_source", DisplayName: "Same Source"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	store := credit.NewPostgresStore(db)
	entry := func(amount int64) domain.CreditLedgerEntry {
		return domain.CreditLedgerEntry{
			CustomerID: cust.ID, EntryType: domain.CreditGrant, Currency: "USD", AmountCents: amount,
			Description: "Top-up — invoice INV-1", GrantKind: domain.GrantKindCommit, SourceInvoiceID: "hc_inv_same_source",
		}
	}

	if _, err := store.AppendEntry(ctx, tenantID, entry(5000)); err != nil {
		t.Fatalf("first entry: %v", err)
	}
	_, err = store.AppendEntry(ctx, tenantID, entry(5000))
	if !errors.Is(err, errs.ErrAlreadyExists) || errs.Code(err) != "credit_commit_fund_taken" {
		t.Fatalf("same amount again: err = %v (code %q), want already exists", err, errs.Code(err))
	}
	_, err = store.AppendEntry(ctx, tenantID, entry(7000))
	if errs.Code(err) != "credit_source_amount_mismatch" {
		t.Fatalf("different amount: err = %v (code %q), want credit_source_amount_mismatch", err, errs.Code(err))
	}
	if errors.Is(err, errs.ErrAlreadyExists) {
		t.Fatal("a mismatch must not look like an already-exists replay — a caller that treats a replay as done would swallow it")
	}
	bal, err := testutil.BalanceUSD(store.GetBalance(ctx, tenantID, cust.ID))
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal.BalanceCents != 5000 {
		t.Errorf("balance = %d, want 5000 (only the first entry)", bal.BalanceCents)
	}
}
