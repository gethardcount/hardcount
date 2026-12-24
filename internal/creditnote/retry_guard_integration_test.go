package creditnote_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// TestUpdateRefundStatusAudited_AttemptScopedWrites pins the operator-writer
// half of the ADR-063 amendment (2026-08-04) against the REAL store — the
// webhook writer had SQL-level monotonicity from day one, while this writer
// was a flat UPDATE any stale answer could ride through. The finder review
// of the first cut then caught three more ways it lost, and each rule below
// exists because of a concrete failure:
//
//   - IDENTITY CAS: a slow reconcile about dead re_A must not stamp over a
//     completed re-drive's live re_B; a create-error persist that raced a
//     concurrent success must not mark the live refund failed (which wedged
//     permanently — the absorbing rule then blocked the truth forever).
//   - SAME-VALUE writes skip the UPDATE so updated_at holds: the 72h
//     needs-attention window measures time since the last real change, and
//     resetting it on the operator's own reconcile poke hid exactly the
//     stuck rows the alert exists for.
//   - Regressions are refused for the same identity — unless the value
//     came from a FRESH provider read, which (unlike a webhook delivery)
//     cannot be stale and may correct a locally-misstamped `failed`.
//   - The refusals still EMIT (changed=false): the action is the fact.
//   - COUNTER CAS: a write that records Stripe's answer moves
//     refund_attempt_seq, and a write or a retry's claim from a snapshot
//     with an older counter is refused, so a stale press never lands over a
//     newer answer and Retry refund's next key is new.
func TestUpdateRefundStatusAudited_AttemptScopedWrites(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "CN Retry Guard")

	store := creditnote.NewPostgresStore(db)

	countingEmit := func(calls *int, lastChanged *bool) func(*sql.Tx, domain.CreditNote, domain.RefundStatus, bool) error {
		return func(_ *sql.Tx, _ domain.CreditNote, _ domain.RefundStatus, changed bool) error {
			*calls++
			*lastChanged = changed
			return nil
		}
	}

	t.Run("identity CAS: a writer that saw a different refund id is stale and skips, but still emits", func(t *testing.T) {
		cn := seedRefundableCN(t, db, tenantID, "cas1", "re_cas_live", domain.RefundPending)

		calls, changed := 0, true
		// Writer's snapshot predates re_cas_live (it expected no id at all).
		if err := store.UpdateRefundStatusAudited(ctx, tenantID, cn.ID, creditnote.RefundStatusWrite{
			Status: domain.RefundFailed, StripeRefundID: "", ExpectedPriorRefundID: "",
		}, countingEmit(&calls, &changed)); err != nil {
			t.Fatalf("UpdateRefundStatusAudited: %v", err)
		}
		got, _ := store.Get(ctx, tenantID, cn.ID)
		if got.RefundStatus != domain.RefundPending || got.StripeRefundID != "re_cas_live" {
			t.Fatalf("stale writer overwrote the live attempt: (%q,%q)", got.RefundStatus, got.StripeRefundID)
		}
		if calls != 1 || changed {
			t.Fatalf("stale refusal must emit changed=false: calls=%d changed=%v", calls, changed)
		}
	})

	t.Run("same id: pending may not overwrite terminal failed (webhook-race window)", func(t *testing.T) {
		cn := seedRefundableCN(t, db, tenantID, "guard1", "re_guard_1", domain.RefundFailed)

		calls, changed := 0, true
		if err := store.UpdateRefundStatusAudited(ctx, tenantID, cn.ID, creditnote.RefundStatusWrite{
			Status: domain.RefundPending, StripeRefundID: "re_guard_1", ExpectedPriorRefundID: "re_guard_1",
		}, countingEmit(&calls, &changed)); err != nil {
			t.Fatalf("UpdateRefundStatusAudited: %v", err)
		}
		got, _ := store.Get(ctx, tenantID, cn.ID)
		if got.RefundStatus != domain.RefundFailed {
			t.Fatalf("terminal failed was overwritten by stale pending: %q", got.RefundStatus)
		}
		if calls != 1 || changed {
			t.Fatalf("refusal must still emit with changed=false: calls=%d changed=%v", calls, changed)
		}
	})

	t.Run("same id: a FRESH provider read may correct failed to succeeded (a read is never stale)", func(t *testing.T) {
		cn := seedRefundableCN(t, db, tenantID, "guard2", "re_guard_2", domain.RefundFailed)

		calls, changed := 0, false
		if err := store.UpdateRefundStatusAudited(ctx, tenantID, cn.ID, creditnote.RefundStatusWrite{
			Status: domain.RefundSucceeded, StripeRefundID: "re_guard_2",
			ExpectedPriorRefundID: "re_guard_2", By: domain.MoveByRetry,
		}, countingEmit(&calls, &changed)); err != nil {
			t.Fatalf("UpdateRefundStatusAudited: %v", err)
		}
		got, _ := store.Get(ctx, tenantID, cn.ID)
		if got.RefundStatus != domain.RefundSucceeded {
			t.Fatalf("provider-read correction refused: %q", got.RefundStatus)
		}
		if !changed {
			t.Fatal("state moved but emit saw changed=false")
		}
	})

	t.Run("same id: succeeded to failed is a legal forward transition (bank reject)", func(t *testing.T) {
		cn := seedRefundableCN(t, db, tenantID, "guard3", "re_guard_3", domain.RefundSucceeded)

		calls, changed := 0, false
		if err := store.UpdateRefundStatusAudited(ctx, tenantID, cn.ID, creditnote.RefundStatusWrite{
			Status: domain.RefundFailed, StripeRefundID: "re_guard_3", ExpectedPriorRefundID: "re_guard_3",
		}, countingEmit(&calls, &changed)); err != nil {
			t.Fatalf("UpdateRefundStatusAudited: %v", err)
		}
		got, _ := store.Get(ctx, tenantID, cn.ID)
		if got.RefundStatus != domain.RefundFailed {
			t.Fatalf("bank-reject transition refused: %q", got.RefundStatus)
		}
	})

	t.Run("NEW id over a dead one restarts the lifecycle when the writer passed the CAS", func(t *testing.T) {
		cn := seedRefundableCN(t, db, tenantID, "guard4", "re_guard_4_dead", domain.RefundFailed)

		calls, changed := 0, false
		if err := store.UpdateRefundStatusAudited(ctx, tenantID, cn.ID, creditnote.RefundStatusWrite{
			Status: domain.RefundPending, StripeRefundID: "re_guard_4_live", ExpectedPriorRefundID: "re_guard_4_dead",
		}, countingEmit(&calls, &changed)); err != nil {
			t.Fatalf("UpdateRefundStatusAudited: %v", err)
		}
		got, _ := store.Get(ctx, tenantID, cn.ID)
		if got.RefundStatus != domain.RefundPending || got.StripeRefundID != "re_guard_4_live" {
			t.Fatalf("fresh attempt refused: (%q,%q)", got.RefundStatus, got.StripeRefundID)
		}
		if !changed {
			t.Fatal("identity swap must report changed=true")
		}
	})

	t.Run("counter: an answer moves it, and a write or claim that read an older one is refused", func(t *testing.T) {
		cn := seedRefundableCN(t, db, tenantID, "seq1", "re_seq_1", domain.RefundFailed)
		read := func(t *testing.T) domain.CreditNote {
			t.Helper()
			n, err := store.Get(ctx, tenantID, cn.ID)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			return n
		}
		claim := func(refundID string, status domain.RefundStatus, seq int64) bool {
			t.Helper()
			ok, err := store.ClaimRefundForRetry(ctx, tenantID, cn.ID, refundID, status, seq, "key_claim")
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			return ok
		}
		write := func(status domain.RefundStatus, seq int64, answer bool) {
			t.Helper()
			if err := store.UpdateRefundStatusAudited(ctx, tenantID, cn.ID, creditnote.RefundStatusWrite{
				Status: status, ExpectedPriorRefundID: "re_seq_1", ExpectedSeq: seq, Answer: answer, By: domain.MoveByRetry,
			}, nil); err != nil {
				t.Fatalf("UpdateRefundStatusAudited: %v", err)
			}
		}
		if !claim("re_seq_1", domain.RefundFailed, 0) {
			t.Fatal("claim at the status and counter read lost")
		}
		if got := read(t); got.RefundStatus != domain.RefundUnknown || got.RefundUnknownKey != "key_claim" || got.StripeRefundID != "re_seq_1" || got.RefundAttemptSeq != 0 {
			t.Fatalf("claimed note = (%q, key %q, refund %q, counter %d), want (unknown, key_claim, re_seq_1, 0)", got.RefundStatus, got.RefundUnknownKey, got.StripeRefundID, got.RefundAttemptSeq)
		}
		// No refund webhook moves a claimed note: a late event for its old
		// refund leaves the claim as it is.
		events := testparts.Fill(creditnote.NewService(store, nil, nil, nil))
		for _, status := range []domain.RefundStatus{domain.RefundFailed, domain.RefundSucceeded} {
			if err := events.ApplyRefundWebhook(ctx, tenantID, "re_seq_1", status, ""); err != nil {
				t.Fatalf("webhook %s: %v", status, err)
			}
		}
		if got := read(t); got.RefundStatus != domain.RefundUnknown || got.RefundUnknownKey != "key_claim" {
			t.Fatalf("after late webhooks: (%q, key %q), want the claim's (unknown, key_claim)", got.RefundStatus, got.RefundUnknownKey)
		}
		write(domain.RefundFailed, 0, true) // Stripe refused the request
		write(domain.RefundSucceeded, 0, false)
		got, _ := store.Get(ctx, tenantID, cn.ID)
		if got.RefundStatus != domain.RefundFailed || got.RefundAttemptSeq != 1 {
			t.Fatalf("after the refusal and a stale write: (%q, counter %d), want (failed, 1)", got.RefundStatus, got.RefundAttemptSeq)
		}
		if claim("re_seq_1", domain.RefundFailed, 0) || claim("re_other", domain.RefundFailed, 1) || claim("re_seq_1", domain.RefundPending, 1) {
			t.Fatal("a claim that read an older counter, another refund or another status won")
		}
		if !claim("re_seq_1", domain.RefundFailed, 1) {
			t.Fatal("claim at the current counter lost")
		}
		// An answer moves the counter even when its status is the row's.
		write(domain.RefundFailed, 1, true)
		write(domain.RefundFailed, 2, true)
		if n := read(t).RefundAttemptSeq; n != 3 {
			t.Fatalf("counter after a same-status answer = %d, want 3", n)
		}

		// Marking the refund returned another way moves it too, so a retry
		// that read the note before the mark records nothing on it.
		tx, err := store.BeginTx(ctx, tenantID)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if ok, err := store.ReturnRefundAnotherWayTx(ctx, tx, cn.ID, read(t).RefundAmountCents); err != nil || !ok {
			t.Fatalf("mark returned another way: %v, %v", ok, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		write(domain.RefundSucceeded, 3, true)
		if after := read(t); after.RefundStatus != domain.RefundNone || after.RefundAttemptSeq != 4 {
			t.Fatalf("after the mark and a retry's write from before it: (%q, counter %d), want (none, 4)", after.RefundStatus, after.RefundAttemptSeq)
		}

		// A write that read another status is refused, though its refund id
		// and counter match.
		if err := store.UpdateRefundStatusAudited(ctx, tenantID, cn.ID, creditnote.RefundStatusWrite{
			Status: domain.RefundPending, ExpectedPriorRefundID: "re_seq_1", ExpectedSeq: 4, ExpectedStatus: domain.RefundFailed, By: domain.MoveByRetry,
		}, nil); err != nil {
			t.Fatalf("UpdateRefundStatusAudited: %v", err)
		}
		if after := read(t); after.RefundStatus != domain.RefundNone {
			t.Fatalf("a write that read failed changed the row to %q", after.RefundStatus)
		}

		// A skipped answer that carries a refund the note does not hold is
		// never silent: the write returns an error naming it.
		err = store.UpdateRefundStatusAudited(ctx, tenantID, cn.ID, creditnote.RefundStatusWrite{
			Status: domain.RefundSucceeded, StripeRefundID: "re_seq_new", ExpectedPriorRefundID: "re_seq_1", ExpectedSeq: 3, Answer: true, By: domain.MoveByRetry,
		}, nil)
		var notRecorded *creditnote.RefundNotRecordedError
		if !errors.As(err, &notRecorded) || notRecorded.RefundID != "re_seq_new" || !errors.Is(err, errs.ErrInvalidState) {
			t.Fatalf("skipped answer with a new refund: err = %v, want RefundNotRecordedError for re_seq_new, answered as invalid state", err)
		}
	})

	t.Run("same value does NOT touch updated_at — re-confirming 'still pending' is continued stuckness", func(t *testing.T) {
		cn := seedRefundableCN(t, db, tenantID, "guard5", "re_guard_5", domain.RefundPending)

		before, err := store.Get(ctx, tenantID, cn.ID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		calls, changed := 0, true
		if err := store.UpdateRefundStatusAudited(ctx, tenantID, cn.ID, creditnote.RefundStatusWrite{
			Status: domain.RefundPending, StripeRefundID: "re_guard_5",
			ExpectedPriorRefundID: "re_guard_5", By: domain.MoveByRetry,
		}, countingEmit(&calls, &changed)); err != nil {
			t.Fatalf("UpdateRefundStatusAudited: %v", err)
		}
		after, _ := store.Get(ctx, tenantID, cn.ID)
		if !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("same-value write moved updated_at (before=%v after=%v) — this resets the 72h needs-attention clock and hides the stuck refund the alert exists for", before.UpdatedAt, after.UpdatedAt)
		}
		if calls != 1 || changed {
			t.Fatalf("no-op must still emit changed=false: calls=%d changed=%v", calls, changed)
		}
	})
}
