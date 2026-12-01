package invoice

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

// finalizeFailingStore fails the draft→finalized write, the one durable step
// of finalize for an engine invoice. A tax retry finalizes on its tax write's
// transaction (FinalizeDraftTx).
type finalizeFailingStore struct {
	*memStore
}

func (s finalizeFailingStore) FinalizeDraftTx(context.Context, *sql.Tx, string, string, func(*sql.Tx, domain.Invoice) error) (domain.Invoice, error) {
	return domain.Invoice{}, errors.New("connection reset")
}

func taxPendingCycleDraft(id string) domain.Invoice {
	return domain.Invoice{
		ID: id, TenantID: "t1", CustomerID: "cus_a",
		Status: domain.InvoiceDraft, PaymentStatus: domain.PaymentPending,
		TaxFacts:      domain.TaxFacts{TaxStatus: domain.InvoiceTaxPending, TaxErrorCode: "provider_outage"},
		BillingReason: domain.BillingReasonSubscriptionCycle, Currency: "USD",
		TotalAmountCents: 5000, AmountDueCents: 5000, CreatedAt: time.Now().UTC(),
	}
}

// TestRetryTax_FinalizeFailure_NothingIsSaved (P1-29): the finalize rides on
// the tax write's transaction, so a failed finalize rolls the tax write back.
// The row stays a draft with tax pending, which a sweep lists again, and
// RetryTax returns the error, so the sweep counts it.
func TestRetryTax_FinalizeFailure_NothingIsSaved(t *testing.T) {
	t.Run("RetryTax returns the error; the row is as it was", func(t *testing.T) {
		mem := newMemStore()
		mem.invoices["inv_1"] = taxPendingCycleDraft("inv_1")
		svc := NewService(finalizeFailingStore{mem}, nil, newMemNumberer())
		svc.SetTaxRetrier(&stubTaxRetrier{store: mem})

		out, err := svc.RetryTax(context.Background(), "t1", "inv_1")
		if err == nil {
			t.Fatal("RetryTax = nil after a failed finalize, want the error")
		}
		if out.ID != "" {
			t.Errorf("RetryTax returned invoice %q with its error, want none: nothing was saved", out.ID)
		}
		got := mem.invoices["inv_1"]
		if got.Status != domain.InvoiceDraft || got.TaxStatus != domain.InvoiceTaxPending {
			t.Errorf("status = %s, tax_status = %s; want draft with tax pending (the tax write rolled back with the finalize)", got.Status, got.TaxStatus)
		}
	})

	t.Run("RetryPendingTax counts it as an error, not as advanced", func(t *testing.T) {
		mem := newMemStore()
		mem.invoices["inv_1"] = taxPendingCycleDraft("inv_1")
		svc := NewService(finalizeFailingStore{mem}, nil, newMemNumberer())
		svc.SetTaxRetrier(&stubTaxRetrier{store: mem})

		processed, errs := svc.RetryPendingTax(postgres.WithLivemode(context.Background(), true), 50)
		if processed != 0 || len(errs) != 1 {
			t.Errorf("RetryPendingTax = %d processed, %d errors; want 0 and 1", processed, len(errs))
		}
	})
}

// finalizeRefusingStore refuses the draft→finalized write as a state
// conflict.
type finalizeRefusingStore struct {
	*memStore
}

func (s finalizeRefusingStore) FinalizeDraftTx(context.Context, *sql.Tx, string, string, func(*sql.Tx, domain.Invoice) error) (domain.Invoice, error) {
	return domain.Invoice{}, errs.InvalidState("invoice is not a draft")
}

