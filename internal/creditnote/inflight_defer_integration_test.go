package creditnote_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// An operator's draft on an invoice whose charge then went unknown and which
// was then written off on v0.12.0, where the card charge did succeed. While the charge is
// unknown Issue holds the draft (the in-flight arm of the issue hold), written
// off or not. The card settlement records the payment (uncollectible -> paid,
// ADR-113: money that already moved is recorded), and the next Issue takes the
// paid branch: the note's 4000c go to the customer's balance. The held Issue
// must not have lowered the amount due first: that would have asked the
// customer for 6000c while the card took 10000c.
//
// Mutation seam: drop the in-flight arm from issueHeld (step 1 issues the
// note on the unpaid branch while the charge is unknown).
func TestIssue_OperatorDraft_UnknownWrittenOffInvoice_CardSucceeded_CreditsTheBalance(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "CN Unknown Card Succeeded")

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_unknown_paid", DisplayName: "Unknown Paid",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	invStore := invoice.NewPostgresStore(db)
	now := time.Now().UTC()
	inv, err := invStore.CreateWithLineItems(ctx, tenantID, domain.Invoice{
		CustomerID: cust.ID, InvoiceNumber: "INV-UNKNOWN-PAID-1",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
		Currency: "USD", SubtotalCents: 10000, TotalAmountCents: 10000, AmountDueCents: 10000,
		BillingPeriodStart: now.Add(-30 * 24 * time.Hour), BillingPeriodEnd: now, IssuedAt: &now,
	}, nil)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}
	cnStore := creditnote.NewPostgresStore(db)
	credits := credit.NewService(credit.NewPostgresStore(db))
	svc := creditnote.NewService(cnStore, invStore, nil, ledgerGranter{credits})
	svc.SetNumberGenerator(tenant.NewSettingsStore(db))
	draft := operatorDraft(t, ctx, svc, tenantID, inv.ID, 4000)
	stampUnknown(t, db, inv.ID, "pi_found")
	writtenOffBefore(t, db, inv.ID)

	// 1. Written off and unknown: Issue holds the draft until the charge is
	//    answered.
	requireHeld(t, ctx, svc, invStore, tenantID, draft.ID, inv.ID, 10000)

	// 2. Stripe answers: the charge succeeded. The card settlement's write.
	paid, transitioned, err := invStore.MarkPaidCardSettlementTransition(ctx, tenantID, inv.ID, "pi_found", time.Now().UTC(), 0, nil)
	if err != nil || !transitioned {
		t.Fatalf("card settle: transitioned %v, err %v", transitioned, err)
	}
	if paid.Status != domain.InvoicePaid || paid.AmountPaidCents != 10000 {
		t.Fatalf("after the card settle: invoice %s, %dc paid; want paid, 10000c", paid.Status, paid.AmountPaidCents)
	}

	// 3. Issue takes the paid branch: 4000c to the balance.
	got, err := svc.Issue(ctx, tenantID, draft.ID)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if got.Status != domain.CreditNoteIssued || got.CreditAmountCents != 4000 {
		t.Fatalf("note %s crediting %dc, want issued crediting 4000c to the balance", got.Status, got.CreditAmountCents)
	}
	bal, err := testutil.BalanceUSD(credits.GetBalance(ctx, tenantID, cust.ID))
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal.BalanceCents != 4000 {
		t.Errorf("customer balance = %dc, want 4000c: paid 10000c, the note credits 4000c of it", bal.BalanceCents)
	}
	if after, err := invStore.Get(ctx, tenantID, inv.ID); err != nil || after.Status != domain.InvoicePaid || after.AmountPaidCents != 10000 {
		t.Errorf("invoice after the note = %+v (err %v), want paid with 10000c paid", after.Status, err)
	}
}

