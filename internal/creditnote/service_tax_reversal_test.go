package creditnote

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// issueRecordedRefund issues on inv a note recording a refund made in Stripe
// of cents (0: the whole invoice), as RecordStripeRefund and the operator's
// create do, with its share of the invoice's tax, and returns it after the legs that
// follow the issue: no card refund, and the tax reversal.
func issueRecordedRefund(t *testing.T, svc *Service, inv domain.Invoice, cents int64) domain.CreditNote {
	t.Helper()
	if cents == 0 {
		cents = inv.TotalAmountCents
	}
	taxCents := inv.TaxAmountCents * cents / inv.TotalAmountCents
	return issueNote(t, svc, inv, domain.CreditNote{
		Reason: "duplicate", SubtotalCents: cents - taxCents, TaxAmountCents: taxCents, TotalCents: cents,
		RefundAmountCents: cents, RefundStatus: domain.RefundSucceeded,
		StripeRefundID: fmt.Sprintf("re_%s_%d", inv.ID, cents), RecordedFromStripe: true,
	})
}

// fakeTaxReverser records reversal calls and returns a deterministic
// upstream transaction id so tests can assert idempotency + persistence.
type fakeTaxReverser struct {
	calls    []tax.ReversalRequest
	at       []time.Time // the instant each call ran on
	server   *clock.Fake // when set, each call advances it a minute
	failWith error
	returnID string
	// emptyResult makes ReverseTax return an empty ReversalResult with no
	// error — what Engine.ReverseTax returns when no provider resolves.
	emptyResult bool
}

func (f *fakeTaxReverser) ReverseTax(ctx context.Context, _ string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	f.calls = append(f.calls, req)
	f.at = append(f.at, clock.Now(ctx))
	if f.server != nil {
		f.server.Advance(time.Minute)
	}
	if f.failWith != nil {
		return nil, f.failWith
	}
	if f.emptyResult {
		return &tax.ReversalResult{}, nil
	}
	id := f.returnID
	if id == "" {
		id = "tx_reversal_fake"
	}
	return &tax.ReversalResult{TransactionID: id}, nil
}

// TestIssue_TaxReversalOnPaidInvoiceWithTransaction verifies the happy
// path: a paid invoice with a committed tax_transaction triggers a
// partial reversal at the CN's gross total, and the returned upstream id
// is persisted onto the CN.
func TestIssue_TaxReversalOnPaidInvoiceWithTransaction(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	invoices := &memInvoiceReader{
		invoices: map[string]domain.Invoice{
			"inv_paid": {
				ID: "inv_paid", TenantID: "t1", CustomerID: "cus_1",
				Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
				Currency: "USD", SubtotalCents: 10000, TaxFacts: domain.TaxFacts{TaxAmountCents: 1800},
				TotalAmountCents: 11800, AmountPaidCents: 11800,
				StripePaymentIntentID: "pi_1",
				TaxTransactionID:      "tx_upstream_1",
			},
		},
	}
	refunder := &fakeRefunder{}
	rev := &fakeTaxReverser{returnID: "tx_reversal_1"}
	svc := testparts.Fill(NewService(store, invoices, refunder, &fakeCreditGranter{}))
	svc.SetNumberGenerator(&fakeCNNumbers{})
	svc.SetTaxReverser(rev)

	cn := issueRecordedRefund(t, svc, invoices.invoices["inv_paid"], 0)
	if len(rev.calls) != 1 {
		t.Fatalf("reverse calls: got %d, want 1", len(rev.calls))
	}
	call := rev.calls[0]
	if call.OriginalTransactionID != "tx_upstream_1" {
		t.Errorf("OriginalTransactionID: got %q, want tx_upstream_1", call.OriginalTransactionID)
	}
	if call.Mode != tax.ReversalModePartial {
		t.Errorf("Mode: got %q, want partial", call.Mode)
	}
	if call.GrossAmountCents != 11800 {
		t.Errorf("GrossAmountCents: got %d, want 11800", call.GrossAmountCents)
	}
	if call.CreditNoteID == "" {
		t.Error("CreditNoteID should be set for idempotency")
	}
	// Verify reversal id got persisted.
	stored, err := store.Get(context.Background(), "t1", cn.ID)
	if err != nil {
		t.Fatalf("Get stored CN: %v", err)
	}
	if stored.TaxTransactionID != "tx_reversal_1" {
		t.Errorf("stored TaxTransactionID: got %q, want tx_reversal_1", stored.TaxTransactionID)
	}
}

