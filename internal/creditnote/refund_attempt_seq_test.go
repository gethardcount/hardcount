package creditnote

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// TestRetryRefund_PressAfterARefusalSendsANewKey: a refusal Stripe ran is an
// answer, which moves the note's attempt counter, so the next Retry refund
// sends a new key. Stripe would answer the old key with the refusal it saved,
// for at least 24 hours.
func TestRetryRefund_PressAfterARefusalSendsANewKey(t *testing.T) {
	t.Parallel()
	svc, _, _, refunder := setupRefundSvc(t)
	refunder.failWith = errRefundRefused
	cn := issueFullRefund(t, svc)

	for range 2 {
		if _, err := svc.RetryRefund(context.Background(), "t1", cn.ID); err == nil {
			t.Fatal("RetryRefund returned no error for a refusal")
		}
	}
	want := []string{issueRefundKey(cn.ID), "hardcount_cn_" + cn.ID + "_r1", "hardcount_cn_" + cn.ID + "_r2"}
	if len(refunder.calls) != len(want) {
		t.Fatalf("%d requests, want %d", len(refunder.calls), len(want))
	}
	for i, c := range refunder.calls {
		if c.idempotencyKey != want[i] {
			t.Errorf("request %d key = %q, want %q", i, c.idempotencyKey, want[i])
		}
	}
}

// TestRetryRefund_SecondPressDuringARequestSendsTheSameKey: a press that
// reads a note another press has claimed sends the same key, so Stripe makes
// one refund. Its unclear answer (Stripe's 409 while the first request runs)
// does not stop the first press's answer from being recorded.
func TestRetryRefund_SecondPressDuringARequestSendsTheSameKey(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	refunder.failWith = errRefundRefused
	cn := issueFullRefund(t, svc)
	refunder.failWith = nil

	refunder.duringCreate = func() {
		refunder.duringCreate = nil
		refunder.failWith = errRefundNoAnswer
		if _, err := svc.RetryRefund(context.Background(), "t1", cn.ID); err == nil {
			t.Error("the second press returned no error for Stripe's 409")
		}
		refunder.failWith = nil
	}
	out, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
	if err != nil {
		t.Fatalf("RetryRefund: %v", err)
	}
	if k1, k2 := refunder.calls[1].idempotencyKey, refunder.calls[2].idempotencyKey; k1 != k2 {
		t.Errorf("keys %q and %q, want one key for both presses", k1, k2)
	}
	if out.RefundStatus != domain.RefundSucceeded || store.notes[cn.ID].RefundAttemptSeq != 2 {
		t.Errorf("note = (%q, counter %d), want the first press's succeeded refund at counter 2", out.RefundStatus, store.notes[cn.ID].RefundAttemptSeq)
	}
}

// TestRetryRefund_ClaimLastsThroughTheRequest: while a retry's request is at
// Stripe the note stays claimed (pending), even when its stored refund is one
// Stripe reports failed. "Returned another way" needs it failed, so it cannot
// land and the retry's refund then succeed on a note moved to out_of_band.
func TestRetryRefund_ClaimLastsThroughTheRequest(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	cn := issueFullRefund(t, svc)
	refunder.getStatusOf = map[string]domain.RefundStatus{cn.StripeRefundID: domain.RefundFailed}
	failed := store.notes[cn.ID]
	failed.RefundStatus = domain.RefundFailed
	store.notes[cn.ID] = failed

	var during domain.RefundStatus
	refunder.duringCreate = func() { during = store.notes[cn.ID].RefundStatus }
	if _, err := svc.RetryRefund(context.Background(), "t1", cn.ID); err != nil {
		t.Fatalf("RetryRefund: %v", err)
	}
	if during != domain.RefundPending {
		t.Errorf("refund_status during the request = %q, want pending", during)
	}
}

// TestIssue_LateRefundWriteLosesToARetrysAnswer: the refund request sent when
// a note is issued records its answer only while the note's attempt counter
// is still 0. A Retry refund that resent the same request meanwhile and
// recorded Stripe's answer moved it, so the late write is skipped.
func TestIssue_LateRefundWriteLosesToARetrysAnswer(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	var noteID string
	refunder.duringCreate = func() {
		refunder.duringCreate = nil
		for id := range store.notes { // the note just issued, the store's only one
			noteID = id
		}
		refunder.failWith = errRefundRefused
		if _, err := svc.RetryRefund(context.Background(), "t1", noteID); err == nil {
			t.Error("the retry returned no error for a refusal")
		}
		refunder.failWith = nil
	}
	issueFullRefund(t, svc)
	if got := store.notes[noteID]; got.RefundStatus != domain.RefundFailed || got.RefundAttemptSeq != 1 || got.StripeRefundID != "" {
		t.Errorf("note = (%q, counter %d, refund %q), want the retry's refusal at counter 1", got.RefundStatus, got.RefundAttemptSeq, got.StripeRefundID)
	}
}
