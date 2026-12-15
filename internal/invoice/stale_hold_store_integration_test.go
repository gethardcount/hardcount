package invoice_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// The charge hold's store writes and reads (ADR-127), on real Postgres.

// A release whose caller's context has ended still frees the hold. Collect
// releases on the request's context, and the auto-charge sweep on the tick's:
// an operator who closed the tab during the credit apply or the charge's
// re-check, or a shutdown, left a hold for a charge that was never sent, and
// every charge, void and offline payment refused the invoice until the
// stale-hold sweep asked Stripe about it, an hour or more later.
func TestReleaseChargeHold_CallerContextEnded_StillReleases(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Release Ended Ctx")
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-REL-ENDED")
	store := invoice.NewPostgresStore(db)
	hold, err := store.ClaimAutoCharge(ctx, tenantID, inv.ID)
	if err != nil || !hold.Held() {
		t.Fatalf("claim: held=%v err=%v", hold.Held(), err)
	}

	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := store.ReleaseChargeHold(ended, tenantID, inv.ID, hold); err != nil {
		t.Fatalf("release on an ended context: %v, want it to run to completion", err)
	}
	if holdIsSet(t, db, inv.ID) {
		t.Fatal("hold still set after the release: the invoice waits for the stale-hold sweep though no charge was sent")
	}
}

// Ending an attempt that confirmed nothing also moves the attempt counter on
// an ended context, so the next charge sends a fresh idempotency key.
func TestEndUnstampedAttempt_CallerContextEnded_ClearsTheHoldAndMovesTheCounter(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "End Unstamped Ended Ctx")
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-END-ENDED")
	store := invoice.NewPostgresStore(db)
	hold, err := store.ClaimAutoCharge(ctx, tenantID, inv.ID)
	if err != nil || !hold.Held() {
		t.Fatalf("claim: held=%v err=%v", hold.Held(), err)
	}
	before, err := store.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := store.EndUnstampedAttempt(ended, tenantID, inv.ID, hold, before.ChargeAttemptSeq); err != nil {
		t.Fatalf("end the attempt on an ended context: %v", err)
	}
	after, err := store.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if holdIsSet(t, db, inv.ID) || after.ChargeAttemptSeq != before.ChargeAttemptSeq+1 {
		t.Errorf("hold set %v, counter %d; want no hold and %d", holdIsSet(t, db, inv.ID), after.ChargeAttemptSeq, before.ChargeAttemptSeq+1)
	}
}

// When the write that ends the attempt fails, the hold stays and the error is
// returned. Released alone, the hold would let the next charge go at once
// under the old key, and Stripe could hand it the 500 it saved under that
// key. A trigger refuses any update that moves this invoice's counter, so
// the end fails while a release alone would still succeed and show here.
func TestEndUnstampedAttempt_WriteFails_KeepsTheHold(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "End Unstamped Write Fails")
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-END-FAULT")
	store := invoice.NewPostgresStore(db)
	hold, err := store.ClaimAutoCharge(ctx, tenantID, inv.ID)
	if err != nil || !hold.Held() {
		t.Fatalf("claim: held=%v err=%v", hold.Held(), err)
	}
	before, err := store.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	admin := testutil.AdminPool(t)
	if _, err := admin.ExecContext(ctx, fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION test_refuse_counter_move() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected fault on the counter move'; END $$;
		CREATE TRIGGER test_refuse_counter_move BEFORE UPDATE ON invoices
		FOR EACH ROW WHEN (NEW.id = '%s' AND NEW.charge_attempt_seq <> OLD.charge_attempt_seq)
		EXECUTE FUNCTION test_refuse_counter_move();`, inv.ID)); err != nil {
		t.Fatalf("install fault: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), `
			DROP TRIGGER IF EXISTS test_refuse_counter_move ON invoices;
			DROP FUNCTION IF EXISTS test_refuse_counter_move();`); err != nil {
			t.Errorf("drop fault: %v", err)
		}
	})

	if err := store.EndUnstampedAttempt(ctx, tenantID, inv.ID, hold, before.ChargeAttemptSeq); err == nil {
		t.Error("ending the attempt reported success though its write failed")
	}
	after, err := store.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !holdIsSet(t, db, inv.ID) || after.ChargeAttemptSeq != before.ChargeAttemptSeq {
		t.Errorf("hold set %v, counter %d; want the hold kept and the counter at %d", holdIsSet(t, db, inv.ID), after.ChargeAttemptSeq, before.ChargeAttemptSeq)
	}
}

// The stale-hold sweep reads open invoices first. Only an open invoice's hold
// refuses anyone (charges, the hosted page, void, offline payment),
// so when a run's time budget cuts the drain, a settled invoice's leftover
// hold must not take an open one's place, however old it is.
func TestListStaleChargeHolds_OpenInvoicesFirst(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Stale Holds Open First")
	store := invoice.NewPostgresStore(db)
	open := seedClaimableInvoice(t, db, ctx, tenantID, "INV-STALE-OPEN")
	paid := seedClaimableInvoice(t, db, ctx, tenantID, "INV-STALE-PAID")
	if _, err := store.MarkPaidOffline(ctx, tenantID, paid.ID, time.Now().UTC(), nil, nil); err != nil {
		t.Fatalf("pay: %v", err)
	}
	setHoldAgo(t, db, paid.ID, 3*time.Hour)
	setHoldAgo(t, db, open.ID, 20*time.Minute)

	all, err := listStaleHolds(ctx, store, 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("setup: %d stale holds (err %v), want both", len(all), err)
	}
	first, err := listStaleHolds(ctx, store, 1)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(first) != 1 || first[0].Invoice.ID != open.ID {
		t.Fatalf("first stale hold = %+v, want the open invoice %s ahead of the paid one's older hold", first, open.ID)
	}
}

// The stale-hold sweep stamps a hold it could not clear, so the row rotates.
// An 'unknown' invoice is the unknown sweep's to stamp: the column is that
// sweep's rotation key.
func TestMarkStaleHoldChecked_StampsAPendingInvoiceNotAnUnknownOne(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Stale Hold Stamp")
	store := invoice.NewPostgresStore(db)
	pending := seedClaimableInvoice(t, db, ctx, tenantID, "INV-STAMP-PENDING")
	named := seedClaimableInvoice(t, db, ctx, tenantID, "INV-STAMP-NAMED")
	execBypassStamp(t, db, `UPDATE invoices SET payment_status = 'unknown', stripe_payment_intent_id = 'pi_named' WHERE id = $1`, named.ID)

	for _, id := range []string{pending.ID, named.ID} {
		if err := store.MarkStaleHoldChecked(ctx, tenantID, id); err != nil {
			t.Fatalf("stamp %s: %v", id, err)
		}
	}
	if got, err := store.Get(ctx, tenantID, pending.ID); err != nil || got.ProviderSyncedAt == nil {
		t.Errorf("pending invoice: provider_synced_at %v (err %v), want stamped so it rotates", got.ProviderSyncedAt, err)
	}
	if got, err := store.Get(ctx, tenantID, named.ID); err != nil || got.ProviderSyncedAt != nil {
		t.Errorf("unknown invoice: provider_synced_at %v (err %v), want untouched (the unknown sweep's key)", got.ProviderSyncedAt, err)
	}
}

func execBypassStamp(t *testing.T, db *postgres.DB, q string, args ...any) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}
