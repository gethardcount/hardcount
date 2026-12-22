package payment_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// seedPayable inserts a customer + a finalized, payable invoice (the
// precondition both audited emission sites share: the token flow needs an
// invoice to point at, ClaimOpenAudited re-checks payability under FOR SHARE).
// Same shape as token_consume_integration_test.go / checkout_claim_integration_test.go.
func seedPayable(t *testing.T, db *postgres.DB, ctx context.Context, tenantID string) (custID, invID string) {
	t.Helper()
	suffix := postgres.NewID("s")
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_" + suffix, DisplayName: "InTx Audit",
	})
	if err != nil {
		t.Fatalf("seed customer: %v", err)
	}
	now := time.Now().UTC()
	issued := now
	inv, err := invoice.NewPostgresStore(db).CreateWithLineItems(ctx, tenantID, domain.Invoice{
		CustomerID: cust.ID, InvoiceNumber: "INV-" + suffix[len(suffix)-8:],
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
		Currency: "USD", SubtotalCents: 10000, TotalAmountCents: 10000, AmountDueCents: 10000,
		BillingPeriodStart: now.Add(-time.Hour), BillingPeriodEnd: now, IssuedAt: &issued,
	}, nil)
	if err != nil {
		t.Fatalf("seed invoice: %v", err)
	}
	return cust.ID, inv.ID
}

// auditRowsFor returns the audit rows recorded against one resource whose
// metadata `action` key matches — the emission sites here all use the frozen
// wire action "update" and distinguish the business event in metadata.
func auditRowsFor(t *testing.T, ctx context.Context, logger *audit.Logger, tenantID, resourceType, resourceID, metaAction string) []domain.AuditEntry {
	t.Helper()
	rows, _, err := logger.Query(ctx, tenantID, audit.QueryFilter{
		ResourceType: resourceType, ResourceID: resourceID,
	})
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	var out []domain.AuditEntry
	for _, r := range rows {
		if r.Metadata["action"] == metaAction {
			out = append(out, r)
		}
	}
	return out
}

