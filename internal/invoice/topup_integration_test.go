package invoice_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// topupHarness wires the invoice store with credit as its commit funder and
// the tenant settings as its numberer, as wire.go does, around one customer.
type topupHarness struct {
	db        *postgres.DB
	ctx       context.Context
	tenantID  string
	custID    string
	store     *invoice.PostgresStore
	invSvc    *invoice.Service
	creditSvc *credit.Service
}

func newTopupHarness(t *testing.T, name string) *topupHarness {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	outbox := webhook.NewOutboxStore(db)
	invStore := invoice.NewPostgresStore(db)
	invStore.SetOutboxEnqueuer(outbox)
	creditStore := credit.NewPostgresStore(db)
	creditStore.SetOutboxEnqueuer(outbox)
	creditSvc := credit.NewService(creditStore)
	invStore.SetCommitFunder(creditSvc)
	settings := tenant.NewSettingsStore(db)
	invStore.SetInvoiceNumberer(settings)
	tenantID := testutil.CreateTestTenant(t, db, name)
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{ExternalID: "cus_topup_offline", DisplayName: "Offline"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	invSvc := invoice.NewService(invStore, nil, settings)
	invSvc.SetTopupTaxer(testutil.UntaxedTopups{})
	return &topupHarness{db: db, ctx: ctx, tenantID: tenantID, custID: cust.ID, store: invStore,
		invSvc: invSvc, creditSvc: creditSvc}
}

func (h *topupHarness) create(t *testing.T, ctx context.Context, item invoice.AddLineItemInput) (domain.Invoice, error) {
	t.Helper()
	return h.invSvc.Create(ctx, h.tenantID, invoice.CreateInput{CustomerID: h.custID, Currency: "USD", LineItems: []invoice.AddLineItemInput{item}})
}

func (h *topupHarness) topup(t *testing.T) domain.Invoice {
	t.Helper()
	grant := int64(10000)
	draft, err := h.create(t, h.ctx, invoice.AddLineItemInput{Description: "Prepaid credit", Quantity: 1, UnitAmountCents: 9000, CommitGrantedCents: &grant})
	if err != nil {
		t.Fatalf("create top-up: %v", err)
	}
	return draft
}

// missingCalcTopups taxes a top-up as UntaxedTopups does, but names a
// calculation row that does not exist.
type missingCalcTopups struct{ testutil.UntaxedTopups }

func (m missingCalcTopups) TaxTopup(ctx context.Context, tenantID, customerID, currency string, line domain.InvoiceLineItem) (domain.TopupTax, error) {
	tt, err := m.UntaxedTopups.TaxTopup(ctx, tenantID, customerID, currency, line)
	tt.CalculationRecordID = "hc_tcalc_missing"
	return tt, err
}

// A top-up is created with the calculation its tax came from linked, or not
// at all: a calculation row that cannot be linked fails the create, which
// leaves no invoice.
// Mutation: accept any row count in LinkTaxCalculationTx → it is created.
func TestTopup_CreateFailsWhenItsCalculationCannotBeLinked(t *testing.T) {
	h := newTopupHarness(t, "Topup Calc Link")
	h.invSvc.SetTopupTaxer(missingCalcTopups{})
	grant := int64(10000)
	if _, err := h.create(t, h.ctx, invoice.AddLineItemInput{Description: "Prepaid credit", Quantity: 1, UnitAmountCents: 9000, CommitGrantedCents: &grant}); err == nil {
		t.Fatal("create: no error, want the calculation link to refuse")
	}
	invs, _, err := h.store.List(h.ctx, invoice.ListFilter{TenantID: h.tenantID})
	if err != nil || len(invs) != 0 {
		t.Fatalf("invoices after the refused create: %d, err %v; want none", len(invs), err)
	}
}

// A top-up's tax is always ok: the database refuses any other.
func TestTopup_DatabaseKeepsItsTaxOk(t *testing.T) {
	h := newTopupHarness(t, "Topup Tax Ok")
	draft := h.topup(t)
	tx, err := h.db.BeginTx(h.ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	_, err = tx.ExecContext(h.ctx, `UPDATE invoices SET tax_status = 'pending' WHERE id = $1`, draft.ID)
	if err == nil || !strings.Contains(err.Error(), "invoices_topup_tax_ok") {
		t.Fatalf("top-up set to tax pending: %v, want invoices_topup_tax_ok to refuse it", err)
	}
}

// Only a top-up's payment issues it. The store's Finalize refuses it, with
// op or without, and so does the tax retry, which would rewrite the tax its
// payment charges.
func TestTopup_OnlyItsPaymentIssuesIt(t *testing.T) {
	h := newTopupHarness(t, "Topup Not Finalized")
	draft := h.topup(t)
	lines, err := h.store.ListLineItems(h.ctx, h.tenantID, draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The ids Finalize would have taxed, so only the top-up rule refuses.
	lineIDs := []string{lines[0].ID}
	now := time.Now()
	for name, finalize := range map[string]func() error{
		"op nil": func() error {
			_, err := h.store.Finalize(h.ctx, h.tenantID, draft.ID, nil, nil)
			return err
		},
		"with op": func() error {
			_, err := h.store.Finalize(h.ctx, h.tenantID, draft.ID, &invoice.OperatorFinalize{IssuedAt: now, DueAt: now, TaxedLineIDs: lineIDs}, nil)
			return err
		},
	} {
		if err := finalize(); err == nil || !strings.Contains(err.Error(), "A top-up is issued when it is paid") {
			t.Errorf("%s on an unpaid top-up: %v, want the top-up refusal", name, err)
		}
	}
	h.invSvc.SetTaxRetrier(resolvingRetrier{db: h.db, store: h.store})
	if _, err := h.invSvc.RetryTax(h.ctx, h.tenantID, draft.ID); err == nil || !strings.Contains(err.Error(), "A top-up's tax is set when it is created") {
		t.Errorf("tax retry on an unpaid top-up: %v, want the top-up refusal", err)
	}
	got, err := h.store.Get(h.ctx, h.tenantID, draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != domain.InvoiceDraft || got.InvoiceNumber != "" {
		t.Errorf("top-up is %s %q, want an unnumbered draft", got.Status, got.InvoiceNumber)
	}
}

// No payment starts on a top-up whose tax is pending, which the settle would
// refuse once the money is taken: OpenForPayment and its SQL form, which the
// charge claims and the hosted session's claim use, admit an unpaid top-up
// only with its tax ok, and agree on every case.
func TestOpenForPayment_TopupNeedsItsTaxOk(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	for _, c := range []struct {
		status domain.InvoiceStatus
		reason domain.InvoiceBillingReason
		tax    domain.InvoiceTaxStatus
		want   bool
	}{
		{domain.InvoiceDraft, domain.BillingReasonTopup, domain.InvoiceTaxOK, true},
		{domain.InvoiceDraft, domain.BillingReasonTopup, domain.InvoiceTaxPending, false},
		{domain.InvoiceFinalized, domain.BillingReasonManual, domain.InvoiceTaxOK, true},
		{domain.InvoiceDraft, domain.BillingReasonManual, domain.InvoiceTaxOK, false},
	} {
		inv := domain.Invoice{Status: c.status, BillingReason: c.reason}
		inv.TaxStatus = c.tax
		var inSQL bool
		if err := tx.QueryRowContext(ctx, `SELECT `+domain.OpenForPaymentSQL("i")+`
			FROM (VALUES ($1::text, $2::text, $3::text)) AS i (status, billing_reason, tax_status)`,
			c.status, c.reason, c.tax).Scan(&inSQL); err != nil {
			t.Fatal(err)
		}
		if inv.OpenForPayment() != c.want || inSQL != c.want {
			t.Errorf("%s %s tax %s: OpenForPayment %t, SQL %t, want %t", c.status, c.reason, c.tax, inv.OpenForPayment(), inSQL, c.want)
		}
	}
}

// Money received another way for a top-up is one call: the payment issues it,
// numbers it, marks it paid out of band and grants its credit.
func TestTopup_RecordPayment_IssuesPaysAndGrantsInOneCall(t *testing.T) {
	h := newTopupHarness(t, "Topup Record Payment")
	draft := h.topup(t)

	paid, err := h.invSvc.RecordOfflinePayment(h.ctx, h.tenantID, draft.ID, "Wire 42")
	if err != nil {
		t.Fatalf("record payment: %v", err)
	}
	if paid.Status != domain.InvoicePaid || paid.InvoiceNumber == "" || !paid.PaidOutOfBand || paid.AmountPaidCents != 9000 {
		t.Fatalf("after recording: %s %q out-of-band=%t paid %d, want paid, numbered, out of band, 9000",
			paid.Status, paid.InvoiceNumber, paid.PaidOutOfBand, paid.AmountPaidCents)
	}
	if paid.IssuedAt == nil || paid.PaidAt == nil || !paid.IssuedAt.Equal(*paid.PaidAt) || paid.DueAt != nil {
		t.Errorf("issued_at %v paid_at %v due_at %v, want issued at the payment and no due date", paid.IssuedAt, paid.PaidAt, paid.DueAt)
	}
	tx, err := h.db.BeginTx(h.ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	var grants int
	var granted int64
	if err := tx.QueryRowContext(h.ctx, `SELECT count(*), COALESCE(SUM(amount_cents), 0) FROM customer_credit_ledger
		WHERE source_invoice_id = $1 AND grant_kind = 'commit'`, draft.ID).Scan(&grants, &granted); err != nil {
		t.Fatal(err)
	}
	if grants != 1 || granted != 10000 {
		t.Errorf("commit grants %d of %d cents, want one of 10000", grants, granted)
	}
}

// A top-up's settle takes the customer's credit lock before the tenant's
// number row, the order a commit refund and a cancel keep (customer lock,
// then a number). While the settle waits for a customer lock another
// transaction holds, the number row must stay free: with the number taken
// first, an invoice create for the tenant would wait behind the settle, and
// a refund holding the customer lock and asking for a number would deadlock
// with it.
func TestTopup_SettleTakesTheCustomerLockBeforeTheNumber(t *testing.T) {
	h := newTopupHarness(t, "Topup Lock Order")
	draft := h.topup(t)

	holder, err := h.db.BeginTx(h.ctx, postgres.TxTenant, h.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(holder)
	if err := h.creditSvc.LockCustomerCreditTx(h.ctx, holder, h.tenantID, h.custID); err != nil {
		t.Fatalf("hold the customer's credit lock: %v", err)
	}

	settled := make(chan error, 1)
	go func() {
		_, err := h.invSvc.RecordOfflinePayment(h.ctx, h.tenantID, draft.ID, "Wire 7")
		settled <- err
	}()
	testutil.WaitForLockWaiter(t, h.ctx, testutil.AdminPool(t), "pg_advisory_xact_lock")

	// With the settle waiting, an ordinary invoice for the tenant takes the
	// next number at once.
	createCtx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	defer cancel()
	if _, err := h.create(t, createCtx, invoice.AddLineItemInput{Description: "Setup", Quantity: 1, UnitAmountCents: 1000}); err != nil {
		t.Fatalf("an invoice created while the settle waits for the customer lock: %v (the settle holds the number row)", err)
	}

	if err := holder.Commit(); err != nil {
		t.Fatalf("release the customer lock: %v", err)
	}
	select {
	case err := <-settled:
		if err != nil {
			t.Fatalf("settle after the lock was released: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the settle did not finish after the customer lock was released")
	}
}