// TestIssue_NoReversalWhenInvoiceHasNoTransactionID covers tenants on
// manual/none providers (or legacy invoices from before the commit
// column existed). The reverser must not be called — invoking it with
// an empty OriginalTransactionID would produce a provider error.
func TestIssue_NoReversalWhenInvoiceHasNoTransactionID(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	invoices := &memInvoiceReader{
		invoices: map[string]domain.Invoice{
			"inv_manual": {
				ID: "inv_manual", TenantID: "t1", CustomerID: "cus_1",
				Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
				Currency: "USD", SubtotalCents: 10000, TaxFacts: domain.TaxFacts{TaxAmountCents: 1800},
				TotalAmountCents: 11800, AmountPaidCents: 11800,
				StripePaymentIntentID: "pi_2",
				// TaxTransactionID deliberately empty.
			},
		},
	}
	refunder := &fakeRefunder{}
	rev := &fakeTaxReverser{}
	svc := testparts.Fill(NewService(store, invoices, refunder, &fakeCreditGranter{}))
	svc.SetNumberGenerator(&fakeCNNumbers{})
	svc.SetTaxReverser(rev)

	issueRecordedRefund(t, svc, invoices.invoices["inv_manual"], 0)
	if len(rev.calls) != 0 {
		t.Errorf("reverse calls: got %d, want 0 (no upstream state)", len(rev.calls))
	}
}

// A lost dispute's note reverses no tax, so the leg after its issue does not
// call Stripe Tax for it. Mutation: drop !cn.ReturnedByBank from the leg.
func TestIssue_NoReversalForABanksReturn(t *testing.T) {
	t.Parallel()
	invoices := &memInvoiceReader{invoices: map[string]domain.Invoice{"inv_topup": {
		ID: "inv_topup", TenantID: "t1", CustomerID: "cus_1", BillingReason: domain.BillingReasonTopup,
		Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
		Currency: "USD", SubtotalCents: 10000, TaxFacts: domain.TaxFacts{TaxAmountCents: 2000},
		TotalAmountCents: 12000, AmountPaidCents: 12000,
		StripePaymentIntentID: "pi_3", TaxTransactionID: "tx_upstream_3",
	}}}
	rev := &fakeTaxReverser{}
	svc := testparts.Fill(NewService(newMemStore(), invoices, &fakeRefunder{}, &fakeCreditGranter{}))
	svc.SetNumberGenerator(&fakeCNNumbers{})
	svc.SetTaxReverser(rev)

	issueNote(t, svc, invoices.invoices["inv_topup"], domain.CreditNote{
		Reason: "Payment reversed in a dispute", SubtotalCents: 12000, TotalCents: 12000,
		OutOfBandAmountCents: 12000, ReturnedByBank: true,
	})
	if len(rev.calls) != 0 {
		t.Errorf("reverse calls: got %d, want 0 (a bank's return reverses no tax)", len(rev.calls))
	}
}

// TestIssue_NoReverserWiredDoesNotCall covers the narrow-test and
// no-provider-configured paths. Without SetTaxReverser the CN issues
// normally without crashing.
func TestIssue_NoReverserWiredDoesNotCall(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	invoices := &memInvoiceReader{
		invoices: map[string]domain.Invoice{
			"inv_paid": {
				ID: "inv_paid", TenantID: "t1", CustomerID: "cus_1",
				Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
				Currency: "USD", TotalAmountCents: 10000, AmountPaidCents: 10000,
				StripePaymentIntentID: "pi_3",
				TaxTransactionID:      "tx_upstream_x",
			},
		},
	}
	refunder := &fakeRefunder{}
	svc := testparts.Fill(NewService(store, invoices, refunder, &fakeCreditGranter{}))
	svc.SetNumberGenerator(&fakeCNNumbers{})

	cn := issueRecordedRefund(t, svc, invoices.invoices["inv_paid"], 0)
	if cn.Status != domain.CreditNoteIssued {
		t.Errorf("status: got %q, want issued", cn.Status)
	}
	if cn.TaxTransactionID != "" {
		t.Errorf("TaxTransactionID: got %q, want empty (no reverser)", cn.TaxTransactionID)
	}
}

