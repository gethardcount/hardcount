package creditnote_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// The issued sum adds up an invoice's issued credit notes: the tax they
// reversed, which a void of the invoice does not reverse again. It used to
// page through the store's list, which returns 50 notes unless asked for
// more, so an invoice with more than 50 credit notes was under-counted.
//
// Each test puts more notes on an invoice than the largest page the store
// list returns, and checks a sum that one page alone gets wrong.

// moreThanAPage is one note past the largest page the store list returns
// (it caps Limit at 100), so a sum read from one page of any size is short.
const moreThanAPage = 101

type sumsRig struct {
	db       *postgres.DB
	ctx      context.Context
	tenantID string
	svc      *creditnote.Service
	invoices *invoice.PostgresStore
}

func newSumsRig(t *testing.T, name string) *sumsRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	invoices := invoice.NewPostgresStore(db)
	svc := testparts.Fill(creditnote.NewService(creditnote.NewPostgresStore(db), invoices, nil, nil))
	return &sumsRig{
		db:       db,
		ctx:      postgres.WithLivemode(context.Background(), false),
		tenantID: testutil.CreateTestTenant(t, db, name),
		svc:      svc,
		invoices: invoices,
	}
}

// notes writes n credit notes of cents each on the invoice, in status, as an
// earlier release left them: the oldest first, so the newest page leaves
// them out.
func (r *sumsRig) notes(t *testing.T, inv domain.Invoice, n int, cents int64, status domain.CreditNoteStatus) {
	t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	for i := range n {
		if _, err := tx.ExecContext(r.ctx, `
			INSERT INTO credit_notes (tenant_id, invoice_id, customer_id, credit_note_number, status, reason,
				subtotal_cents, total_cents, currency, issued_at, created_at)
			VALUES ($1, $2, $3, $4, $5, 'adjustment', $6, $6, 'USD',
				CASE WHEN $5 = 'issued' THEN now() END, now() + $7::float8 * interval '1 millisecond')`,
			r.tenantID, inv.ID, inv.CustomerID, fmt.Sprintf("CN-SUMS-%s-%d", status, i), status, cents, i); err != nil {
			t.Fatalf("insert note: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// 101 voided notes of 0.02, then 101 issued notes of 0.01. The voided notes
// are the oldest, so a page of 100 holds none of them, and only 100 of the
// 101 issued notes.
func TestIssuedNotesCents_CountEveryNote(t *testing.T) {
	r := newSumsRig(t, "CN Sums Every Note")
	_, inv := seedInvoiceForCN(t, r.db, r.tenantID, "sums", domain.InvoicePaid, domain.PaymentSucceeded, "pi_sums")
	r.notes(t, inv, moreThanAPage, 2, domain.CreditNoteVoided)
	r.notes(t, inv, moreThanAPage, 1, domain.CreditNoteIssued)

	issued, err := r.svc.IssuedCreditedCents(r.ctx, r.tenantID, inv.ID)
	if err != nil {
		t.Fatalf("IssuedCreditedCents: %v", err)
	}
	if issued != moreThanAPage {
		t.Errorf("IssuedCreditedCents = %d, want %d: every issued note reversed its own tax", issued, moreThanAPage)
	}
}

// reversalRecorder records the tax reversals an invoice void asks for.
type reversalRecorder struct{ reqs []tax.ReversalRequest }

func (f *reversalRecorder) ReverseTax(_ context.Context, _ string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	f.reqs = append(f.reqs, req)
	return &tax.ReversalResult{TransactionID: "tax_rev_sums"}, nil
}

// Voiding an unpaid invoice reverses the tax of the part no issued credit
// note reversed. Only an earlier release issued notes on an unpaid invoice;
// with 101 of 0.01 on 100.00, the void reverses 98.99.
func TestVoid_ReversesTaxNoIssuedNoteCovered(t *testing.T) {
	r := newSumsRig(t, "CN Sums Void Tax")
	_, inv := seedInvoiceForCN(t, r.db, r.tenantID, "sumsvoid", domain.InvoiceFinalized, domain.PaymentPending, "")
	tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(r.ctx, `UPDATE invoices SET tax_transaction_id = 'tax_sums' WHERE id = $1`, inv.ID); err != nil {
		t.Fatalf("stamp tax transaction: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r.notes(t, inv, moreThanAPage, 1, domain.CreditNoteIssued)

	rec := &reversalRecorder{}
	invSvc := testparts.Fill(invoice.NewService(r.invoices, clock.Real(), tenant.NewSettingsStore(r.db)))
	invSvc.SetTaxReverser(rec)
	invSvc.SetCreditNoteTotaler(r.svc)
	if _, err := invSvc.Void(r.ctx, r.tenantID, inv.ID); err != nil {
		t.Fatalf("void: %v", err)
	}
	if len(rec.reqs) != 1 {
		t.Fatalf("tax reversals = %d, want 1", len(rec.reqs))
	}
	got := rec.reqs[0]
	if want := inv.TotalAmountCents - moreThanAPage; got.Mode != tax.ReversalModePartial || got.GrossAmountCents != want {
		t.Errorf("void reversed %s %d, want partial %d: the issued notes reversed the rest", got.Mode, got.GrossAmountCents, want)
	}
}