// TestRetryTaxHandler_FinalizeFailure_NoAuditRow: a click whose finalize
// failed saved no tax, so it answers the error and writes no retry_tax audit
// row. A state conflict answers 409 with a message naming the finalize; a
// database error answers 500 internal_error (its text stays in the log).
func TestRetryTaxHandler_FinalizeFailure_NoAuditRow(t *testing.T) {
	cases := []struct {
		name     string
		store    func(*memStore) Store
		wantCode int
		wantBody string
	}{
		{"database error", func(m *memStore) Store { return finalizeFailingStore{m} }, http.StatusInternalServerError, "internal_error"},
		{"state conflict", func(m *memStore) Store { return finalizeRefusingStore{m} }, http.StatusConflict, "could not be finalized"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mem := newMemStore()
			draft := taxPendingCycleDraft("inv_1")
			draft.InvoiceNumber = "INV-001"
			mem.invoices["inv_1"] = draft
			svc := NewService(c.store(mem), nil, newMemNumberer())
			svc.SetTaxRetrier(&stubTaxRetrier{store: mem})
			aud := &capturingInvoiceAudit{}
			h := &Handler{svc: svc, auditLogger: aud}

			req := httptest.NewRequest(http.MethodPost, "/v1/invoices/inv_1/retry-tax", nil)
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", "inv_1")
			reqCtx := auth.WithTenantID(req.Context(), "t1")
			reqCtx = context.WithValue(reqCtx, chi.RouteCtxKey, rctx)
			rr := httptest.NewRecorder()
			h.retryTax(rr, req.WithContext(reqCtx))

			if rr.Code != c.wantCode || !strings.Contains(rr.Body.String(), c.wantBody) {
				t.Errorf("status = %d, body %s; want %d containing %q", rr.Code, rr.Body.String(), c.wantCode, c.wantBody)
			}
			if _, ok := aud.firstOf(domain.AuditActionRetryTax); ok {
				t.Errorf("retry_tax audit row written for a click that saved no tax; actions=%v", aud.actions())
			}
		})
	}
}

// cancellingRetrier resolves tax like stubTaxRetrier and cancels the caller's
// ctx on its first call: a SIGTERM or a lost lease while row 1 is in flight.
// Like the real engine, it fails at once on a done ctx.
type cancellingRetrier struct {
	store  *memStore
	cancel context.CancelFunc
	calls  int
}

func (f *cancellingRetrier) RetryTaxForInvoice(ctx context.Context, tenantID, invoiceID string,
	then func(ctx context.Context, tx *sql.Tx, taxed domain.Invoice) error,
) (domain.Invoice, error) {
	f.calls++
	if err := ctx.Err(); err != nil {
		return domain.Invoice{}, err
	}
	defer f.cancel()
	return (&stubTaxRetrier{store: f.store}).RetryTaxForInvoice(ctx, tenantID, invoiceID, then)
}

func (f *cancellingRetrier) ComputeTaxForInvoice(ctx context.Context, tenantID, invoiceID string) (domain.Invoice, error) {
	return (&stubTaxRetrier{store: f.store}).ComputeTaxForInvoice(ctx, tenantID, invoiceID)
}

// cancellingCommitter is cancellingRetrier for the tax_commit sweep.
type cancellingCommitter struct {
	cancel context.CancelFunc
	calls  int
}

func (f *cancellingCommitter) CheckTaxCalculationUsable(context.Context, string, string, string) error {
	return nil
}

func (f *cancellingCommitter) CommitTax(ctx context.Context, _, _, _ string) error {
	f.calls++
	if err := ctx.Err(); err != nil {
		return err
	}
	f.cancel()
	return nil
}

// cancellingReverser is cancellingRetrier for the tax_reversal sweep.
type cancellingReverser struct {
	cancel context.CancelFunc
	calls  int
}

func (f *cancellingReverser) ReverseTax(ctx context.Context, _ string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	f.calls++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.cancel()
	return &tax.ReversalResult{TransactionID: "tax_rev_" + req.Reference}, nil
}