// An operator's draft on an invoice whose charge then went unknown on a
// PaymentIntent is held by Issue like a draft on any in-flight invoice, and a
// write-off on v0.12.0 does not change that: the write-off closes the invoice, it does
// not answer the charge. A written-off invoice is billed but unpaid (ADR-050,
// amendment 2026-10-23), so the note is issued like an unpaid invoice's: it
// lowers what the invoice asks for.
//
// The hold ends when the charge is answered. Here the unknown sweep finds the
// PaymentIntent took no payment and ends the attempt (EndAttemptWithoutPayment,
// which admits a written-off invoice). Issue then applies the note to the
// written-off invoice.
//
// v0.12.0 allowed a write-off on any unknown invoice once its charge hold had
// ended, so an upgraded database can hold this state.
//
// Mutation seams: drop the in-flight arm from issueHeld (step 1 or 2 issues
// the note), drop 'uncollectible' from EndAttemptWithoutPayment (step 3 never
// answers the charge), or hold an uncollectible invoice in issueHeld (step 4
// leaves the note a draft).
func TestIssue_OperatorDraft_UnknownWrittenOffInvoiceWaitsThenIssues(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "CN Unknown Written Off Source")

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_unknown_wo", DisplayName: "Unknown Written Off",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	invStore := invoice.NewPostgresStore(db)
	now := time.Now().UTC()
	issued := now
	inv, err := invStore.CreateWithLineItems(ctx, tenantID, domain.Invoice{
		CustomerID: cust.ID, InvoiceNumber: "INV-UNKNOWN-WO-1",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending, Currency: "USD",
		SubtotalCents: 10000, TotalAmountCents: 10000, AmountDueCents: 10000,
		BillingPeriodStart: now.Add(-30 * 24 * time.Hour), BillingPeriodEnd: now, IssuedAt: &issued,
	}, nil)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}
	cnStore := creditnote.NewPostgresStore(db)
	svc := creditnote.NewService(cnStore, invStore, nil)
	svc.SetNumberGenerator(tenant.NewSettingsStore(db))
	draft := operatorDraft(t, ctx, svc, tenantID, inv.ID, 4000)
	// The charge's stamp: unknown on pi_X, before any confirm.
	stampUnknown(t, db, inv.ID, "pi_X")

	// 1. Open, unknown on pi_X: Issue holds the draft, since the charge may
	//    yet be confirmed.
	requireHeld(t, ctx, svc, invStore, tenantID, draft.ID, inv.ID, 10000)

	// 2. Written off, still unknown: the draft still waits.
	writtenOffBefore(t, db, inv.ID)
	if after, err := invStore.Get(ctx, tenantID, inv.ID); err != nil || after.PaymentStatus != domain.PaymentUnknown || after.StripePaymentIntentID != "pi_X" {
		t.Fatalf("after the write-off: %q on %q (%v), want unknown on pi_X: the write-off does not answer the charge", after.PaymentStatus, after.StripePaymentIntentID, err)
	}
	requireHeld(t, ctx, svc, invStore, tenantID, draft.ID, inv.ID, 10000)

	// 3. The unknown sweep finds pi_X took no payment and ends the attempt.
	if status, ended, err := invStore.EndAttemptWithoutPayment(ctx, tenantID, inv.ID, "pi_X", domain.AttemptReasonNeverConfirmed); err != nil || !ended || status != domain.PaymentPending {
		t.Fatalf("end the attempt: status %q ended %v err %v, want pending, ended", status, ended, err)
	}

	// 4. Issue applies it to the written-off invoice: 4000c less to pay, still
	//    written off.
	got, err := svc.Issue(ctx, tenantID, draft.ID)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if got.Status != domain.CreditNoteIssued {
		t.Fatalf("credit note status = %s, want issued: a note on a written-off invoice lowers what it asks for", got.Status)
	}
	after, err := invStore.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("get invoice: %v", err)
	}
	if after.Status != domain.InvoiceUncollectible || after.AmountDueCents != 6000 {
		t.Fatalf("invoice after the note: %s with %dc due, want uncollectible with 6000c due", after.Status, after.AmountDueCents)
	}
}

// operatorDraft is a credit note an operator creates on the open invoice
// without issuing it: POST /v1/credit-notes with no auto_issue.
func operatorDraft(t *testing.T, ctx context.Context, svc *creditnote.Service, tenantID, invoiceID string, cents int64) domain.CreditNote {
	t.Helper()
	cn, err := svc.Create(ctx, tenantID, creditnote.CreateInput{
		InvoiceID: invoiceID, Reason: "order_change",
		Lines: []creditnote.CreditLineInput{{Description: "over-billed seat", Quantity: 1, UnitAmountCents: cents}},
	})
	if err != nil {
		t.Fatalf("operator draft: %v", err)
	}
	if cn.Status != domain.CreditNoteDraft {
		t.Fatalf("operator draft: status %s, want draft", cn.Status)
	}
	return cn
}

// requireHeld issues the draft and requires Issue to hold it: the note stays a
// draft and the invoice still asks for due.
func requireHeld(t *testing.T, ctx context.Context, svc *creditnote.Service, invStore *invoice.PostgresStore, tenantID, noteID, invoiceID string, due int64) {
	t.Helper()
	got, err := svc.Issue(ctx, tenantID, noteID)
	if err != nil {
		t.Fatalf("issue while the charge is unknown: %v", err)
	}
	if got.Status != domain.CreditNoteDraft {
		t.Fatalf("issue while the charge is unknown: note %s, want draft (held until the charge is answered)", got.Status)
	}
	inv, err := invStore.Get(ctx, tenantID, invoiceID)
	if err != nil {
		t.Fatalf("get invoice: %v", err)
	}
	if inv.AmountDueCents != due {
		t.Fatalf("amount due %dc while the note is held, want %dc", inv.AmountDueCents, due)
	}
}

// writtenOffBefore leaves the invoice as a write-off on v0.12.0 left it:
// uncollectible, out of the automatic charge's queue, its payment and tax as
// they were.
func writtenOffBefore(t *testing.T, db *postgres.DB, invoiceID string) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.Exec(`UPDATE invoices SET status = 'uncollectible', uncollectible_at = now(),
		auto_charge_pending = FALSE WHERE id = $1`, invoiceID); err != nil {
		t.Fatalf("write off as v0.12.0 did: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// stampUnknown leaves the invoice unknown on pi, as a charge's stamp before
// its confirm does (StampPendingConfirm, which needs a live charge hold), so
// the row is written directly.
func stampUnknown(t *testing.T, db *postgres.DB, invoiceID, pi string) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.Exec(`UPDATE invoices SET payment_status = 'unknown', stripe_payment_intent_id = $2,
		charge_attempt_seq = charge_attempt_seq + 1 WHERE id = $1`, invoiceID, pi); err != nil {
		t.Fatalf("stamp unknown on %s: %v", pi, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}
