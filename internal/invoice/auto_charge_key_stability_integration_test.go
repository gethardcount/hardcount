package invoice_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// chargeKey derives the Stripe idempotency key the way production does — from
// payment.ChargeIdempotencyKey, never by re-typing the format here. A test that
// hardcodes the shape keeps passing after the real key changes.
func chargeKey(t *testing.T, store *invoice.PostgresStore, ctx context.Context, tenantID, id string) string {
	t.Helper()
	inv, err := store.Get(ctx, tenantID, id)
	if err != nil {
		t.Fatalf("get invoice: %v", err)
	}
	return payment.ChargeIdempotencyKey(inv.ID, inv.ChargeAttemptSeq, "")
}

// TestChargeKey_StableUntilAnOutcomeIsRecorded is requirement R1: a charge that
// reached Stripe but whose outcome was never written must retry under the SAME
// key, so Stripe returns the in-flight PaymentIntent instead of opening a
// second one and charging the customer twice.
//
// The walk interleaves the crashed-leader lease sequence with the writers that
// used to re-seed the key. SetTaxTransaction is the load-bearing case — it is
// tax_commit's own stamp, and tax_commit runs immediately BEFORE the auto-charge
// sweep in the same scheduler tick, so it is the writer most likely to land
// between a crashed attempt and its retry. Under the old updated_at seed these
// assertions FAILED; that failure was the bug (#677 characterised it, #678
// fixed it).
//
// Mutation check: re-seed the key from inv.UpdatedAt and the tax-stamp
// assertion fails; add `updated_at = now()` to ClaimAutoCharge and nothing
// fails, which is the point — the seq seed is immune to it by construction.
func TestChargeKey_StableUntilAnOutcomeIsRecorded(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Key Stability")
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-KEY-STABLE")
	store := invoice.NewPostgresStore(db)

	want := chargeKey(t, store, ctx, tenantID, inv.ID)

	assertKeyUnchanged := func(step string) {
		t.Helper()
		if got := chargeKey(t, store, ctx, tenantID, inv.ID); got != want {
			t.Fatalf("%s re-seeded the idempotency key: got %q, want %q — a crashed "+
				"attempt's retry would now mint a SECOND PaymentIntent", step, got, want)
		}
	}

	// The crashed-leader sequence: a leader claims and dies mid-charge, and
	// its hold ages out. Since ADR-127 an expired hold refuses every claim
	// until the stale-hold sweep has asked Stripe, and the hold never touches
	// the counter, so the key holds still meanwhile. (updated_at stability
	// across the hold is TestClaimAutoCharge_UpdatedAtStable's job — asserted
	// here only because it is the sequence the unrelated writes below
	// interleave with.)
	first, _ := store.ClaimAutoCharge(ctx, tenantID, inv.ID)
	if !first.Held() {
		t.Fatal("first claim must succeed")
	}
	expireLease(t, db, inv.ID)
	if h, _ := store.ClaimAutoCharge(ctx, tenantID, inv.ID); h.Held() {
		t.Fatal("claim after the hold expired must be refused (ADR-127)")
	}
	assertKeyUnchanged("a stalled leader's expired hold")

	// A leader that provably sent nothing releases its own hold, and the next
	// sweep re-claims under the same key.
	clearHoldForTest(t, db, inv.ID)
	if h, _ := store.ClaimAutoCharge(ctx, tenantID, inv.ID); !h.Held() {
		t.Fatal("claim after the hold was cleared must succeed")
	}
	assertKeyUnchanged("re-claiming after the hold was cleared")

	// Unrelated writers on the same row — the drift that used to mint a second
	// PaymentIntent. tax_commit's stamp runs immediately before the auto-charge
	// sweep in the same tick.
	if err := store.SetTaxTransaction(ctx, tenantID, inv.ID, "tax_txn_drift", nil); err != nil {
		t.Fatalf("set tax transaction: %v", err)
	}
	assertKeyUnchanged("tax_commit stamping tax_transaction_id")

	if err := store.SetInvoiceEmailedAt(ctx, tenantID, inv.ID, time.Now().UTC()); err != nil {
		t.Fatalf("set invoice emailed: %v", err)
	}
	assertKeyUnchanged("the sweep stamping its invoice email marker")
}

// TestChargeKey_MovesOnEveryRecordedOutcome is requirement R2, the opposite
// failure: once a decline is RECORDED, the retry must present a fresh key. Miss
// this and Stripe replays the declined PaymentIntent for every future attempt —
// the customer fixes their card and still cannot pay, with no error raised
// anywhere (playbook class G, liveness sink).
//
// Both recorded-decline writers are exercised, because they are separate SQL
// statements, and a fix applied to only one (playbook item 6) is what this
// test exists to catch.
func TestChargeKey_MovesOnEveryRecordedOutcome(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Key Advance")
	store := invoice.NewPostgresStore(db)

	t.Run("StampChargeOutcome", func(t *testing.T) {
		inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-KEY-ADV-1")
		before := chargeKey(t, store, ctx, tenantID, inv.ID)

		stampOutcome(t, db, store, ctx, tenantID, inv.ID, domain.PaymentFailed, "pi_declined_1", "card_declined")

		if after := chargeKey(t, store, ctx, tenantID, inv.ID); after == before {
			t.Fatalf("a recorded decline left the key at %q — the retry would be handed "+
				"Stripe's DECLINED PaymentIntent and the invoice could never be paid", before)
		}
	})

	t.Run("MarkPaymentFailedReportingTransition", func(t *testing.T) {
		inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-KEY-ADV-2")
		before := chargeKey(t, store, ctx, tenantID, inv.ID)

		if _, _, err := store.MarkPaymentFailedReportingTransition(ctx, tenantID, inv.ID,
			failureReport("pi_declined_2", "card_declined"), nil); err != nil {
			t.Fatalf("mark payment failed: %v", err)
		}

		if after := chargeKey(t, store, ctx, tenantID, inv.ID); after == before {
			t.Fatalf("a recorded decline left the key at %q — the retry would be handed "+
				"Stripe's DECLINED PaymentIntent and the invoice could never be paid", before)
		}
	})
}
