package invoice_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/walk"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// seedClaimableInvoice creates an invoice matching the auto-charge sweep
// predicates exactly (finalized, payment pending, flag set, owing).
func seedClaimableInvoice(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, num string) domain.Invoice {
	t.Helper()
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_" + num, DisplayName: "Claim " + num,
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	store := invoice.NewPostgresStore(db)
	inv, err := store.CreateWithLineItems(ctx, tenantID, domain.Invoice{
		CustomerID:         cust.ID,
		InvoiceNumber:      num,
		Status:             domain.InvoiceFinalized,
		PaymentStatus:      domain.PaymentPending,
		Currency:           "USD",
		SubtotalCents:      5000,
		TotalAmountCents:   5000,
		AmountDueCents:     5000,
		BillingPeriodStart: time.Now().UTC().Add(-30 * 24 * time.Hour),
		BillingPeriodEnd:   time.Now().UTC(),
	}, nil)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}
	if err := store.SetAutoChargePending(ctx, tenantID, inv.ID, true); err != nil {
		t.Fatalf("set auto_charge_pending: %v", err)
	}
	return inv
}

// seedQueuedSubInvoice is a finalized, owed, queued invoice on a fresh
// subscription of a fresh customer: what an operator's Finalize of a cycle
// draft leaves behind.
func seedQueuedSubInvoice(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, num string) (inv domain.Invoice, subID string) {
	t.Helper()
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{ExternalID: "cus_" + num, DisplayName: num})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	plan, err := pricing.NewPostgresStore(db).CreatePlan(ctx, tenantID, domain.Plan{
		Code: "plan-" + num, Name: num, Currency: "USD",
		Status: domain.PlanActive,
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	ps := time.Now().UTC().AddDate(0, -1, 0)
	pe := ps.AddDate(0, 1, 0)
	sub, err := subscription.NewPostgresStore(db).Create(ctx, tenantID, domain.Subscription{
		Code: "sub-" + num, DisplayName: num, CustomerID: cust.ID,
		Status:    domain.SubscriptionActive,
		StartedAt: &ps, PlanID: plan.ID,
		CurrentBillingPeriodStart: &ps, CurrentBillingPeriodEnd: &pe,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	store := invoice.NewPostgresStore(db)
	inv, err = store.CreateWithLineItems(ctx, tenantID, domain.Invoice{
		CustomerID: cust.ID, SubscriptionID: sub.ID, InvoiceNumber: num,
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
		BillingReason: domain.BillingReasonSubscriptionCycle, Currency: "USD",
		SubtotalCents: 5000, TotalAmountCents: 5000, AmountDueCents: 5000,
		BillingPeriodStart: ps, BillingPeriodEnd: pe,
	}, nil)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}
	if err := store.SetAutoChargePending(ctx, tenantID, inv.ID, true); err != nil {
		t.Fatalf("queue invoice: %v", err)
	}
	return inv, sub.ID
}

func bypassExec(t *testing.T, db *postgres.DB, query string, args ...any) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// TestCollection_UnqueuedInvoiceWaitsForTheOperator: a finalized, owed
// invoice that is not queued for collection (auto_charge_pending false) is
// left to the operator. The auto-charge sweep does not list it and its claim
// refuses it, so nothing charges it on its own, not even once a card is
// added; Charge now claims it. Migration 00257 relies on this when it takes
// invoices out of the queue: the upgrade charges none of them.
//
// Mutation: drop auto_charge_pending from ListAutoChargePending, and the
// unqueued invoice is listed; require it in ClaimChargeForManualCollect, and
// Charge now is refused.
func TestCollection_UnqueuedInvoiceWaitsForTheOperator(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Unqueued Waits")
	store := invoice.NewPostgresStore(db)

	queued, _ := seedQueuedSubInvoice(t, db, ctx, tenantID, "INV-UNQ-QUEUED")
	unqueued, _ := seedQueuedSubInvoice(t, db, ctx, tenantID, "INV-UNQ-OUT")
	if err := store.SetAutoChargePending(ctx, tenantID, unqueued.ID, false); err != nil {
		t.Fatalf("take the invoice out of the queue: %v", err)
	}

	page, err := store.ListAutoChargePending(ctx, walk.Key{}, 100)
	if err != nil {
		t.Fatalf("ListAutoChargePending: %v", err)
	}
	listed := map[string]bool{}
	for _, inv := range page {
		listed[inv.ID] = true
	}
	if listed[unqueued.ID] {
		t.Error("the auto-charge sweep lists an invoice that is not queued")
	}
	// Control: the list holds the queued twin, so the check above can fail.
	if !listed[queued.ID] {
		t.Fatal("the auto-charge sweep does not list the queued invoice")
	}

	if h, err := store.ClaimAutoCharge(ctx, tenantID, unqueued.ID); err != nil || h.Held() {
		t.Errorf("auto-charge claim on an invoice that is not queued: held=%v err=%v, want refused", h.Held(), err)
	}
	if h, err := store.ClaimChargeForManualCollect(ctx, tenantID, unqueued.ID); err != nil || !h.Held() {
		t.Errorf("Charge now claim on an invoice that is not queued: held=%v err=%v, want held", h.Held(), err)
	}
}

// TestClaimAutoCharge_CollisionExactlyOne is the real-Postgres CAS pin
// (HA hazard #1): N racing claimers on one invoice — exactly one takes
// the hold. Remove the claim's free-hold predicate and this fails
// (mutation-verify).
func TestClaimAutoCharge_CollisionExactlyOne(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Claim Collision")
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-CLAIM-RACE")
	store := invoice.NewPostgresStore(db)

	const racers = 8
	var wg sync.WaitGroup
	wins := make(chan bool, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, err := store.ClaimAutoCharge(ctx, tenantID, inv.ID)
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			wins <- h.Held()
		}()
	}
	wg.Wait()
	close(wins)
	won := 0
	for ok := range wins {
		if ok {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("claim winners: got %d, want exactly 1 — one charge at a time holds the invoice", won)
	}
}

// TestClaimAutoCharge_LeaseExpiryAndRelease: a live hold refuses re-claims;
// only its owner's release (by token) re-admits; an ended hold is taken by
// either claim, which moves the charge counter (ADR-127, amendment
// 2026-12-15).
func TestClaimAutoCharge_LeaseExpiryAndRelease(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Claim Hold")
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-CLAIM-HOLD")
	store := invoice.NewPostgresStore(db)

	first, _ := store.ClaimAutoCharge(ctx, tenantID, inv.ID)
	if !first.Held() {
		t.Fatal("first claim must succeed")
	}
	if h, _ := store.ClaimAutoCharge(ctx, tenantID, inv.ID); h.Held() {
		t.Fatal("second claim while the hold is live must fail")
	}

	// A release with another owner's token clears nothing: a late owner
	// must never erase the hold of whoever holds the invoice now.
	if err := store.ReleaseChargeHold(ctx, tenantID, inv.ID, domain.ChargeHold{Until: first.Until.Add(-time.Second)}); err != nil {
		t.Fatalf("foreign release: %v", err)
	}
	if h, _ := store.ClaimAutoCharge(ctx, tenantID, inv.ID); h.Held() {
		t.Fatal("a release with another owner's token cleared the hold")
	}

	// Release: the owner's clear (provably-pre-Stripe skip path) re-admits
	// immediately, no wait.
	if err := store.ReleaseChargeHold(ctx, tenantID, inv.ID, first); err != nil {
		t.Fatalf("release: %v", err)
	}
	if h, _ := store.ClaimAutoCharge(ctx, tenantID, inv.ID); !h.Held() {
		t.Fatal("claim after explicit release must succeed")
	}

	// Expiry: push the hold into the past (a crashed charger, or one whose
	// caller's deadline ended). The invoice is still pending, so that charge
	// never stamped it and can confirm nothing (ADR-137). Each claim takes the
	// ended hold and moves the counter, so the next charge sends a fresh key.
	for _, c := range []struct {
		name  string
		claim func(context.Context, string, string) (domain.ChargeHold, error)
	}{
		{"auto-charge", store.ClaimAutoCharge},
		{"collect", store.ClaimChargeForManualCollect},
	} {
		before, err := store.Get(ctx, tenantID, inv.ID)
		if err != nil {
			t.Fatal(err)
		}
		expireLease(t, db, inv.ID)
		if h, err := c.claim(ctx, tenantID, inv.ID); err != nil || !h.Held() {
			t.Fatalf("%s claim on an ended hold: held=%v err=%v, want taken", c.name, h.Held(), err)
		}
		after, err := store.Get(ctx, tenantID, inv.ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.ChargeAttemptSeq != before.ChargeAttemptSeq+1 {
			t.Errorf("%s claim on an ended hold: counter %d, want %d", c.name, after.ChargeAttemptSeq, before.ChargeAttemptSeq+1)
		}
	}
}

func expireLease(t *testing.T, db *postgres.DB, invoiceID string) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.Exec(
		`UPDATE invoices SET auto_charge_claimed_until = now() - interval '1 second' WHERE id = $1`,
		invoiceID); err != nil {
		t.Fatalf("end the hold: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// TestClaimAutoCharge_PredicateRecheck: the CAS re-asserts the full
// sweep eligibility, so any state movement between list and claim —
// a webhook settle, a rival leader's failed/unknown outcome, a cleared
// flag, a voided invoice — fails the claim (mutation-verify style: every
// predicate flipped once).
//
// A zeroed amount_due is deliberately NOT a refusal: the collector claims a
// $0 invoice to settle it paid with no charge (it re-reads the row after the
// claim, so a stale snapshot amount is never charged).
func TestClaimAutoCharge_PredicateRecheck(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Claim Predicates")
	store := invoice.NewPostgresStore(db)

	mutations := []struct {
		name string
		sql  string
	}{
		{"webhook settled (status=paid, payment=succeeded)", `UPDATE invoices SET status='paid', payment_status='succeeded' WHERE id=$1`},
		{"rival outcome unknown", `UPDATE invoices SET payment_status='unknown' WHERE id=$1`},
		{"rival outcome failed", `UPDATE invoices SET payment_status='failed' WHERE id=$1`},
		{"flag cleared", `UPDATE invoices SET auto_charge_pending=FALSE WHERE id=$1`},
		{"voided", `UPDATE invoices SET status='voided' WHERE id=$1`},
	}
	for i, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-CLAIM-PRED-"+string(rune('A'+i)))
			tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			if _, err := tx.Exec(m.sql, inv.ID); err != nil {
				_ = tx.Rollback()
				t.Fatalf("mutate: %v", err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatalf("commit: %v", err)
			}
			if h, _ := store.ClaimAutoCharge(ctx, tenantID, inv.ID); h.Held() {
				t.Fatalf("claim must fail after %q — charging stale state is the double-charge path", m.name)
			}
		})
	}
}

// TestClaimAutoCharge_ZeroDueIsClaimable: an invoice brought to $0 (a credit
// note, or credits) is claimed so the collector can settle it. Pre-fix the
// claim and both sweep lists required amount_due > 0, so such an invoice sat
// finalized and unpaid forever.
func TestClaimAutoCharge_ZeroDueIsClaimable(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Claim Zero Due")
	store := invoice.NewPostgresStore(db)

	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-CLAIM-ZERO")
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(`UPDATE invoices SET amount_due_cents=0 WHERE id=$1`, inv.ID); err != nil {
		_ = tx.Rollback()
		t.Fatalf("zero amount_due: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	listed, err := store.ListAutoChargePending(ctx, walk.Key{}, 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	found := false
	for _, l := range listed {
		found = found || l.ID == inv.ID
	}
	if !found {
		t.Error("a queued $0 invoice must be listed by the sweep so it can be settled")
	}
	if h, err := store.ClaimAutoCharge(ctx, tenantID, inv.ID); err != nil || !h.Held() {
		t.Fatalf("claim = %v, %v; want held — the collector settles a $0 invoice", h.Held(), err)
	}
}

// TestClaimAutoCharge_UpdatedAtStable pins that claim and release must NOT
// touch updated_at.
//
// The original reason — "the Stripe idempotency key derives from it" — expired
// with #678: the key is now seeded from charge_attempt_seq, which a claim
// moves only when it takes an ended hold, and
// TestChargeKey_StableUntilAnOutcomeIsRecorded owns that property. What
// remains is still worth pinning: the sweep lists order by `updated_at ASC`,
// so a claim that bumped it would send an invoice to the back of the queue on
// every claim — an invoice that fails to complete its charge could be starved
// indefinitely behind newer arrivals.
func TestClaimAutoCharge_UpdatedAtStable(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Claim UpdatedAt")
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-CLAIM-UAT")
	store := invoice.NewPostgresStore(db)

	before, err := store.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	held, _ := store.ClaimAutoCharge(ctx, tenantID, inv.ID)
	if !held.Held() {
		t.Fatal("claim must succeed")
	}
	if err := store.ReleaseChargeHold(ctx, tenantID, inv.ID, held); err != nil {
		t.Fatalf("release: %v", err)
	}
	if h, _ := store.ClaimAutoCharge(ctx, tenantID, inv.ID); !h.Held() {
		t.Fatal("re-claim must succeed")
	}
	after, err := store.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("get after: %v", err)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("updated_at moved across claim/release/re-claim (%v → %v) — this DIVERGES the Stripe idempotency key and re-opens the dual-leader double charge", before.UpdatedAt, after.UpdatedAt)
	}
}

// TestClaimAutoCharge_ListsStayClaimBlind: a live hold must NOT hide the
// invoice from the sweep's list — only the claim consults the hold, so the
// list stays a plain read of the queue and the CAS is the single gate.
func TestClaimAutoCharge_ListsStayClaimBlind(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Claim Blind Lists")
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-CLAIM-BLIND")
	store := invoice.NewPostgresStore(db)

	if h, _ := store.ClaimAutoCharge(ctx, tenantID, inv.ID); !h.Held() {
		t.Fatal("claim must succeed")
	}
	listed, err := store.ListAutoChargePending(ctx, walk.Key{}, 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	found := false
	for _, li := range listed {
		if li.ID == inv.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("a claimed invoice vanished from ListAutoChargePending: the list must stay a plain read of the queue")
	}
}

// TestClaimChargeForManualCollect_SharedLeaseAndPredicate pins the
// operator-collect claim added by the 2026-07-21 snapshot-race audit:
// manual collect was the one charge initiator outside the charge hold —
// it charged a handler snapshot with no mutual exclusion against the
// sweep and no post-credit reload. The claim shares the charge hold
// (auto_charge_claimed_until), so holding it excludes every other
// initiator; 'unknown' is rejected (reconciler-owned); release frees it.
func TestClaimChargeForManualCollect_SharedLeaseAndPredicate(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Manual Collect Claim")
	store := invoice.NewPostgresStore(db)

	inv := seedClaimableInvoice(t, db, ctx, tenantID, "MCC-1")

	// Sweep holds the invoice → manual collect must lose.
	claimed, err := store.ClaimAutoCharge(ctx, tenantID, inv.ID)
	if err != nil || !claimed.Held() {
		t.Fatalf("sweep claim: claimed=%v err=%v", claimed.Held(), err)
	}
	manual, err := store.ClaimChargeForManualCollect(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("manual claim: %v", err)
	}
	if manual.Held() {
		t.Fatal("manual collect must NOT claim while the sweep holds the invoice")
	}

	// Released → manual collect wins; a second manual claim then loses.
	if err := store.ReleaseChargeHold(ctx, tenantID, inv.ID, claimed); err != nil {
		t.Fatalf("release: %v", err)
	}
	manual, err = store.ClaimChargeForManualCollect(ctx, tenantID, inv.ID)
	if err != nil || !manual.Held() {
		t.Fatalf("manual claim after release: claimed=%v err=%v", manual.Held(), err)
	}
	second, err := store.ClaimChargeForManualCollect(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("second manual claim: %v", err)
	}
	if second.Held() {
		t.Fatal("second manual claim must lose while the first holds the invoice")
	}

	// 'unknown' payment status is never claimable — the reconciler owns it.
	unknownInv := seedClaimableInvoice(t, db, ctx, tenantID, "MCC-2")
	stampOutcome(t, db, store, ctx, tenantID, unknownInv.ID, domain.PaymentUnknown, "pi_amb", "ambiguous outcome")
	claimed, err = store.ClaimChargeForManualCollect(ctx, tenantID, unknownInv.ID)
	if err != nil {
		t.Fatalf("claim unknown: %v", err)
	}
	if claimed.Held() {
		t.Fatal("an invoice with payment_status='unknown' must never be claimable for manual collect")
	}
}
