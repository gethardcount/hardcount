package creditnote

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// TestRequestKey: the key each refund status calls for, as the issue leg and
// Retry refund send it.
func TestRequestKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status domain.RefundStatus
		want   string
	}{
		{domain.RefundNone, "hardcount_cn_cn1"},
		{domain.RefundUnknown, "stored_key"},
		{domain.RefundFailed, "hardcount_cn_cn1_r3"},
		{domain.RefundPending, "hardcount_cn_cn1_r3"},
	} {
		cn := domain.CreditNote{ID: "cn1", RefundStatus: tc.status, RefundAttemptSeq: 3}
		if tc.status == domain.RefundUnknown {
			cn.RefundUnknownKey = "stored_key"
		}
		if got := requestKey(cn); got != tc.want {
			t.Errorf("%s: key %q, want %q", tc.status, got, tc.want)
		}
	}
}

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
	want := []string{"hardcount_cn_" + cn.ID, "hardcount_cn_" + cn.ID + "_r1", "hardcount_cn_" + cn.ID + "_r2"}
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

// recordNewerRefund stages, inside a request's wait for its answer, the chain
// that leaves that answer on no note: another press records the request's
// refund, the refund fails, and a third press records a new one.
func recordNewerRefund(t *testing.T, svc *Service, store *memStore, refunder *fakeRefunder, noteID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := svc.RetryRefund(ctx, "t1", noteID); err != nil {
		t.Errorf("the press that records the request's refund: %v", err)
	}
	refundID := store.notes[noteID].StripeRefundID
	if err := svc.ApplyRefundWebhook(ctx, "t1", refundID, domain.RefundFailed, "lost_or_stolen_card"); err != nil {
		t.Errorf("webhook: %v", err)
	}
	refunder.getStatusOf = map[string]domain.RefundStatus{refundID: domain.RefundFailed}
	if _, err := svc.RetryRefund(ctx, "t1", noteID); err != nil {
		t.Errorf("the press that records a new refund: %v", err)
	}
}

// TestIssue_RefundOnNoNoteReturnsTheIssuedNote: when the issue's own refund
// answer lands on no note, the issue still returns the issued note. An error
// would free the request's Idempotency-Key, and a resend would issue a second
// note.
func TestIssue_RefundOnNoNoteReturnsTheIssuedNote(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	refunder.afterAnswer = func() {
		refunder.afterAnswer = nil
		for id := range store.notes { // the note just issued, the store's only one
			recordNewerRefund(t, svc, store, refunder, id)
		}
	}
	cn := issueFullRefund(t, svc) // fails the test on an error
	if held := store.notes[cn.ID]; cn.Status != domain.CreditNoteIssued || cn.StripeRefundID != held.StripeRefundID || held.RefundAttemptSeq != 2 {
		t.Errorf("returned note = (%q, refund %q), want the issued note holding the newer refund %q at counter 2 (counter %d)", cn.Status, cn.StripeRefundID, held.StripeRefundID, held.RefundAttemptSeq)
	}
}

// TestRetryRefund_RefundOnNoNoteAnswersInvalidState: when a press's answer
// lands on no note, Retry refund returns RefundNotRecordedError naming that
// refund, which the API answers 409 invalid_state.
func TestRetryRefund_RefundOnNoNoteAnswersInvalidState(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	refunder.failWith = errRefundRefused
	cn := issueFullRefund(t, svc)
	refunder.failWith = nil
	refunder.afterAnswer = func() {
		refunder.afterAnswer = nil
		recordNewerRefund(t, svc, store, refunder, cn.ID)
	}

	_, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
	var notRecorded *RefundNotRecordedError
	if !errors.As(err, &notRecorded) || !errors.Is(err, errs.ErrInvalidState) {
		t.Fatalf("err = %v, want RefundNotRecordedError answered as invalid state", err)
	}
	if held := store.notes[cn.ID].StripeRefundID; notRecorded.RefundID == held || notRecorded.HeldRefundID != held {
		t.Errorf("error names refund %q holding %q; the note holds %q", notRecorded.RefundID, notRecorded.HeldRefundID, held)
	}
}