// TestIssue_ReversalFailureStillIssuesCN: a first try of the tax reversal
// that fails, or that the provider answers with no reversal, still issues
// the note. The try is recorded with its message and next try, and the
// marker stays for the sweep.
func TestIssue_ReversalFailureStillIssuesCN(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rev  *fakeTaxReverser
		want string
	}{
		{"the provider refuses", &fakeTaxReverser{failWith: errors.New("stripe: api error")}, "stripe: api error"},
		{"the provider returns no reversal", &fakeTaxReverser{emptyResult: true}, tax.FailureText(errNoReversal)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			invoices := &memInvoiceReader{
				invoices: map[string]domain.Invoice{
					"inv_paid": {
						ID: "inv_paid", TenantID: "t1", CustomerID: "cus_1",
						Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
						Currency: "USD", SubtotalCents: 10000, TaxFacts: domain.TaxFacts{TaxAmountCents: 1800, TaxProvider: "stripe_tax"},
						TotalAmountCents: 11800, AmountPaidCents: 11800,
						StripePaymentIntentID: "pi_4",
						TaxTransactionID:      "tx_upstream_2",
					},
				},
			}
			store.invoices = invoices
			// Every separate marker write fails: the marker must not depend on one.
			store.setPendingErr = errors.New("db: connection reset")
			svc := testparts.Fill(NewService(store, invoices, &fakeRefunder{}, &fakeCreditGranter{}))
			svc.SetNumberGenerator(&fakeCNNumbers{})
			svc.SetTaxReverser(tc.rev)

			cn := issueRecordedRefund(t, svc, invoices.invoices["inv_paid"], 0)
			if cn.Status != domain.CreditNoteIssued {
				t.Errorf("status: got %q, want issued (CN issues even on reversal failure)", cn.Status)
			}
			if cn.TaxTransactionID != "" {
				t.Errorf("TaxTransactionID: got %q, want empty on failure", cn.TaxTransactionID)
			}
			if !cn.TaxReversalPending {
				t.Error("TaxReversalPending: got false, want true — issuing marks the reversal as owed, so a failed reversal needs no second write for the sweep to re-drive it")
			}
			if cn.TaxReversalError != tc.want || cn.TaxReversalNextTryAt == nil {
				t.Errorf("after the failed first try: error=%q next=%v, want %q and a next try", cn.TaxReversalError, cn.TaxReversalNextTryAt, tc.want)
			}
			if len(tc.rev.calls) != 1 {
				t.Errorf("reverse calls: got %d, want 1", len(tc.rev.calls))
			}
		})
	}
}

// TestRetryPendingCreditNoteTaxReversal_ReDrivesAndClears proves the CN-scoped
// reconciler closes the over-remit gap #310 can't see: it re-drives a failed
// credit-note tax reversal and clears the marker on success. The first inline
// attempt fails (marked pending); the sweep, once Stripe recovers, reverses and
// stamps the transaction id.
func TestRetryPendingCreditNoteTaxReversal_ReDrivesAndClears(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	invoices := &memInvoiceReader{
		invoices: map[string]domain.Invoice{
			"inv_paid": {
				ID: "inv_paid", TenantID: "t1", CustomerID: "cus_1",
				Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
				Currency: "USD", SubtotalCents: 10000, TaxFacts: domain.TaxFacts{TaxAmountCents: 1800, TaxProvider: "stripe_tax"},
				TotalAmountCents: 11800, AmountPaidCents: 11800,
				StripePaymentIntentID: "pi_5",
				TaxTransactionID:      "tx_upstream_3",
			},
		},
	}
	store.invoices = invoices
	rev := &fakeTaxReverser{failWith: errors.New("stripe: transient")}
	svc := testparts.Fill(NewService(store, invoices, &fakeRefunder{}, &fakeCreditGranter{}))
	svc.SetNumberGenerator(&fakeCNNumbers{})
	svc.SetTaxReverser(rev)

	cn := issueRecordedRefund(t, svc, invoices.invoices["inv_paid"], 0)
	if !cn.TaxReversalPending {
		t.Fatal("precondition: CN must be marked tax_reversal_pending after the failed inline reversal")
	}

	// Stripe recovers; at the note's next try the sweep must re-drive and
	// clear the marker.
	rev.failWith = nil
	rev.returnID = "tx_reversal_recovered"
	store.timePasses()
	n, sweepErrs := svc.RetryPendingCreditNoteTaxReversal(postgres.WithLivemode(context.Background(), true), 10)
	if len(sweepErrs) != 0 {
		t.Fatalf("sweep errors: %v", sweepErrs)
	}
	if n != 1 {
		t.Errorf("recovered: got %d, want 1", n)
	}

	got, _ := store.Get(context.Background(), "t1", cn.ID)
	if got.TaxReversalPending {
		t.Error("marker not cleared after a successful re-drive")
	}
	if got.TaxTransactionID != "tx_reversal_recovered" {
		t.Errorf("reversal tx id: got %q, want tx_reversal_recovered", got.TaxTransactionID)
	}
	if len(rev.calls) != 2 {
		t.Errorf("reverse calls: got %d, want 2 (failed inline + recovered sweep)", len(rev.calls))
	}
}

