package creditnote

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// fakeRefunder records refund calls so tests can assert the Stripe leg ran
// (or didn't) with the expected amount. The returned refund ID is
// deterministic for easy assertions.
//
// The reconcile/search knobs default to "provider knows nothing": GetRefund
// echoes getStatus (or the stored-status semantics a test scripts), and
// FindRefundForCreditNote returns foundID/foundStatus (default none). Tests
// for the retry convergence paths script these to simulate lost responses.
type fakeRefunder struct {
	calls        []fakeRefundCall
	failWith     error
	returnStatus domain.RefundStatus // empty → succeeded (back-compat with existing tests)

	getCalls    []string
	getStatus   domain.RefundStatus            // empty → succeeded
	getStatusOf map[string]domain.RefundStatus // per refund id; wins over getStatus
	getReason   string
	getErr      error
	findCalls   []fakeFindCall
	foundID     string
	foundStatus domain.RefundStatus
	findErr     error
	// connectedErr is StripeConnected's answer.
	connectedErr error

	// duringCreate runs inside CreateRefund, while the request is "at
	// Stripe". A test passes a context's cancel func to end the caller's
	// context in the middle of the call.
	duringCreate func()
	// afterAnswer runs once Stripe has made the refund and answered, just
	// before CreateRefund returns: the caller's context can end right then.
	afterAnswer func()
	// duringGet runs inside GetRefund, while the read is "at Stripe".
	duringGet func()

	// Stripe's idempotency keys: a request under a key Stripe answered gets
	// that answer and makes nothing, and one under a key whose request is
	// still running gets a 409. Stripe keeps the answers of requests it ran,
	// a refund made or a refusal, and no other.
	answered map[string]fakeAnswer
	running  map[string]bool
}

type fakeAnswer struct {
	refundID string
	status   domain.RefundStatus
	err      error
}

// errRefundKeyInUse is Stripe's 409 for a request under a key whose first
// request is still running: an unclear answer.
var errRefundKeyInUse = &outcomeErr{msg: "stripe refund: There is currently another in-progress request using this Stripe API Key", unknown: true}

type fakeRefundCall struct {
	paymentIntentID string
	amountCents     int64
	idempotencyKey  string
	creditNoteID    string
}

type fakeFindCall struct {
	paymentIntentID string
	creditNoteID    string
}

func (f *fakeRefunder) CreateRefund(ctx context.Context, paymentIntentID string, amountCents int64, idempotencyKey, creditNoteID string) (string, domain.RefundStatus, error) {
	f.calls = append(f.calls, fakeRefundCall{
		paymentIntentID: paymentIntentID,
		amountCents:     amountCents,
		idempotencyKey:  idempotencyKey,
		creditNoteID:    creditNoteID,
	})
	if a, ok := f.answered[idempotencyKey]; ok {
		return a.refundID, a.status, a.err
	}
	if f.running[idempotencyKey] {
		return "", "", errRefundKeyInUse
	}
	if f.running == nil {
		f.running, f.answered = map[string]bool{}, map[string]fakeAnswer{}
	}
	f.running[idempotencyKey] = true
	defer delete(f.running, idempotencyKey)
	if f.duringCreate != nil {
		f.duringCreate()
		// stripe-go gives up when the caller's context ends, with no answer
		// from Stripe. The Stripe refunder reads that as "result unknown",
		// as it reads any error that is not Stripe's own.
		if err := ctx.Err(); err != nil {
			return "", "", &outcomeErr{msg: "stripe refund: Post \"https://api.stripe.com/v1/refunds\": " + err.Error(), unknown: true}
		}
	}
	if f.failWith != nil {
		if oe, ok := f.failWith.(*outcomeErr); ok && !oe.unknown && !oe.notRun {
			f.answered[idempotencyKey] = fakeAnswer{err: f.failWith}
		}
		return "", "", f.failWith
	}
	status := f.returnStatus
	if status == "" {
		status = domain.RefundSucceeded
	}
	id := fmt.Sprintf("re_fake_%d", len(f.calls))
	f.answered[idempotencyKey] = fakeAnswer{refundID: id, status: status}
	if f.afterAnswer != nil {
		f.afterAnswer()
	}
	return id, status, nil
}