// TestTaxRetryLoops_StopBetweenRowsOnceCtxIsDone (RT-O1): once shutdown or a
// lost lease cancels the tick, each tax loop stops before its next row. Before,
// every remaining row was attempted and logged a "context canceled" error. A
// sweep adds no error for the stop, as processAutoCharge does: its next tick
// lists the same rows. retryStuck serves the one-shot fan-outs (Stripe
// connect, billing-profile save), which no tick repeats, so its stop is one
// error naming the rows it left.
func TestTaxRetryLoops_StopBetweenRowsOnceCtxIsDone(t *testing.T) {
	cases := []struct {
		name string
		// run drives one loop over two rows with a fake that cancels ctx
		// during the first; it returns the loop's result and the fake's calls.
		run func(ctx context.Context, cancel context.CancelFunc) (processed int, errs []error, calls int)
		// oneShot: no next tick lists the rows left, so the stop is an error.
		oneShot bool
	}{
		{"processTaxRetryBatch (tax_retry sweep)", func(ctx context.Context, cancel context.CancelFunc) (int, []error, int) {
			mem := newMemStore()
			rows := []domain.Invoice{taxPendingCycleDraft("inv_1"), taxPendingCycleDraft("inv_2")}
			for _, inv := range rows {
				mem.invoices[inv.ID] = inv
			}
			svc := NewService(mem, nil, newMemNumberer())
			f := &cancellingRetrier{store: mem, cancel: cancel}
			svc.SetTaxRetrier(f)
			n, errs := svc.processTaxRetryBatch(ctx, rows)
			return n, errs, f.calls
		}, false},
		{"retryStuck (connect and billing-profile fan-outs)", func(ctx context.Context, cancel context.CancelFunc) (int, []error, int) {
			mem := newMemStore()
			rows := []domain.Invoice{taxPendingCycleDraft("inv_1"), taxPendingCycleDraft("inv_2")}
			for _, inv := range rows {
				mem.invoices[inv.ID] = inv
			}
			svc := NewService(mem, nil, newMemNumberer())
			f := &cancellingRetrier{store: mem, cancel: cancel}
			svc.SetTaxRetrier(f)
			n, errs := svc.retryStuck(ctx, "t1", rows)
			return n, errs, f.calls
		}, true},
		{"RetryPendingTaxCommit (tax_commit sweep)", func(ctx context.Context, cancel context.CancelFunc) (int, []error, int) {
			mem := newMemStore()
			for _, id := range []string{"inv_1", "inv_2"} {
				mem.invoices[id] = domain.Invoice{
					ID: id, TenantID: "t1", Status: domain.InvoiceFinalized,
					TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK, TaxProvider: "stripe_tax", TaxCalculationID: "taxcalc_" + id},
				}
			}
			svc := NewService(mem, nil, newMemNumberer())
			f := &cancellingCommitter{cancel: cancel}
			svc.SetTaxCommitter(f)
			n, errs := svc.RetryPendingTaxCommit(ctx, 50)
			return n, errs, f.calls
		}, false},
		{"RetryPendingTaxReversal (tax_reversal sweep)", func(ctx context.Context, cancel context.CancelFunc) (int, []error, int) {
			mem := newMemStore()
			for _, id := range []string{"inv_1", "inv_2"} {
				mem.invoices[id] = domain.Invoice{
					ID: id, TenantID: "t1", Status: domain.InvoiceVoided,
					TaxFacts:         domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK, TaxProvider: "stripe_tax"},
					TaxTransactionID: "tx_" + id, TotalAmountCents: 1000, AmountDueCents: 1000,
				}
			}
			svc := NewService(mem, nil, newMemNumberer())
			f := &cancellingReverser{cancel: cancel}
			svc.SetTaxReverser(f)
			n, errs := svc.RetryPendingTaxReversal(ctx, 50)
			return n, errs, f.calls
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(postgres.WithLivemode(context.Background(), true))
			defer cancel()
			processed, errs, calls := c.run(ctx, cancel)
			if calls != 1 {
				t.Errorf("rows attempted = %d, want 1: the loop must stop before the next row once ctx is done", calls)
			}
			switch {
			case c.oneShot && (len(errs) != 1 || !strings.Contains(errs[0].Error(), "1 of 2")):
				t.Errorf("errors = %v, want one naming the 1 of 2 rows left: no tick retries a fan-out", errs)
			case !c.oneShot && len(errs) != 0:
				t.Errorf("errors = %v, want none: the next tick lists the rows left", errs)
			}
			if processed != 1 {
				t.Errorf("processed = %d, want 1 (row 1 completed before the cancel was seen)", processed)
			}
		})
	}
}

// hangingFirst hangs its first call until the context ends, as a call to Stripe
// Tax that gets no answer.
type hangingFirst struct{ calls int }