// The sweep works each note on its own instant: the tick binds none, so a
// note reads the server's clock once and its reversal is dated then.
func TestRetryPendingCreditNoteTaxReversal_EachNoteOnItsOwnInstant(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	invoices := &memInvoiceReader{invoices: map[string]domain.Invoice{}}
	for _, id := range []string{"inv_a", "inv_b"} {
		invoices.invoices[id] = domain.Invoice{
			ID: id, TenantID: "t1", CustomerID: "cus_1", Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
			Currency: "USD", SubtotalCents: 10000, TaxFacts: domain.TaxFacts{TaxAmountCents: 1800, TaxProvider: "stripe_tax"},
			TotalAmountCents: 11800, AmountPaidCents: 11800, StripePaymentIntentID: "pi_" + id, TaxTransactionID: "tx_" + id,
		}
	}
	store.invoices = invoices
	base := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	server := clock.NewFake(base)
	rev := &fakeTaxReverser{failWith: errors.New("stripe: transient")}
	svc := testparts.Fill(NewService(store, invoices, &fakeRefunder{}, &fakeCreditGranter{}))
	svc.SetNumberGenerator(&fakeCNNumbers{})
	svc.SetTaxReverser(rev)
	svc.SetClock(server)
	for _, id := range []string{"inv_a", "inv_b"} {
		issueRecordedRefund(t, svc, invoices.invoices[id], 0)
	}

	rev.failWith, rev.returnID, rev.at, rev.server = nil, "tx_reversal", nil, server
	store.timePasses()
	if _, errs := svc.RetryPendingCreditNoteTaxReversal(postgres.WithLivemode(context.Background(), true), 10); len(errs) != 0 {
		t.Fatalf("sweep errors: %v", errs)
	}
	if len(rev.at) != 2 || rev.at[0].Equal(rev.at[1]) || rev.at[0].After(base.Add(time.Hour)) || rev.at[1].After(base.Add(time.Hour)) {
		t.Errorf("reversals at %v: want two, each its own read of the server's clock (from %v)", rev.at, base)
	}
}