func (f *fakeRefunder) GetRefund(_ context.Context, refundID string) (domain.RefundStatus, string, error) {
	f.getCalls = append(f.getCalls, refundID)
	if f.duringGet != nil {
		f.duringGet()
	}
	if f.getErr != nil {
		return "", "", f.getErr
	}
	if status, ok := f.getStatusOf[refundID]; ok {
		return status, f.getReason, nil
	}
	status := f.getStatus
	if status == "" {
		status = domain.RefundSucceeded
	}
	return status, f.getReason, nil
}

func (f *fakeRefunder) FindRefundForCreditNote(_ context.Context, paymentIntentID, creditNoteID string) (string, domain.RefundStatus, error) {
	f.findCalls = append(f.findCalls, fakeFindCall{
		paymentIntentID: paymentIntentID,
		creditNoteID:    creditNoteID,
	})
	if f.findErr != nil {
		return "", "", f.findErr
	}
	return f.foundID, f.foundStatus, nil
}

func (f *fakeRefunder) StripeConnected(context.Context) error { return f.connectedErr }

// setupRefundSvc builds a Service with a paid invoice ready for refund. The
// invoice starts at $100 paid, no existing refunds.
func setupRefundSvc(t *testing.T) (*Service, *memStore, *memInvoiceReader, *fakeRefunder) {
	t.Helper()
	store := newMemStore()
	invoices := &memInvoiceReader{
		invoices: map[string]domain.Invoice{
			"inv_paid": {
				ID:                    "inv_paid",
				TenantID:              "t1",
				CustomerID:            "cus_1",
				Status:                domain.InvoicePaid,
				PaymentStatus:         domain.PaymentSucceeded,
				Currency:              "USD",
				TotalAmountCents:      10000,
				AmountPaidCents:       10000,
				StripePaymentIntentID: "pi_test_123",
			},
		},
	}
	refunder := &fakeRefunder{}
	svc := NewService(store, invoices, refunder)
	svc.SetNumberGenerator(&fakeCNNumbers{})
	svc.SetStripeRefundRecording(noStripeRefunds{}, nil, nil)
	return svc, store, invoices, refunder
}

// issueNote stores cn as issued on inv, as the transaction of an unused
// credit refund or of a note recording a refund made in Stripe leaves it,
// then runs the legs after that commit (runPostIssueExternalLegs): the card
// refund, when it has not run, and the tax reversal. It returns the note as
// the legs leave it.
func issueNote(t *testing.T, svc *Service, inv domain.Invoice, cn domain.CreditNote) domain.CreditNote {
	t.Helper()
	ctx := context.Background()
	store := svc.store.(*memStore)
	cn.InvoiceID, cn.CustomerID, cn.Currency, cn.Status = inv.ID, inv.CustomerID, inv.Currency, domain.CreditNoteDraft
	if cn.CreditNoteNumber == "" {
		cn.CreditNoteNumber = fmt.Sprintf("CN-TEST-%04d", len(store.notes)+1)
	}
	if cn.RefundStatus == "" {
		cn.RefundStatus = domain.RefundNone
	}
	created, err := store.insert(ctx, inv.TenantID, cn)
	if err != nil {
		t.Fatalf("store note: %v", err)
	}
	if _, err := store.transition(ctx, inv.TenantID, created.ID, domain.CreditNoteDraft, domain.CreditNoteIssued); err != nil {
		t.Fatalf("issue note: %v", err)
	}
	out, err := svc.runPostIssueExternalLegs(ctx, inv.TenantID, store.notes[created.ID], inv)
	if err != nil {
		t.Fatalf("legs after the issue: %v", err)
	}
	return out
}

// issueFullRefund issues a note on inv_paid that refunds the whole 100.00 to
// the card, as an unused credit refund does, and returns it after its card
// refund.
func issueFullRefund(t *testing.T, svc *Service) domain.CreditNote {
	t.Helper()
	return issueNote(t, svc, svc.invoices.(*memInvoiceReader).invoices["inv_paid"], domain.CreditNote{
		Reason: "refund", SubtotalCents: 10000, TotalCents: 10000, RefundAmountCents: 10000,
	})
}

