package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// One crediting rule for unused prepaid time (ADR-118 amendment 2026-10-22):
// a cancel credits the invoice that charged the unused time, newest charging
// invoice first (Stripe: "based on the last price billed"). A plan-change
// invoice that a release before migration 00254 cut in the period is one of
// those invoices.
//
// Driven over the real server and Postgres. Fixture: plan Team, $10 a seat a
// month, in advance, on the rig's 1c/call meter. The subscription starts
// Sep 1, 2026 with 5 seats, so the period is [Sep 1, Oct 1): 30 days. No tax.
//
// Mutation seams (each run against the real store):
//   - sort the candidates oldest first → T4 fails;
//   - cap an in-flight invoice like an unpaid one → only the domain table
//     test fails. T6 still passes: a real in-flight invoice still has its
//     full amount due, so both caps agree. They differ only on a paid
//     invoice forced back to processing (FLOW C2), which no writer does.

var (
	ocP0   = time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	ocUp   = time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC) // 15 of 30 days left
	ocDown = time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC) // 10 of 30 days left
)

type seatRig struct {
	*lagRig
	planTeam string
	baseID   string // the invoice that billed the period's first base fee
}

// newSeatRig creates the Team plan and a subscription with seats Team seats
// starting at start (calendar billing).
func newSeatRig(t *testing.T, start time.Time, seats int) *seatRig {
	t.Helper()
	return newSeatRigGranted(t, start, seats, 0)
}

// newSeatRigGranted is newSeatRig with grantCents of customer credit granted
// before the subscription, so its first invoice applies them. 0 grants
// nothing.
func newSeatRigGranted(t *testing.T, start time.Time, seats int, grantCents int64) *seatRig {
	t.Helper()
	r := &seatRig{lagRig: newLagRigBare(t, "in_advance", grantCents)}
	r.planTeam = r.newPlan("team", "in_advance", 1000)
	sub := r.must(http.MethodPost, "/v1/subscriptions", start, map[string]any{
		"code": "seat-sub", "display_name": "Seat Sub", "customer_id": r.custID, "billing_time": "calendar",
		"items": []map[string]any{{"plan_id": r.planTeam, "quantity": seats}},
	}, http.StatusCreated)
	r.subID = sub["id"].(string)
	r.itemA = r.sub().Items[0].ID
	r.baseID = r.firstInvoiceID()
	return r
}

func (r *seatRig) pay(invID string, at time.Time) {
	r.t.Helper()
	r.must(http.MethodPost, "/v1/invoices/"+invID+"/record-payment", at, map[string]any{"note": "fixture"}, http.StatusOK)
}

// wantNotes checks the sum of the invoice's credit notes that are not voided.
func (r *seatRig) wantNotes(what, invID string, want int) {
	r.t.Helper()
	if got := r.creditNoteTotalOn(invID); got != want {
		r.t.Errorf("%s: credit notes sum to %dc, want %dc", what, got, want)
	}
}

// upgradeTo8 is the shared start of T4: 5 seats, the base invoice paid, then
// 8 seats from Sep 16, with a $15.00 invoice for them (3 seats x $10 x
// 15/30), which payUpgrade pays. The seat increase and its invoice are what a
// release before migration 00254 left when it changed the quantity in the
// middle of the period: the item moved to 8 seats at Sep 16, and a
// subscription_update invoice headed [Sep 16, Oct 1) whose base line carries
// no period. It returns that invoice's id.
func (r *seatRig) upgradeTo8(payUpgrade bool) string {
	r.t.Helper()
	r.pay(r.baseID, ocP0.Add(time.Hour))
	ctx := uwCtx(ocUp)
	testutil.EarlierReleaseItemChange(r.t, ctx, r.db, r.tenantID, r.itemA, ocUp, r.planTeam, 8, "quantity")
	periodEnd := ocP0.AddDate(0, 1, 0)
	up, err := invoice.NewPostgresStore(r.db).CreateWithLineItems(ctx, r.tenantID, domain.Invoice{
		CustomerID: r.custID, SubscriptionID: r.subID, InvoiceNumber: "HC-EARLIER-UPGRADE",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
		BillingReason: domain.BillingReasonSubscriptionUpdate, Currency: "USD",
		SubtotalCents: 1500, TotalAmountCents: 1500, AmountDueCents: 1500,
		BillingPeriodStart: ocUp, BillingPeriodEnd: periodEnd,
		IssuedAt: &ocUp, DueAt: &ocUp, CreatedAt: ocUp,
	}, []domain.InvoiceLineItem{{
		LineType: domain.LineTypeBaseFee, Description: "team - base fee (3 seats, prorated 15/30 days)",
		Quantity: 3, UnitAmountCents: 500, AmountCents: 1500, TotalAmountCents: 1500, Currency: "USD",
	}})
	if err != nil {
		r.t.Fatalf("write the earlier release's upgrade invoice: %v", err)
	}
	if payUpgrade {
		r.pay(up.ID, ocUp.Add(time.Hour))
	}
	return up.ID
}