// A note is issued and the process stops before the reversal call (here: the
// call fails, and what the store held as it began is checked). The issue
// statement already marked the reversal as owed, so the sweep makes it on a
// later tick. Before, the marker was written only after a failed call, and
// such a note was found only for 24 hours, by a second arm of the list.
func TestRetryPendingCreditNoteTaxReversal_RecoversANoteWhoseInlineReversalNeverRan(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	invoices := &memInvoiceReader{
		invoices: map[string]domain.Invoice{
			"inv_tax": {
				ID: "inv_tax", TenantID: "t1", CustomerID: "cus_1",
				Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
				Currency: "USD", SubtotalCents: 10000, TaxFacts: domain.TaxFacts{TaxAmountCents: 1000, TaxProvider: "stripe_tax"},
				TotalAmountCents: 11000, AmountPaidCents: 11000,
				StripePaymentIntentID: "pi_never_ran",
				TaxTransactionID:      "tx_upstream_never_ran",
			},
		},
	}
	store.invoices = invoices
	svc := testparts.Fill(NewService(store, invoices, &fakeRefunder{}, &fakeCreditGranter{}))
	svc.SetNumberGenerator(&fakeCNNumbers{})
	stopped := &stoppedReverser{store: store}
	svc.SetTaxReverser(stopped)

	cn := issueRecordedRefund(t, svc, invoices.invoices["inv_tax"], 0)
	if !stopped.owedAtCall {
		t.Error("the reversal was not marked as owed before the call")
	}
	if !cn.TaxReversalPending || cn.TaxTransactionID != "" {
		t.Fatalf("after issue: pending=%v tx=%q, want the reversal marked as owed and not yet made", cn.TaxReversalPending, cn.TaxTransactionID)
	}
	// The process stopped, so the failure was not recorded either, and set no wait.
	owed := store.notes[cn.ID]
	owed.TaxReversalNextTryAt = nil
	store.notes[cn.ID] = owed

	rev := &fakeTaxReverser{returnID: "tx_reversal_recovered"}
	svc.SetTaxReverser(rev)
	n, sweepErrs := svc.RetryPendingCreditNoteTaxReversal(postgres.WithLivemode(context.Background(), true), 10)
	if len(sweepErrs) != 0 || n != 1 {
		t.Fatalf("sweep: reversed=%d errs=%v, want 1 and none", n, sweepErrs)
	}
	got, _ := store.Get(context.Background(), "t1", cn.ID)
	if got.TaxTransactionID != "tx_reversal_recovered" || got.TaxReversalPending {
		t.Errorf("after the sweep: tx=%q pending=%v, want the reversal stored and the marker cleared", got.TaxTransactionID, got.TaxReversalPending)
	}
	if len(rev.calls) != 1 {
		t.Errorf("reverse calls: got %d, want 1", len(rev.calls))
	}
}

// stoppedReverser fails, and records whether the note was already marked as
// owing its reversal when the call began.
type stoppedReverser struct {
	store      *memStore
	owedAtCall bool
}

func (s *stoppedReverser) ReverseTax(ctx context.Context, tenantID string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	cn, err := s.store.Get(ctx, tenantID, req.CreditNoteID)
	s.owedAtCall = err == nil && cn.TaxReversalPending
	return nil, errors.New("the process stopped")
}

// fakeCreditGranter is a CreditGranter that holds no top-up grant.
type fakeCreditGranter struct{}

// An unused credit refund is proven on real Postgres; the unit double holds
// no commit grant.
func (f *fakeCreditGranter) TopupGrantAndBalanceTx(context.Context, *sql.Tx, string, string, time.Time) (domain.TopupGrant, int64, bool, error) {
	return domain.TopupGrant{}, 0, false, nil
}
func (f *fakeCreditGranter) LockTopupGrantAndBalanceTx(context.Context, *sql.Tx, string, string, time.Time) (domain.TopupGrant, int64, bool, error) {
	return domain.TopupGrant{}, 0, false, nil
}

func (f *fakeCreditGranter) RevokeForTopupNoteTx(context.Context, *sql.Tx, string, domain.TopupRevocation) error {
	return errors.New("fakeCreditGranter: unused credit refund is proven on real Postgres")
}

