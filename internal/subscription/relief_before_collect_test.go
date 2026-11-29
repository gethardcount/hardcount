package subscription

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// Issue #1272: after a cancel commits, the relief's credit notes are issued
// BEFORE the cancel's final invoice is collected, so the
// relief's balance credit reduces that invoice (ADR-088; ADR-118 amendment of
// 2026-10-19). Collection applies the balance and charges the card in one
// call, so the other order charged the card the whole invoice.
//
// The money outcome is proven on real Postgres in
// internal/billing/cancel_relief_reduces_final_invoice_integration_test.go;
// these pin the order.

var wantReliefThenFinalize = []string{"relief", "finalize:inv_final"}

func TestCancel_IssuesReliefBeforeCollectingFinalInvoice(t *testing.T) {
	svc := NewService(newMemStore(), nil)
	fb := &fakeBiller{}
	svc.SetBiller(fb)
	id := seedActiveSub(t, svc, fb)
	fb.postCommit = nil
	fb.finalCancelInv = domain.Invoice{ID: "inv_final", Currency: "USD"}
	fb.draftIDs = []string{"cn_relief"}
	fb.draftCredit = 2450

	if _, _, err := svc.Cancel(context.Background(), "t1", id); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !slices.Equal(fb.postCommit, wantReliefThenFinalize) {
		t.Errorf("post-commit legs = %v, want %v: the relief must be issued before the final invoice is collected", fb.postCommit, wantReliefThenFinalize)
	}
}

// The caller's context can end right after the cancel commits: the API
// request's timeout or a client disconnect for Cancel, the dunning tick
// stopping for dunning's cancel. The post-commit legs must still run in full.
// Collection already ignores the caller's cancellation (CollectInvoice); if
// the relief does not, its Issue fails on the first database call, the note
// waits for RetryPendingClawbackIssue, and collection charges the whole final
// invoice with the credit left on the balance: #1272 again (#1286 review).
var wantLegsLive = []error{nil, nil}

func TestCancel_PostCommitLegsOutliveCallerContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := NewService(newMemStore(), nil)
	fb := &fakeBiller{}
	svc.SetBiller(fb)
	id := seedActiveSub(t, svc, fb)
	fb.postCommit, fb.postCommitCtxErr = nil, nil
	fb.finalCancelInv = domain.Invoice{ID: "inv_final", Currency: "USD"}
	fb.draftIDs = []string{"cn_relief"}
	fb.draftCredit = 2450
	fb.onAfterCommit = cancel // the request ends as the cancel commits

	if _, _, err := svc.Cancel(ctx, "t1", id); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !slices.Equal(fb.postCommit, wantReliefThenFinalize) || !slices.Equal(fb.postCommitCtxErr, wantLegsLive) {
		t.Errorf("post-commit legs %v saw ctx.Err() = %v, want %v: the caller's cancellation must not reach them", fb.postCommit, fb.postCommitCtxErr, wantLegsLive)
	}
}

// A relief credit note that was not issued has reduced nothing yet. The
// final invoice must then not be collected in the call: collection would
// charge the card the whole of it, and the credit would land on the balance
// later. The billing run issues the note and then collects the invoice.
func TestReliefNotIssued_TheFinalInvoiceIsNotCollectedInTheCall(t *testing.T) {
	wantReliefOnly := []string{"relief"}
	notIssued := errors.New("issue relief credit note cn_relief: database is shutting down")

	svc := NewService(newMemStore(), nil)
	fb := &fakeBiller{}
	svc.SetBiller(fb)
	id := seedActiveSub(t, svc, fb)
	fb.postCommit = nil
	fb.finalCancelInv = domain.Invoice{ID: "inv_final", Currency: "USD"}
	fb.draftIDs = []string{"cn_relief"}
	fb.draftCredit = 2450
	fb.finishErr = notIssued

	if _, _, err := svc.Cancel(context.Background(), "t1", id); err != nil {
		t.Fatalf("Cancel: %v (the cancel committed; a relief left for the sweep is not its error)", err)
	}
	if !slices.Equal(fb.postCommit, wantReliefOnly) {
		t.Errorf("post-commit legs = %v, want %v: the final invoice must wait for the relief", fb.postCommit, wantReliefOnly)
	}
}
