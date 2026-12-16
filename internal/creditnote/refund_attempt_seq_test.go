package creditnote

import (
	"context"
	"fmt"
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
		if _, err := svc.RetryRefund(context.Background(), "t1", cn.ID); err == nil {
			t.Error("the second press returned no error for Stripe's 409")
		}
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

// TestRetryRefund_ClaimHoldsTheRequestsKey: while a retry's request is at
// Stripe the note is unknown with that request's key. No refund webhook moves
// an unknown note, and "returned another way" and Attach refuse one, so
// neither lands while the retry's refund may be made.
func TestRetryRefund_ClaimHoldsTheRequestsKey(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	refunder.returnStatus = domain.RefundPending
	cn := issueFullRefund(t, svc)
	refunder.returnStatus = ""
	refunder.getStatusOf = map[string]domain.RefundStatus{cn.StripeRefundID: domain.RefundFailed}

	var during domain.CreditNote
	refunder.duringCreate = func() { during = store.notes[cn.ID] }
	if _, err := svc.RetryRefund(context.Background(), "t1", cn.ID); err != nil {
		t.Fatalf("RetryRefund: %v", err)
	}
	if want := "hardcount_cn_" + cn.ID + "_r1"; during.RefundStatus != domain.RefundUnknown || during.RefundUnknownKey != want {
		t.Errorf("note during the request = (%q, key %q), want (unknown, %q)", during.RefundStatus, during.RefundUnknownKey, want)
	}
}

// TestRetryRefund_StaleReadDoesNotEndAClaim: a press whose read of the
// stored refund comes back after another press claimed the note writes
// nothing. The claim keeps the refund id and counter, so the write compares
// the status it read.
func TestRetryRefund_StaleReadDoesNotEndAClaim(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	refunder.returnStatus = domain.RefundPending
	cn := issueFullRefund(t, svc)
	refunder.getStatus = domain.RefundPending
	refunder.duringGet = func() {
		refunder.duringGet = nil
		n := store.notes[cn.ID]
		if ok, err := store.ClaimRefundForRetry(context.Background(), "t1", n.ID, n.StripeRefundID, n.RefundStatus, n.RefundAttemptSeq, "key_other_press"); err != nil || !ok {
			t.Fatalf("the other press's claim: %v, %v", ok, err)
		}
	}

	if _, err := svc.RetryRefund(context.Background(), "t1", cn.ID); err == nil {
		t.Fatal("RetryRefund returned no error for a refund Stripe still has pending")
	}
	if got := store.notes[cn.ID]; got.RefundStatus != domain.RefundUnknown || got.RefundUnknownKey != "key_other_press" {
		t.Errorf("note = (%q, key %q), want the other press's claim (unknown, key_other_press)", got.RefundStatus, got.RefundUnknownKey)
	}
}

// TestRetryRefund_WebhookFailedRefundGetsANewKey: the issue recorded
// Stripe's refund as an answer, which moved the counter, so a retry after a
// webhook reports that refund failed sends a new key. The issue's key would
// get Stripe's saved answer: the refund that failed.
func TestRetryRefund_WebhookFailedRefundGetsANewKey(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	refunder.returnStatus = domain.RefundPending
	cn := issueFullRefund(t, svc)
	refunder.returnStatus = ""
	if err := svc.ApplyRefundWebhook(context.Background(), "t1", cn.StripeRefundID, domain.RefundFailed, "lost_or_stolen_card"); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	refunder.getStatusOf = map[string]domain.RefundStatus{cn.StripeRefundID: domain.RefundFailed}

	out, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
	if err != nil {
		t.Fatalf("RetryRefund: %v", err)
	}
	if got, want := refunder.calls[1].idempotencyKey, "hardcount_cn_"+cn.ID+"_r1"; got != want {
		t.Errorf("retry key = %q, want %q", got, want)
	}
	if out.RefundStatus != domain.RefundSucceeded || out.StripeRefundID == cn.StripeRefundID || store.notes[cn.ID].RefundAttemptSeq != 2 {
		t.Errorf("note = (%q, refund %q, counter %d), want a new succeeded refund at counter 2", out.RefundStatus, out.StripeRefundID, store.notes[cn.ID].RefundAttemptSeq)
	}
}

// TestRetryRefund_AdoptionMovesTheCounter: a refund found in Stripe by its
// metadata and adopted is an answer, so it moves the counter and the next
// press sends a new key.
func TestRetryRefund_AdoptionMovesTheCounter(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	refunder.failWith = errRefundRefused
	cn := issueFullRefund(t, svc)
	refunder.failWith = nil
	refunder.foundID, refunder.foundStatus = "re_found", domain.RefundPending

	out, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
	if err != nil {
		t.Fatalf("RetryRefund: %v", err)
	}
	if out.StripeRefundID != "re_found" || store.notes[cn.ID].RefundAttemptSeq != 2 || len(refunder.calls) != 1 {
		t.Errorf("note = (refund %q, counter %d) after %d requests, want re_found adopted at counter 2 with no new request",
			out.StripeRefundID, store.notes[cn.ID].RefundAttemptSeq, len(refunder.calls))
	}
}

// TestRetryRefund_FailedSearchLeavesTheNote: the search for a refund Stripe
// made runs before the claim, so when it fails the note is as it was.
func TestRetryRefund_FailedSearchLeavesTheNote(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	refunder.failWith = errRefundRefused
	cn := issueFullRefund(t, svc)
	before := store.notes[cn.ID]
	refunder.findErr = fmt.Errorf("stripe: list refunds: An unknown error occurred")

	if _, err := svc.RetryRefund(context.Background(), "t1", cn.ID); err == nil {
		t.Fatal("RetryRefund returned no error for a failed search")
	}
	if after := store.notes[cn.ID]; after.RefundStatus != before.RefundStatus || after.RefundUnknownKey != "" || after.RefundAttemptSeq != before.RefundAttemptSeq || len(refunder.calls) != 1 {
		t.Errorf("note = (%q, key %q, counter %d) after %d requests, want it as before (%q, counter %d) with no new request",
			after.RefundStatus, after.RefundUnknownKey, after.RefundAttemptSeq, len(refunder.calls), before.RefundStatus, before.RefundAttemptSeq)
	}
}

// TestIssue_LateRefundWriteLosesToARetrysAnswer: the refund request sent when
// a note is issued records its answer only while the note's attempt counter
// is still 0. A Retry refund that resent the same request after Stripe
// answered it got Stripe's saved answer and recorded it first, so the late
// write is skipped: the note holds the one refund, at counter 1.
func TestIssue_LateRefundWriteLosesToARetrysAnswer(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	var noteID string
	refunder.afterAnswer = func() {
		refunder.afterAnswer = nil
		for id := range store.notes { // the note just issued, the store's only one
			noteID = id
		}
		if _, err := svc.RetryRefund(context.Background(), "t1", noteID); err != nil {
			t.Errorf("the retry: %v", err)
		}
	}
	issueFullRefund(t, svc)
	got := store.notes[noteID]
	if got.RefundStatus != domain.RefundSucceeded || got.RefundAttemptSeq != 1 || got.StripeRefundID != "re_fake_1" {
		t.Errorf("note = (%q, counter %d, refund %q), want the one refund re_fake_1 recorded once, at counter 1", got.RefundStatus, got.RefundAttemptSeq, got.StripeRefundID)
	}
}
