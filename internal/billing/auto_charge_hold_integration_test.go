package billing_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// The auto-charge sweep and the charge hold (#976, ADR-127), on the real
// invoice store. Only the charge is faked.

func (h collectHarness) execBypass(t *testing.T, q string, args ...any) {
	t.Helper()
	tx, err := h.db.BeginTx(h.ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(h.ctx, q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func (h collectHarness) hold(t *testing.T, invoiceID string) *time.Time {
	t.Helper()
	tx, err := h.db.BeginTx(h.ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var at sql.NullTime
	if err := tx.QueryRowContext(h.ctx, `SELECT auto_charge_claimed_until FROM invoices WHERE id = $1`, invoiceID).Scan(&at); err != nil {
		t.Fatalf("read hold: %v", err)
	}
	if !at.Valid {
		return nil
	}
	return &at.Time
}

// Another charge holds the invoice. While its hold is live, the auto-charge
// sweep does not charge the invoice, tick after tick, and leaves the hold
// alone. Once the hold has ended on the pending invoice, that charge never
// stamped it and can confirm nothing: the sweep's claim takes the hold, moves
// the charge counter, and charges once under the next key.
func TestAutoCharge_ChargeHold_LiveSkipped_EndedTaken(t *testing.T) {
	h := newCollectHarness(t)
	inv := h.seed(t, "INV-HELD")
	h.execBypass(t, `UPDATE invoices SET auto_charge_claimed_until = now() + interval '5 minutes' WHERE id = $1`, inv.ID)

	charger := &countingCharger{store: h.invoices}
	e := h.newEng(testPaymentSetupsReady{}, charger)
	for tick := 0; tick < 2; tick++ {
		e.CollectQueuedInvoices(h.ctx, 50, nil)
	}
	if got := charger.count(inv.ID); got != 0 {
		t.Fatalf("charges = %d while another charge held the invoice, want 0", got)
	}
	if h.hold(t, inv.ID) == nil {
		t.Fatal("the sweep cleared another charge's live hold")
	}

	h.execBypass(t, `UPDATE invoices SET auto_charge_claimed_until = now() - interval '1 minute' WHERE id = $1`, inv.ID)
	e.CollectQueuedInvoices(h.ctx, 50, nil)
	if got := charger.count(inv.ID); got != 1 {
		t.Fatalf("charges = %d once the hold ended, want 1", got)
	}
	if want := inv.ChargeAttemptSeq + 1; charger.seq(inv.ID) != want {
		t.Errorf("charged with counter %d, want %d: the charge's key must be the next one", charger.seq(inv.ID), want)
	}
}

// Nothing owed (credits covered it): the sweep settles the invoice with no
// charge and releases its hold. Left set, the hold would block the invoice's
// other paths until it ended, for nothing.
func TestCollect_ZeroDue_SettledAndHoldReleased(t *testing.T) {
	h := newCollectHarness(t)
	inv := h.seed(t, "INV-ZERO-HOLD")
	h.execBypass(t, `UPDATE invoices SET amount_due_cents = 0, credits_applied_cents = total_amount_cents, billing_reason = 'subscription_cycle' WHERE id = $1`, inv.ID)

	charger := &countingCharger{store: h.invoices}
	e := h.newEng(testPaymentSetupsReady{}, charger)
	e.CollectQueuedInvoices(h.ctx, 50, nil)

	got, err := h.invoices.Get(h.ctx, h.tenantID, inv.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != domain.InvoicePaid {
		t.Fatalf("status %s, want paid", got.Status)
	}
	if n := charger.count(inv.ID); n != 0 {
		t.Fatalf("charged %d times an invoice with nothing owed", n)
	}
	if at := h.hold(t, inv.ID); at != nil {
		t.Fatalf("charge hold still set (%v) after a settle that sent no charge", *at)
	}
}