// TestRetryRefund_RefusesWithoutTheRefundStore: the guard against refunding
// twice reads the refunds made in Stripe; a service built without their store
// refuses Retry refund instead of sending it unguarded.
func TestRetryRefund_RefusesWithoutTheRefundStore(t *testing.T) {
	svc, store, _, refunder := setupRefundSvc(t)
	svc.refunds = nil
	cn, err := store.insert(context.Background(), "t1", domain.CreditNote{
		TenantID: "t1", InvoiceID: "inv_paid", CustomerID: "cus_1", CreditNoteNumber: "CN-UNWIRED",
		Status: domain.CreditNoteIssued, Reason: "retry", SubtotalCents: 5000, TotalCents: 5000,
		RefundAmountCents: 5000, Currency: "USD", RefundStatus: domain.RefundFailed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RetryRefund(context.Background(), "t1", cn.ID); err == nil || len(refunder.calls) != 0 {
		t.Errorf("Retry refund with no refund store: %v, %d refund calls; want an error and none", err, len(refunder.calls))
	}
}

// noStripeRefunds is the Stripe-refund store of invoices with no refund made
// in Stripe, which the guard against refunding twice reads (Retry refund,
// an unused credit refund, returned another way).
type noStripeRefunds struct{ StripeRefundStore }

func (noStripeRefunds) ListStripeRefundsByInvoice(context.Context, string, string) ([]domain.InvoiceStripeRefund, error) {
	return nil, nil
}

func (noStripeRefunds) ListStripeRefundsByInvoiceTx(context.Context, *sql.Tx, string) ([]domain.InvoiceStripeRefund, error) {
	return nil, nil
}

// TestIssue_PassesIdempotencyKeyToStripe locks in the contract that the
// card refund after an issue always passes a deterministic idempotency key
// to the refunder. Without this, a retry after a partial-failure (e.g.
// post-refund credit-grant DB error) would call Stripe again with no
// dedup and create a DUPLICATE refund — customer over-refunded.
//
// Key shape: `hardcount_cn_<cn_id>`. Same key + same params returns the
// cached response from Stripe.
func TestIssue_PassesIdempotencyKeyToStripe(t *testing.T) {
	svc, _, _, refunder := setupRefundSvc(t)
	cn := issueFullRefund(t, svc)

	if len(refunder.calls) != 1 {
		t.Fatalf("expected 1 refund call, got %d", len(refunder.calls))
	}
	expected := "hardcount_cn_" + cn.ID
	if refunder.calls[0].idempotencyKey != expected {
		t.Errorf("idempotency_key: got %q, want %q", refunder.calls[0].idempotencyKey, expected)
	}
}

// TestRetryRefund exercises the operator-driven retry of a Stripe
// refund leg that failed or was pending after its issue. The CN itself
// stays issued; only the cash-back leg is re-driven.
//
// The retry converges via reconcile-then-create (ADR-063 amendment,
// 2026-08-04), NOT via key reuse: an earlier version of this test pinned
// the retry to the issue's eternal `hardcount_cn_<id>` key, encoding the exact
// broken premise the amendment removes — Stripe v1 keys expire after ~24h
// (a late retry of a stuck partial refund minted a second live refund) and
// within the horizon a key replay returns the SAVED first response, stale
// against webhook-recorded truth. Convergence now rests on metadata
// adoption + a pre-create provider reconcile; the key only dedups
// presses between two recorded answers.
func TestRetryRefund(t *testing.T) {
	t.Run("failed (create never reached Stripe) → search finds nothing → fresh create succeeds", func(t *testing.T) {
		svc, store, _, refunder := setupRefundSvc(t)

		cn, err := store.insert(context.Background(), "t1", domain.CreditNote{
			TenantID: "t1", InvoiceID: "inv_paid", CustomerID: "cus_1",
			CreditNoteNumber:  "CN-RETRY-1",
			Status:            domain.CreditNoteDraft,
			Reason:            "retry",
			SubtotalCents:     5000,
			TotalCents:        5000,
			RefundAmountCents: 5000,
			Currency:          "USD",
			RefundStatus:      domain.RefundFailed,
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		// Manually transition to issued (bypass the issue so we
		// land at status=issued + refund_status=failed for the retry
		// test).
		stale := store.notes[cn.ID]
		stale.Status = domain.CreditNoteIssued
		store.notes[cn.ID] = stale

		out, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
		if err != nil {
			t.Fatalf("RetryRefund: %v", err)
		}
		if out.RefundStatus != domain.RefundSucceeded {
			t.Errorf("refund_status: got %q want succeeded", out.RefundStatus)
		}
		if out.StripeRefundID == "" {
			t.Error("stripe_refund_id should be set after successful retry")
		}
		if len(refunder.calls) != 1 {
			t.Fatalf("expected 1 refund call, got %d", len(refunder.calls))
		}
		// Empty stored id → the reconcile lane is skipped and the SEARCH lane
		// must run before any create (lost-response recovery).
		if len(refunder.findCalls) != 1 {
			t.Fatalf("expected 1 provider search before create, got %d", len(refunder.findCalls))
		}
		if refunder.findCalls[0].creditNoteID != cn.ID {
			t.Errorf("search: got %+v, want cn=%s", refunder.findCalls[0], cn.ID)
		}
		// The key is built from the note's attempt counter — deliberately NOT
		// the issue's eternal key (expired keys can't dedup; a replayed saved
		// response would be stale) — and the create must stamp the CN id as
		// metadata, which is what future adoption converges on.
		if key := refunder.calls[0].idempotencyKey; key != "hardcount_cn_"+cn.ID+"_r0" {
			t.Errorf("idempotency_key: got %q, want hardcount_cn_%s_r0", key, cn.ID)
		}
		if refunder.calls[0].creditNoteID != cn.ID {
			t.Errorf("create must stamp hardcount_cn_id metadata: got %q want %q", refunder.calls[0].creditNoteID, cn.ID)
		}
	})

	t.Run("Stripe not connected → 409 before any Stripe call, the note unchanged (#1559)", func(t *testing.T) {
		svc, store, _, refunder := setupRefundSvc(t)
		refunder.connectedErr = errs.StripeNotConnected()
		cn, _ := store.insert(context.Background(), "t1", domain.CreditNote{
			TenantID: "t1", InvoiceID: "inv_paid", CustomerID: "cus_1",
			CreditNoteNumber: "CN-NO-STRIPE", Status: domain.CreditNoteDraft,
			Reason: "retry", SubtotalCents: 5000, TotalCents: 5000,
			RefundAmountCents: 5000, Currency: "USD",
			RefundStatus: domain.RefundFailed,
		})
		stale := store.notes[cn.ID]
		stale.Status = domain.CreditNoteIssued
		store.notes[cn.ID] = stale

		_, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
		if errs.Code(err) != errs.CodeStripeNotConnected {
			t.Fatalf("err = %v, want stripe_not_connected", err)
		}
		if got := store.notes[cn.ID].RefundStatus; got != domain.RefundFailed {
			t.Errorf("refund_status = %q, want failed: the retry claimed the refund", got)
		}
		if n := len(refunder.getCalls) + len(refunder.findCalls) + len(refunder.calls); n != 0 {
			t.Errorf("%d Stripe calls, want none", n)
		}
	})

	t.Run("stored id still pending at provider → NO second refund is created", func(t *testing.T) {
		svc, store, _, refunder := setupRefundSvc(t)
		refunder.getStatus = domain.RefundPending
		cn, _ := store.insert(context.Background(), "t1", domain.CreditNote{
			TenantID: "t1", InvoiceID: "inv_paid", CustomerID: "cus_1",
			CreditNoteNumber: "CN-STUCK", Status: domain.CreditNoteDraft,
			Reason: "retry", SubtotalCents: 5000, TotalCents: 5000,
			RefundAmountCents: 5000, Currency: "USD",
			RefundStatus: domain.RefundPending,
		})
		stale := store.notes[cn.ID]
		stale.Status = domain.CreditNoteIssued
		stale.StripeRefundID = "re_stuck_1"
		store.notes[cn.ID] = stale

		_, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
		if err == nil {
			t.Fatal("expected refusal while the refund is still processing at the provider")
		}
		if len(refunder.calls) != 0 {
			t.Fatalf("a second refund was created for an in-flight one: %d create calls", len(refunder.calls))
		}
		if len(refunder.getCalls) != 1 || refunder.getCalls[0] != "re_stuck_1" {
			t.Fatalf("expected one provider reconcile of re_stuck_1, got %v", refunder.getCalls)
		}
	})

	t.Run("stored id succeeded at provider (missed webhook) → recovered without a create", func(t *testing.T) {
		svc, store, _, refunder := setupRefundSvc(t)
		refunder.getStatus = domain.RefundSucceeded
		cn, _ := store.insert(context.Background(), "t1", domain.CreditNote{
			TenantID: "t1", InvoiceID: "inv_paid", CustomerID: "cus_1",
			CreditNoteNumber: "CN-MISSED-WH", Status: domain.CreditNoteDraft,
			Reason: "retry", SubtotalCents: 5000, TotalCents: 5000,
			RefundAmountCents: 5000, Currency: "USD",
			RefundStatus: domain.RefundPending,
		})
		stale := store.notes[cn.ID]
		stale.Status = domain.CreditNoteIssued
		stale.StripeRefundID = "re_lost_wh"
		store.notes[cn.ID] = stale

		out, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
		if err != nil {
			t.Fatalf("RetryRefund: %v", err)
		}
		if out.RefundStatus != domain.RefundSucceeded {
			t.Errorf("refund_status: got %q want succeeded (provider truth adopted)", out.RefundStatus)
		}
		if len(refunder.calls) != 0 {
			t.Fatalf("reconcile recovered the outcome; create must not run (got %d calls)", len(refunder.calls))
		}
	})

	t.Run("empty stored id but Stripe HAS the refund → adopted, never duplicated", func(t *testing.T) {
		svc, store, _, refunder := setupRefundSvc(t)
		refunder.foundID = "re_orphan_1"
		refunder.foundStatus = domain.RefundSucceeded
		cn, _ := store.insert(context.Background(), "t1", domain.CreditNote{
			TenantID: "t1", InvoiceID: "inv_paid", CustomerID: "cus_1",
			CreditNoteNumber: "CN-ORPHAN", Status: domain.CreditNoteDraft,
			Reason: "retry", SubtotalCents: 5000, TotalCents: 5000,
			RefundAmountCents: 5000, Currency: "USD",
			RefundStatus: domain.RefundFailed, // create errored; Stripe minted anyway
		})
		stale := store.notes[cn.ID]
		stale.Status = domain.CreditNoteIssued
		store.notes[cn.ID] = stale

		out, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
		if err != nil {
			t.Fatalf("RetryRefund: %v", err)
		}
		if out.StripeRefundID != "re_orphan_1" || out.RefundStatus != domain.RefundSucceeded {
			t.Errorf("adoption: got (%q,%q) want (re_orphan_1, succeeded)", out.StripeRefundID, out.RefundStatus)
		}
		if len(refunder.calls) != 0 {
			t.Fatalf("orphan existed at Stripe; create must not run (got %d calls)", len(refunder.calls))
		}
	})

	t.Run("provider-confirmed-failed id → live-only search finds nothing, creates anew", func(t *testing.T) {
		svc, store, _, refunder := setupRefundSvc(t)
		refunder.getStatusOf = map[string]domain.RefundStatus{"re_dead_1": domain.RefundFailed}
		refunder.getReason = "expired_or_canceled_card"
		cn, _ := store.insert(context.Background(), "t1", domain.CreditNote{
			TenantID: "t1", InvoiceID: "inv_paid", CustomerID: "cus_1",
			CreditNoteNumber: "CN-DEAD-REDRIVE", Status: domain.CreditNoteDraft,
			Reason: "retry", SubtotalCents: 5000, TotalCents: 5000,
			RefundAmountCents: 5000, Currency: "USD",
			RefundStatus: domain.RefundFailed,
		})
		stale := store.notes[cn.ID]
		stale.Status = domain.CreditNoteIssued
		stale.StripeRefundID = "re_dead_1"
		store.notes[cn.ID] = stale

		out, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
		if err != nil {
			t.Fatalf("RetryRefund: %v", err)
		}
		if len(refunder.findCalls) != 1 {
			t.Fatalf("expected exactly one live-refund search, got %d", len(refunder.findCalls))
		}
		if len(refunder.calls) != 1 {
			t.Fatalf("expected exactly one fresh create, got %d", len(refunder.calls))
		}
		if out.RefundStatus != domain.RefundSucceeded || out.StripeRefundID == "re_dead_1" {
			t.Errorf("re-drive result: got (%q,%q), want a NEW succeeded refund", out.StripeRefundID, out.RefundStatus)
		}
	})

	t.Run("rejects already-succeeded refund", func(t *testing.T) {
		svc, store, _, _ := setupRefundSvc(t)
		cn, _ := store.insert(context.Background(), "t1", domain.CreditNote{
			TenantID: "t1", InvoiceID: "inv_paid", CustomerID: "cus_1",
			CreditNoteNumber:  "CN-OK",
			Status:            domain.CreditNoteIssued,
			RefundAmountCents: 5000,
			Currency:          "USD",
			RefundStatus:      domain.RefundSucceeded,
			StripeRefundID:    "re_prior",
		})
		_, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
		if err == nil {
			t.Error("expected retry on already-succeeded refund to reject")
		}
	})

	t.Run("rejects draft CN", func(t *testing.T) {
		svc, store, _, _ := setupRefundSvc(t)
		cn, _ := store.insert(context.Background(), "t1", domain.CreditNote{
			TenantID: "t1", InvoiceID: "inv_paid", CustomerID: "cus_1",
			CreditNoteNumber:  "CN-DRAFT",
			Status:            domain.CreditNoteDraft,
			RefundAmountCents: 5000,
			Currency:          "USD",
			RefundStatus:      domain.RefundFailed,
		})
		_, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
		if err == nil {
			t.Error("expected retry on draft CN to reject")
		}
	})

	t.Run("rejects credit-only CN (no refund leg)", func(t *testing.T) {
		svc, store, _, _ := setupRefundSvc(t)
		cn, _ := store.insert(context.Background(), "t1", domain.CreditNote{
			TenantID: "t1", InvoiceID: "inv_paid", CustomerID: "cus_1",
			CreditNoteNumber:  "CN-CREDIT-ONLY",
			Status:            domain.CreditNoteIssued,
			RefundAmountCents: 0,
			CreditAmountCents: 5000,
			Currency:          "USD",
			RefundStatus:      domain.RefundNone,
		})
		_, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
		if err == nil {
			t.Error("expected retry on credit-only CN to reject")
		}
	})

	t.Run("rejects when invoice has no PaymentIntent", func(t *testing.T) {
		svc, store, invoices, _ := setupRefundSvc(t)
		invoices.invoices["inv_no_pi"] = domain.Invoice{
			ID: "inv_no_pi", TenantID: "t1", CustomerID: "cus_1",
			Status:           domain.InvoicePaid,
			Currency:         "USD",
			TotalAmountCents: 5000,
		}
		cn, _ := store.insert(context.Background(), "t1", domain.CreditNote{
			TenantID: "t1", InvoiceID: "inv_no_pi", CustomerID: "cus_1",
			CreditNoteNumber:  "CN-NO-PI",
			Status:            domain.CreditNoteIssued,
			RefundAmountCents: 5000,
			Currency:          "USD",
			RefundStatus:      domain.RefundPending,
		})
		_, err := svc.RetryRefund(context.Background(), "t1", cn.ID)
		if err == nil {
			t.Error("expected retry to reject when invoice has no PI")
		}
	})
}

// TestIssue_SkipsStripeRefundIfAlreadyRefunded: a note that records a refund
// made in Stripe carries that refund's id, and the legs after its issue send
// no second refund. The guard is `cn.StripeRefundID == ""`.
func TestIssue_SkipsStripeRefundIfAlreadyRefunded(t *testing.T) {
	svc, _, invoices, refunder := setupRefundSvc(t)
	issueNote(t, svc, invoices.invoices["inv_paid"], domain.CreditNote{
		Reason: "refund", SubtotalCents: 5000, TotalCents: 5000, RefundAmountCents: 5000,
		RefundStatus: domain.RefundSucceeded, StripeRefundID: "re_made_in_stripe", RecordedFromStripe: true,
	})
	if len(refunder.calls) != 0 {
		t.Errorf("refund calls = %d, want 0: the refund is already made", len(refunder.calls))
	}
}