func (h *hangingFirst) wait(ctx context.Context) error {
	if h.calls++; h.calls > 1 {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

// deferLog fails a deferral on an ended context, as the store does.
type deferLog struct{ *memStore }

func (d deferLog) DeferTaxWork(ctx context.Context, tenantID, id string, next time.Time) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return d.memStore.DeferTaxWork(ctx, tenantID, id, next)
}

func (h *hangingFirst) CheckTaxCalculationUsable(context.Context, string, string, string) error {
	return nil
}

func (h *hangingFirst) CommitTax(ctx context.Context, _, _, _ string) error { return h.wait(ctx) }

func (h *hangingFirst) ReverseTax(ctx context.Context, _ string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	if err := h.wait(ctx); err != nil {
		return nil, err
	}
	return &tax.ReversalResult{TransactionID: "tax_rev_" + req.Reference}, nil
}

type hangingRetrier struct {
	hangingFirst
	stubTaxRetrier
}

func (h *hangingRetrier) RetryTaxForInvoice(ctx context.Context, tenantID, invoiceID string,
	then func(ctx context.Context, tx *sql.Tx, taxed domain.Invoice) error,
) (domain.Invoice, error) {
	if err := h.wait(ctx); err != nil {
		return domain.Invoice{}, err
	}
	return h.stubTaxRetrier.RetryTaxForInvoice(ctx, tenantID, invoiceID, then)
}

// lateReverser answers when the row's time is used up.
type lateReverser struct{}

func (lateReverser) ReverseTax(ctx context.Context, _ string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	<-ctx.Done()
	return &tax.ReversalResult{TransactionID: "tax_rev_" + req.Reference}, nil
}

// liveStamps fails the stamp of a reversal on an ended context, as the store
// does.
type liveStamps struct {
	*memStore
	stamped []string
}

func (s *liveStamps) MarkTaxReversed(ctx context.Context, tenantID, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.stamped = append(s.stamped, id)
	return s.memStore.MarkTaxReversed(ctx, tenantID, id)
}

// A reversal that Stripe makes as the row's time ends is still stamped.
func TestRetryPendingTaxReversal_AnsweredAtTheEnd_IsStamped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := newMemStore()
		mem.invoices["inv_1"] = domain.Invoice{
			ID: "inv_1", TenantID: "t1", Status: domain.InvoiceVoided,
			TaxFacts:         domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK, TaxProvider: "stripe_tax"},
			TaxTransactionID: "tx_1", TotalAmountCents: 1000, AmountDueCents: 1000,
		}
		store := &liveStamps{memStore: mem}
		svc := NewService(store, nil, newMemNumberer())
		svc.SetTaxReverser(lateReverser{})
		n, errs := svc.RetryPendingTaxReversal(postgres.WithLivemode(context.Background(), true), 50)
		if n != 1 || len(errs) != 0 || len(store.stamped) != 1 {
			t.Errorf("%d reversed, errors %v, stamped %v; want it stamped", n, errs, store.stamped)
		}
	})
}

// A row that hangs ends at rowBudget, and the sweep works the next one. A
// commit or a reversal that timed out waits before its next try, as any failed
// one does. It runs in virtual time.
func TestTaxSweeps_HangingRow_TheNextIsWorked(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), true)
	for _, tc := range []struct {
		name     string
		row      func(id string) domain.Invoice
		run      func(svc *Service, mem *memStore) (int, []error)
		deferred int
	}{
		{"tax_retry", taxPendingCycleDraft, func(svc *Service, mem *memStore) (int, []error) {
			svc.SetTaxRetrier(&hangingRetrier{stubTaxRetrier: stubTaxRetrier{store: mem}})
			return svc.RetryPendingTax(ctx, 50)
		}, 0},
		{"tax_commit", func(id string) domain.Invoice {
			return domain.Invoice{
				ID: id, TenantID: "t1", Status: domain.InvoiceFinalized,
				TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK, TaxProvider: "stripe_tax", TaxCalculationID: "taxcalc_" + id},
			}
		}, func(svc *Service, _ *memStore) (int, []error) {
			svc.SetTaxCommitter(&hangingFirst{})
			return svc.RetryPendingTaxCommit(ctx, 50)
		}, 1},
		{"tax_reversal", func(id string) domain.Invoice {
			return domain.Invoice{
				ID: id, TenantID: "t1", Status: domain.InvoiceVoided,
				TaxFacts:         domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK, TaxProvider: "stripe_tax"},
				TaxTransactionID: "tx_" + id, TotalAmountCents: 1000, AmountDueCents: 1000,
			}
		}, func(svc *Service, _ *memStore) (int, []error) {
			svc.SetTaxReverser(&hangingFirst{})
			return svc.RetryPendingTaxReversal(ctx, 50)
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mem := newMemStore()
				for _, id := range []string{"inv_1", "inv_2"} {
					mem.invoices[id] = tc.row(id)
				}
				n, errs := tc.run(NewService(deferLog{mem}, nil, newMemNumberer()), mem)
				if n != 1 || len(errs) != 1 {
					t.Errorf("%d worked, errors %v; want 1 and the hanging row's", n, errs)
				}
				deferred := 0
				for _, inv := range mem.invoices {
					if taxWorkDeferred(inv) {
						deferred++
					}
				}
				if deferred != tc.deferred {
					t.Errorf("%d rows wait before their next try, want %d", deferred, tc.deferred)
				}
			})
		})
	}
}
