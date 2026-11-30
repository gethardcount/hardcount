package invoice

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
)

// P1-29: a tax retry writes the tax and finalizes the draft in one
// transaction. When the finalize was a second transaction, a stop between the
// two (a SIGTERM or a lost lease on the tick's ctx, a cut COMMIT, a crash)
// left an engine draft with tax ok, which no sweep lists, so the period was
// never issued. These tests run against real Postgres.

// TestUpdateTaxAtomic_ThenRunsOnTheTransaction: then sees the taxed row on
// the write's transaction, and the row it returns is read after then. A then
// error rolls the tax write back and is returned.
//
// Mutation: commit before then, and the failing hook leaves the tax written.
func TestUpdateTaxAtomic_ThenRunsOnTheTransaction(t *testing.T) {
	r := newSnapRig(t, "P129 Then Corp")

	t.Run("then sees the taxed row; its write is in the returned row", func(t *testing.T) {
		id := r.taxPendingDraft(t, "P129-THEN-1")
		var seen domain.Invoice
		out, err := resolveTaxThen(r.ctx, r.store, r.tenantID, id, func(ctx context.Context, tx *sql.Tx, taxed domain.Invoice) error {
			seen = taxed
			_, err := tx.ExecContext(ctx, `UPDATE invoices SET memo = 'written by then' WHERE id = $1`, taxed.ID)
			return err
		})
		if err != nil {
			t.Fatalf("UpdateTaxAtomic: %v", err)
		}
		if seen.TaxStatus != domain.InvoiceTaxOK {
			t.Errorf("then saw tax_status %s, want ok (the taxed row)", seen.TaxStatus)
		}
		if out.Memo != "written by then" {
			t.Errorf("returned memo = %q, want then's write: the row is read again after then", out.Memo)
		}
	})

	t.Run("a then error rolls the tax write back", func(t *testing.T) {
		id := r.taxPendingDraft(t, "P129-THEN-2")
		before, err := r.store.Get(r.ctx, r.tenantID, id)
		if err != nil {
			t.Fatal(err)
		}
		hookErr := errors.New("finalize failed")
		_, err = resolveTaxThen(r.ctx, r.store, r.tenantID, id, func(context.Context, *sql.Tx, domain.Invoice) error {
			return hookErr
		})
		if !errors.Is(err, hookErr) {
			t.Fatalf("UpdateTaxAtomic error = %v, want then's error", err)
		}
		got, err := r.store.Get(r.ctx, r.tenantID, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.TaxStatus != domain.InvoiceTaxPending || got.TaxErrorCode != before.TaxErrorCode || got.TaxRetryCount != before.TaxRetryCount {
			t.Errorf("tax_status = %s, code = %q, tries = %d; want pending, %q, %d: the write is rolled back",
				got.TaxStatus, got.TaxErrorCode, got.TaxRetryCount, before.TaxErrorCode, before.TaxRetryCount)
		}
	})
}

// failingInTxAudit fails the in-transaction audit write.
type failingInTxAudit struct{}

func (failingInTxAudit) Log(context.Context, string, string, string, string, string, map[string]any) error {
	return nil
}

func (failingInTxAudit) LogInTx(context.Context, *sql.Tx, audit.Entry) error {
	return errors.New("audit insert failed")
}

// TestFinalize_AuditFailureRollsTheFinalizeBack: the finalize audit row is
// written on the finalize's transaction, so a finalize whose row cannot be
// written does not commit. That holds for an operator's Finalize and for a
// tax retry's, which also takes its tax write back with it.
//
// Mutation: the row goes back to a Log after the commit, and the invoice is
// finalized with no row.
func TestFinalize_AuditFailureRollsTheFinalizeBack(t *testing.T) {
	t.Run("operator Finalize", func(t *testing.T) {
		r := newSnapRig(t, "P129 Audit Finalize Corp")
		p := r.protoInvoice("P129-AUD-1", domain.InvoiceDraft, domain.BillingReasonSubscriptionCycle)
		d, err := r.store.CreateWithLineItems(r.ctx, r.tenantID, p, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.svc.SetAuditLogger(failingInTxAudit{})
		if _, err := r.svc.Finalize(r.ctx, r.tenantID, d.ID); err == nil {
			t.Fatal("Finalize = nil with a failing audit write, want the error")
		}
		got, err := r.store.Get(r.ctx, r.tenantID, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != domain.InvoiceDraft || got.PublicToken != "" {
			t.Errorf("status = %s, token %q; want a draft with no token", got.Status, got.PublicToken)
		}
	})

	t.Run("tax retry", func(t *testing.T) {
		r := newSnapRig(t, "P129 Audit Retry Corp")
		id := r.taxPendingDraft(t, "P129-AUD-2")
		r.svc.SetTaxRetrier(&resolvingTaxRetrier{db: r.db, store: r.store})
		r.svc.SetAuditLogger(failingInTxAudit{})
		if _, err := r.svc.RetryTax(r.ctx, r.tenantID, id); err == nil {
			t.Fatal("RetryTax = nil with a failing audit write, want the error")
		}
		got, err := r.store.Get(r.ctx, r.tenantID, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != domain.InvoiceDraft || got.TaxStatus != domain.InvoiceTaxPending {
			t.Errorf("status = %s, tax_status = %s; want draft with tax pending", got.Status, got.TaxStatus)
		}
	})
}

// TestRecordTaxRetryAttempt_CountsOnlyAPendingDraft: the try counter changes
// a draft whose tax is pending and nothing else. After a failed finalize on
// the refresh of an expired calculation the row is back to tax ok, and a
// finalized row was finished by someone else; neither is touched.
//
// Mutation: drop the status and tax_status terms, and the other rows change.
func TestRecordTaxRetryAttempt_CountsOnlyAPendingDraft(t *testing.T) {
	r := newSnapRig(t, "P129 Count Guard Corp")
	next := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	seed := func(num string, status domain.InvoiceStatus, taxStatus domain.InvoiceTaxStatus) string {
		t.Helper()
		p := r.protoInvoice(num, status, domain.BillingReasonSubscriptionCycle)
		p.TaxStatus = taxStatus
		d, err := r.store.CreateWithLineItems(r.ctx, r.tenantID, p, nil)
		if err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	pending := seed("P129-CNT-1", domain.InvoiceDraft, domain.InvoiceTaxPending)
	okDraft := seed("P129-CNT-2", domain.InvoiceDraft, domain.InvoiceTaxOK)
	// No write makes a finalized invoice with tax pending, so voided stands
	// for "not a draft".
	voided := seed("P129-CNT-3", domain.InvoiceVoided, domain.InvoiceTaxPending)
	for _, id := range []string{pending, okDraft, voided} {
		if err := r.store.RecordTaxRetryAttempt(r.ctx, r.tenantID, id, &next); err != nil {
			t.Fatalf("RecordTaxRetryAttempt(%s): %v", id, err)
		}
	}
	for _, c := range []struct {
		id        string
		wantCount int
		wantNext  bool
	}{{pending, 1, true}, {okDraft, 0, false}, {voided, 0, false}} {
		got, err := r.store.Get(r.ctx, r.tenantID, c.id)
		if err != nil {
			t.Fatal(err)
		}
		if got.TaxRetryCount != c.wantCount || (got.TaxNextRetryAt != nil) != c.wantNext {
			t.Errorf("%s (status %s, tax %s): tries = %d, next = %v; want %d, set %v", got.InvoiceNumber, got.Status, got.TaxStatus, got.TaxRetryCount, got.TaxNextRetryAt, c.wantCount, c.wantNext)
		}
	}
}
