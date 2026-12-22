package payment

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// The hosted payment page must never open beside a charge that will confirm:
// the card would be charged by the confirm and again on the page. Three
// connections race on one invoice whose charge hold H ends 2 seconds after
// the test sets it:
//
//  1. Connection 1 takes a share lock on the invoice row (FOR SHARE).
//  2. Connection 2, the charge, runs StampPendingConfirm under hold H. It
//     waits for connection 1's lock.
//  3. Once H has ended on the database clock, connection 3 runs ClaimOpenAudited,
//     the hosted page's claim, which commits or refuses.
//  4. Connection 1 rolls back, and the stamp finishes.
//
// ClaimOpenAudited admits an ended hold. So the stamp must read the clock only once
// it holds the row lock: a stamp that read the clock before it waited would
// apply after H had ended, beside the page's claim.
//
// Mutation: remove StampPendingConfirm's row lock (its SELECT ... FOR NO KEY
// UPDATE) → the stamp applies and the page's claim opens.
func TestStampAndHostedClaim_NeverBoth(t *testing.T) {
	r := newChargeRig(t, "Stamp Hosted Claim Race")
	inv := r.seed("INV-STAMP-HOSTED")
	r.exec(`UPDATE invoices SET auto_charge_claimed_until = clock_timestamp() + interval '2 seconds' WHERE id = $1`, inv.ID)
	h := r.hold(inv.ID)
	seq := r.get(inv.ID).ChargeAttemptSeq

	conn1, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(conn1)
	if _, err := conn1.ExecContext(r.ctx, `SELECT 1 FROM invoices WHERE id = $1 FOR SHARE`, inv.ID); err != nil {
		t.Fatalf("connection 1's share lock: %v", err)
	}
	var conn1PID int
	if err := conn1.QueryRowContext(r.ctx, `SELECT pg_backend_pid()`).Scan(&conn1PID); err != nil {
		t.Fatal(err)
	}

	// r.ctx has no deadline: the stamp waits for the lock as long as it
	// takes, so a failure here is the race and never a timeout.
	type stampResult struct {
		applied bool
		err     error
	}
	stamped := make(chan stampResult, 1)
	go func() {
		_, ok, err := r.invoices.StampPendingConfirm(r.ctx, r.tenantID, domain.InvoiceChargeAttempt{
			InvoiceID: inv.ID, StripePaymentIntentID: "pi_race", Trigger: domain.ChargeTriggerAutoCharge,
			Outcome: domain.ChargeAttemptPending, StripePaymentMethodID: "pm_card_1", AmountCents: rigDue,
			OccurredAt: time.Now().UTC(),
		}, domain.ChargeHold{Until: *h}, seq)
		stamped <- stampResult{ok, err}
	}()

	waitFor(t, "the stamp to wait for connection 1's lock", func() bool {
		return r.count(`SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, conn1PID) == 1
	})
	waitFor(t, "hold H to end on the database clock", func() bool {
		return r.count(`SELECT (clock_timestamp() > $1)::int`, *h) == 1
	})

	type claimResult struct {
		opened bool
		err    error
	}
	claimed := make(chan claimResult, 1)
	go func() {
		_, opened, err := r.checkout.ClaimOpenAudited(r.ctx, r.tenantID, inv.ID, rigDue, "USD", false, nil)
		claimed <- claimResult{opened, err}
	}()
	var claim claimResult
	select {
	case claim = <-claimed:
	case <-time.After(10 * time.Second):
		t.Fatal("ClaimOpenAudited waited behind the stamp: the race this test needs did not happen")
	}

	if err := conn1.Rollback(); err != nil {
		t.Fatal(err)
	}
	stamp := <-stamped
	if stamp.err != nil {
		t.Fatalf("stamp: %v", stamp.err)
	}
	t.Logf("stamp applied: %v; ClaimOpenAudited opened a claim: %v (err %v)", stamp.applied, claim.opened, claim.err)
	if stamp.applied && claim.opened {
		t.Fatal("the stamp applied and the hosted page's claim opened: the card can be charged twice")
	}
	if claim.err != nil || !claim.opened {
		t.Fatalf("ClaimOpenAudited: opened %v, err %v; want it opened, as the hold had ended", claim.opened, claim.err)
	}
	if stamp.applied {
		t.Fatal("the stamp applied though the hold had ended when it read the clock")
	}
}

// waitFor polls cond every 20 ms for up to 10 seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}