// An invoice Stripe Tax recorded with no tax still has a tax transaction: it
// records the sale in Stripe's tax reports, and Stripe reverses it like any
// other (checked in test mode, 2026-11-10: a full and a partial reversal of a
// zero-tax transaction each return a reversal with an id). So a credit note
// on it owes its reversal: the issue statement marks it, and the sweep makes
// the reversal and stores it. Before, the sweep cleared the marker with no
// call, on the belief that Stripe returns no id for such a reversal, and an
// inline reversal that failed at issue was never made.
func TestRetryPendingCreditNoteTaxReversal_ZeroTaxInvoice_IsReversedLikeAnyOther(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	invoices := &memInvoiceReader{
		invoices: map[string]domain.Invoice{
			"inv_zero_tax": {
				ID: "inv_zero_tax", TenantID: "t1", CustomerID: "cus_1",
				Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
				Currency: "USD", SubtotalCents: 10000,
				TaxFacts:         domain.TaxFacts{TaxAmountCents: 0, TaxProvider: "stripe_tax"},
				TotalAmountCents: 10000, AmountPaidCents: 10000,
				StripePaymentIntentID: "pi_zero_tax",
				TaxTransactionID:      "tx_upstream_zero_tax",
			},
		},
	}
	rev := &fakeTaxReverser{returnID: "tx_reversal_zero_tax"}
	svc := testparts.Fill(NewService(store, invoices, &fakeRefunder{}, &fakeCreditGranter{}))
	svc.SetTaxReverser(rev)
	store.invoices = invoices

	cn, err := store.insert(context.Background(), "t1", domain.CreditNote{
		InvoiceID: "inv_zero_tax", CustomerID: "cus_1", Status: domain.CreditNoteIssued,
		TotalCents: 1000, TaxReversalPending: true, TaxTransactionID: "",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	n, sweepErrs := svc.RetryPendingCreditNoteTaxReversal(postgres.WithLivemode(context.Background(), true), 10)
	if len(sweepErrs) != 0 || n != 1 {
		t.Fatalf("sweep: reversed=%d errs=%v, want 1 and none", n, sweepErrs)
	}
	if len(rev.calls) != 1 || rev.calls[0].OriginalTransactionID != "tx_upstream_zero_tax" || rev.calls[0].GrossAmountCents != 1000 ||
		rev.calls[0].Mode != tax.ReversalModePartial {
		t.Fatalf("reverse calls = %+v, want one partial reversal against the invoice's transaction for the note's total", rev.calls)
	}
	got, _ := store.Get(context.Background(), "t1", cn.ID)
	if got.TaxTransactionID != "tx_reversal_zero_tax" || got.TaxReversalPending {
		t.Errorf("after the sweep: tx=%q pending=%v, want the reversal stored and the marker cleared", got.TaxTransactionID, got.TaxReversalPending)
	}

	// A note on the same invoice, issued now, is marked as owing its reversal.
	svc.SetNumberGenerator(&fakeCNNumbers{})
	rev.failWith = errors.New("stripe: 500")
	fresh := issueRecordedRefund(t, svc, invoices.invoices["inv_zero_tax"], 2000)
	if !fresh.TaxReversalPending {
		t.Error("a note on a zero-tax invoice whose inline reversal failed must stay marked, so the sweep makes it")
	}
}

// One write stores the reversal and clears the marker, so there is no state
// in which the reversal is recorded and the note is still listed.
func TestRetryPendingCreditNoteTaxReversal_OneWriteStoresTheReversalAndClearsTheMarker(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	invoices := &memInvoiceReader{
		invoices: map[string]domain.Invoice{
			"inv_tax": {
				ID: "inv_tax", TenantID: "t1", CustomerID: "cus_1",
				Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
				Currency: "USD", SubtotalCents: 10000,
				TaxFacts:         domain.TaxFacts{TaxAmountCents: 1000},
				TotalAmountCents: 11000, AmountPaidCents: 11000,
				TaxTransactionID: "tx_upstream",
			},
		},
	}
	rev := &fakeTaxReverser{returnID: "tx_reversal_ok"}
	svc := testparts.Fill(NewService(store, invoices, &fakeRefunder{}, &fakeCreditGranter{}))
	svc.SetTaxReverser(rev)
	store.invoices = invoices

	cn, err := store.insert(context.Background(), "t1", domain.CreditNote{
		InvoiceID: "inv_tax", CustomerID: "cus_1", Status: domain.CreditNoteIssued,
		TotalCents: 5500, TaxReversalPending: true, TaxTransactionID: "",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	before := store.setPendingCalls
	if _, sweepErrs := svc.RetryPendingCreditNoteTaxReversal(postgres.WithLivemode(context.Background(), true), 10); len(sweepErrs) != 0 {
		t.Fatalf("sweep errors: %v", sweepErrs)
	}
	if got := store.setPendingCalls - before; got != 0 {
		t.Errorf("separate marker writes: got %d, want 0 — the write that stores the reversal clears the marker", got)
	}
	got, _ := store.Get(context.Background(), "t1", cn.ID)
	if got.TaxReversalPending {
		t.Error("marker not cleared")
	}
	if got.TaxTransactionID != "tx_reversal_ok" {
		t.Errorf("reversal tx id: got %q, want tx_reversal_ok", got.TaxTransactionID)
	}
}

// --- a failed re-drive keeps the note marked ---

func seedTaxOrphan(t *testing.T, store *memStore, pending bool) domain.CreditNote {
	t.Helper()
	cn, err := store.insert(context.Background(), "t1", domain.CreditNote{
		InvoiceID: "inv_tax", CustomerID: "cus_1", Status: domain.CreditNoteIssued,
		TotalCents: 5500, TaxReversalPending: pending, TaxTransactionID: "",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	return cn
}

func taxInvoiceReader() *memInvoiceReader {
	return &memInvoiceReader{invoices: map[string]domain.Invoice{
		"inv_tax": {
			ID: "inv_tax", TenantID: "t1", CustomerID: "cus_1",
			Status: domain.InvoicePaid, PaymentStatus: domain.PaymentSucceeded,
			Currency: "USD", SubtotalCents: 10000, TaxFacts: domain.TaxFacts{TaxAmountCents: 1000},
			TotalAmountCents: 11000, AmountPaidCents: 11000, TaxTransactionID: "tx_upstream",
		},
	}}
}

// A re-drive that fails records its message and its next try, and writes
// nothing else. The marker write is not used: it stamps updated_at, which
// the refunds-needing-attention rule reads as the note's age. The note then
// waits for its next try, so the next run does not take it again.
func TestRetryPendingCreditNoteTaxReversal_AFailedReDriveRecordsWhyAndWhen(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	rev := &fakeTaxReverser{failWith: errors.New("stripe 503")}
	invoices := taxInvoiceReader()
	svc := testparts.Fill(NewService(store, invoices, &fakeRefunder{}, &fakeCreditGranter{}))
	svc.SetTaxReverser(rev)
	store.invoices = invoices
	cn := seedTaxOrphan(t, store, true)

	if _, sweepErrs := svc.RetryPendingCreditNoteTaxReversal(postgres.WithLivemode(context.Background(), true), 10); len(sweepErrs) != 1 {
		t.Fatalf("errs=%v, want exactly the re-drive error", sweepErrs)
	}
	if store.setPendingCalls != 0 {
		t.Fatalf("marker writes: %d, want 0 — a failed re-drive must not write the marker", store.setPendingCalls)
	}
	got, _ := store.Get(context.Background(), "t1", cn.ID)
	if !got.TaxReversalPending {
		t.Fatal("the marker must stay set after a failed re-drive")
	}
	if got.TaxReversalError != "stripe 503" || got.TaxReversalNextTryAt == nil || time.Until(*got.TaxReversalNextTryAt) < 59*time.Minute {
		t.Fatalf("error=%q next=%v, want the provider's words and a next try at least an hour away", got.TaxReversalError, got.TaxReversalNextTryAt)
	}
	if _, sweepErrs := svc.RetryPendingCreditNoteTaxReversal(postgres.WithLivemode(context.Background(), true), 10); len(sweepErrs) != 0 || len(rev.calls) != 1 {
		t.Fatalf("the next run: errs=%v calls=%d, want the note left to wait", sweepErrs, len(rev.calls))
	}
}

// An empty reversal result on a TAX-BEARING invoice (the engine resolved
// no provider) is a failure, not a success: the marker is never cleared and
// the row is not counted reversed. Before 2026-08-30 this path cleared the
// marker and reported advanced=1.
func TestRetryPendingCreditNoteTaxReversal_EmptyResultOnTaxBearingInvoiceIsFailure(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	rev := &fakeTaxReverser{emptyResult: true} // provider returned no transaction
	invoices := taxInvoiceReader()
	svc := testparts.Fill(NewService(store, invoices, &fakeRefunder{}, &fakeCreditGranter{}))
	svc.SetTaxReverser(rev)
	store.invoices = invoices
	cnPending := seedTaxOrphan(t, store, true)

	n, sweepErrs := svc.RetryPendingCreditNoteTaxReversal(postgres.WithLivemode(context.Background(), true), 10)
	if n != 0 {
		t.Fatalf("reversed=%d, want 0 — an empty result reversed nothing", n)
	}
	if len(sweepErrs) != 1 {
		t.Fatalf("errs=%v, want the one re-drive error", sweepErrs)
	}
	got, _ := store.Get(context.Background(), "t1", cnPending.ID)
	if !got.TaxReversalPending {
		t.Error("marker must stay true after an empty-result re-drive")
	}
	if got.TaxTransactionID != "" {
		t.Error("no transaction must be stamped")
	}
}