// TestCheckoutClaimAudit_SharedFate pins the ADR-090 emission hook on
// CheckoutSessionStore.ClaimOpenAudited (the hosted-invoice-pay claim, which
// shipped with no fault injection):
//
//   - the WINNER (the call that created the claim) emits exactly once, and the
//     claim row + audit row commit together;
//   - an emit failure ABORTS the claim — no open claim is left behind to block
//     the next Pay click, and no audit row survives;
//   - the LOSER / reuse path (an open claim already exists) mutates nothing new
//     and therefore records nothing — otherwise every re-click of the Pay button
//     would log a fresh "checkout started" for a session that was never minted.
func TestCheckoutClaimAudit_SharedFate(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 60*time.Second)
	defer cancel()
	tenantID := testutil.CreateTestTenant(t, db, "Claim InTx Audit")

	store := payment.NewCheckoutSessionStore(db)
	logger := audit.NewLogger(db)

	emitFor := func(invID string, calls *int) func(*sql.Tx, payment.CheckoutClaim) error {
		return func(tx *sql.Tx, claim payment.CheckoutClaim) error {
			*calls++
			return logger.LogInTx(ctx, tx, audit.Entry{
				Action:       domain.AuditActionUpdate,
				ResourceType: "invoice",
				ResourceID:   invID,
				Metadata: map[string]any{
					"action":       "hosted_checkout_started",
					"amount_cents": claim.AmountCents,
					"claim_id":     claim.ID,
				},
			})
		}
	}

	t.Run("winner emits once and commits the claim", func(t *testing.T) {
		_, invID := seedPayable(t, db, ctx, tenantID)

		calls := 0
		claim, winner, err := store.ClaimOpenAudited(ctx, tenantID, invID, 10000, "USD", false, emitFor(invID, &calls))
		if err != nil || !winner {
			t.Fatalf("claim: winner=%v err=%v, want true/nil", winner, err)
		}
		if calls != 1 {
			t.Fatalf("emit calls = %d, want exactly 1", calls)
		}
		rows := auditRowsFor(t, ctx, logger, tenantID, "invoice", invID, "hosted_checkout_started")
		if len(rows) != 1 {
			t.Fatalf("want exactly one checkout-started audit row; got %d: %+v", len(rows), rows)
		}
		if rows[0].Metadata["claim_id"] != claim.ID {
			t.Errorf("audit metadata claim_id: got %v, want %s", rows[0].Metadata["claim_id"], claim.ID)
		}
		// The claim row committed with it.
		open, err := store.GetOpenForInvoice(ctx, tenantID, invID)
		if err != nil {
			t.Fatalf("open claim after winner: %v", err)
		}
		if open.ID != claim.ID {
			t.Errorf("open claim = %s, want the winner's %s", open.ID, claim.ID)
		}
	})

	t.Run("emit failure rolls the claim back", func(t *testing.T) {
		_, invID := seedPayable(t, db, ctx, tenantID)

		calls := 0
		inner := emitFor(invID, &calls)
		_, winner, err := store.ClaimOpenAudited(ctx, tenantID, invID, 10000, "USD", false,
			func(tx *sql.Tx, claim payment.CheckoutClaim) error {
				if err := inner(tx, claim); err != nil {
					return err
				}
				return errors.New("injected audit failure")
			})
		if err == nil {
			t.Fatal("claim must fail when its audit emission fails (shared fate)")
		}
		if winner {
			t.Error("winner=true on a rolled-back claim")
		}
		if calls != 1 {
			t.Fatalf("emit calls = %d, want 1", calls)
		}
		if rows := auditRowsFor(t, ctx, logger, tenantID, "invoice", invID, "hosted_checkout_started"); len(rows) != 0 {
			t.Errorf("audit row survived the rolled-back claim: %+v", rows)
		}
		// No orphan claim: the next Pay click can still mint one (a leaked open
		// claim would send the customer to a session that was never created).
		if _, err := store.GetOpenForInvoice(ctx, tenantID, invID); !errors.Is(err, errs.ErrNotFound) {
			t.Fatalf("open claim after rollback: err = %v, want ErrNotFound (the claim leaked)", err)
		}
		retryCalls := 0
		if _, winner, err := store.ClaimOpenAudited(ctx, tenantID, invID, 10000, "USD", false, emitFor(invID, &retryCalls)); err != nil || !winner {
			t.Fatalf("retry claim after rollback: winner=%v err=%v — the aborted claim poisoned the invoice", winner, err)
		}
	})

	t.Run("loser reusing an open claim emits nothing", func(t *testing.T) {
		_, invID := seedPayable(t, db, ctx, tenantID)

		winnerCalls := 0
		first, winner, err := store.ClaimOpenAudited(ctx, tenantID, invID, 10000, "USD", false, emitFor(invID, &winnerCalls))
		if err != nil || !winner {
			t.Fatalf("first claim: winner=%v err=%v", winner, err)
		}

		// Second call while the open claim stands: the partial unique index sends
		// it down the loser protocol — it gets the WINNER's row and records nothing.
		loserCalls := 0
		second, winner, err := store.ClaimOpenAudited(ctx, tenantID, invID, 10000, "USD", false, emitFor(invID, &loserCalls))
		if err != nil {
			t.Fatalf("second claim: %v", err)
		}
		if winner {
			t.Fatal("second claim won; the open-claim uniqueness guard must make it a loser")
		}
		if second.ID != first.ID {
			t.Fatalf("loser holds claim %s, want the winner's %s", second.ID, first.ID)
		}
		if loserCalls != 0 {
			t.Errorf("loser fired emit %d time(s); a reused claim mutates nothing and must record nothing", loserCalls)
		}
		if rows := auditRowsFor(t, ctx, logger, tenantID, "invoice", invID, "hosted_checkout_started"); len(rows) != 1 {
			t.Errorf("audit rows after reuse = %d, want 1 (the winner's only)", len(rows))
		}
	})
}
