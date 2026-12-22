package invoice_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// auto_charge_pending says the automatic charge will take the invoice. The
// write that pays, voids or fails the invoice clears it, so the API does not
// say a charge is coming when none is. A failed invoice left queued could also
// be charged unasked: a Collect whose confirm is lost puts it back to pending.
func TestTerminalTransitions_ClearAutoChargePending(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "ACP Terminal")
	store := invoice.NewPostgresStore(db)

	acp := func(id string) bool {
		t.Helper()
		inv, err := store.Get(ctx, tenantID, id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		return inv.AutoChargePending
	}

	t.Run("card settle clears it (every MarkPaid variant converges here)", func(t *testing.T) {
		inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-ACP-SETTLE")
		if _, _, err := store.MarkPaidCardSettlementTransition(ctx, tenantID, inv.ID, "pi_acp_settle", time.Now().UTC(), 0, nil); err != nil {
			t.Fatalf("settle: %v", err)
		}
		if acp(inv.ID) {
			t.Error("paid invoice must not answer auto_charge_pending=true")
		}
	})

	t.Run("void clears it", func(t *testing.T) {
		inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-ACP-VOID")
		if _, err := store.Void(ctx, tenantID, inv.ID, nil, nil); err != nil {
			t.Fatalf("void: %v", err)
		}
		if acp(inv.ID) {
			t.Error("voided invoice must not answer auto_charge_pending=true")
		}
	})

	t.Run("a declined charge clears it", func(t *testing.T) {
		inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-ACP-DECLINE")
		stampOutcome(t, db, store, ctx, tenantID, inv.ID, domain.PaymentFailed, "pi_acp_f", "card_declined")
		if acp(inv.ID) {
			t.Error("a failed invoice must leave the queue: only Collect payment charges it")
		}
	})
}