// T4: from upgradeTo8's state, a cancel on Sep 21 owes $26.67 (8 seats x
// $10 x 10/30): $15.00 on the upgrade invoice, $11.67 on the base. The
// unused-share weights gave $10.00 / $16.67.
//
// The variant bills the base on a renewal invoice that also carries $500 of
// August usage. A weight by subtotal sent nearly all of the credit to it; the
// split stays $15.00 / $11.67.
func TestE2E_OneCreditRule_CancelNewestFirst(t *testing.T) {
	t.Run("base on the first invoice", func(t *testing.T) {
		r := newSeatRig(t, ocP0, 5)
		up := r.upgradeTo8(true)
		r.cancelNow(ocDown)
		r.wantNotes("upgrade invoice", up, 1500)
		r.wantNotes("base invoice", r.baseID, 1167)
	})

	t.Run("base on a renewal invoice with August usage", func(t *testing.T) {
		aug := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
		r := newSeatRig(t, aug, 5)
		r.pay(r.baseID, aug.Add(time.Hour))
		r.ingest(aug.AddDate(0, 0, 9), 50000)
		r.run(ocP0.Add(time.Minute))
		renewal := r.cycleInvoice(r.invoices(), ocP0)
		if renewal.subtotal != 55000 {
			r.logInvoices(r.invoices())
			t.Fatalf("renewal subtotal = %dc, want 55000c (Sep base 5000c + Aug usage 50000c)", renewal.subtotal)
		}
		r.baseID = renewal.id
		up := r.upgradeTo8(true)
		r.cancelNow(ocDown)
		r.wantNotes("upgrade invoice", up, 1500)
		r.wantNotes("renewal invoice", renewal.id, 1167)
	})
}

// chargeInFlight records a processing charge on the invoice through the
// writer the charge path and the webhook use.
func (r *seatRig) chargeInFlight(invID, pi string, at time.Time) {
	r.t.Helper()
	store := invoice.NewPostgresStore(r.db)
	ctx := uwCtx(at)
	inv, err := store.Get(ctx, r.tenantID, invID)
	if err != nil {
		r.t.Fatalf("read invoice: %v", err)
	}
	if _, applied, err := store.StampChargeOutcome(ctx, r.tenantID, invID, inv.ChargeAttemptSeq, domain.PaymentProcessing, pi, ""); err != nil || !applied {
		r.t.Fatalf("stamp processing: applied=%v err=%v", applied, err)
	}
}

// T6: a cancel while the base charge is in flight drafts a note sized off what
// the invoice can still be credited (total − credited), and Issue holds it
// until the charge settles. Cancel on Sep 16: $25.00 of unused time.
func TestE2E_OneCreditRule_InFlightCancelDrafts(t *testing.T) {
	r := newSeatRig(t, ocP0, 5)
	r.chargeInFlight(r.baseID, "pi_t6_base", ocP0.Add(time.Hour))

	r.cancelNow(ocUp)
	r.wantNotes("base invoice", r.baseID, 2500)
	if n := flowCount(r.t, r.db, `SELECT count(*) FROM credit_notes WHERE invoice_id = $1 AND status = 'draft' AND issue_pending`, r.baseID); n != 1 {
		t.Errorf("%d held drafts on the in-flight base, want 1", n)
	}
	if due := flowInt(r.invoice(r.baseID), "amount_due_cents"); due != 5000 {
		t.Errorf("base invoice has %dc due, want 5000c until the charge settles", due)
	}
}

// T7: what does not fit is recorded on the change, not only logged. The base
// ($50.00, paid) already has a $40.00 operator note, so a cancel on Sep 16,
// which owes $25.00, credits the $10.00 left. The change succeeds, and its
// audit row says $15.00 was not credited.
func TestE2E_OneCreditRule_RemainderRecorded(t *testing.T) {
	r := newSeatRig(t, ocP0, 5)
	r.pay(r.baseID, ocP0.Add(time.Hour))
	r.creditNote(r.baseID, 4000, ocP0.Add(2*time.Hour))

	r.cancelNow(ocUp)
	r.wantNotes("base invoice", r.baseID, 5000)
	if n := r.creditNotesOn(r.baseID); n != 2 {
		t.Errorf("%d notes on the base, want 2 (the operator's and a 1000c relief)", n)
	}
	if got := r.auditInt("cancel", "uncredited_cents"); got != 1500 {
		t.Errorf("cancel audit uncredited_cents = %d, want 1500", got)
	}
}

// auditInt reads one integer field of the subscription's latest audit row for
// action.
func (r *lagRig) auditInt(action, key string) int64 {
	r.t.Helper()
	f, _ := r.auditMeta(action)[key].(float64)
	return int64(f)
}

func (r *lagRig) auditMeta(action string) map[string]any {
	r.t.Helper()
	tx, err := r.db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var raw []byte
	if err := tx.QueryRowContext(context.Background(), `SELECT metadata FROM audit_log
		WHERE resource_type = 'subscription' AND resource_id = $1 AND action = $2
		ORDER BY created_at DESC LIMIT 1`, r.subID, action).Scan(&raw); err != nil {
		r.t.Fatalf("audit row %s: %v", action, err)
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		r.t.Fatalf("audit metadata: %v", err)
	}
	return meta
}
