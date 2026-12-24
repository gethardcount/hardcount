package invoice_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// Collect on an invoice that credit left open with nothing due: finalized,
// payment pending or failed, amount due 0. A credit-covered settle that failed
// after its credit was applied leaves this state, a deadlock that answered 409
// concurrent_change included (ADR-136). Collect sent again settles it with no
// charge claim. The store's settle re-reads the invoice under its row lock,
// and reads no charge hold: no charge takes money for an invoice with nothing
// due.
//
// The invoice store and the webhook outbox are real Postgres. Collect has no
// charger and no payment setup here, so a settle that reached for a card would
// panic.

// leaveOpenAtZero puts the invoice where a failed credit-covered settle leaves
// it: its 5000c covered by credit, nothing due, still finalized and unpaid.
func leaveOpenAtZero(t *testing.T, db *postgres.DB, invoiceID string) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.Exec(`UPDATE invoices SET amount_due_cents = 0, credits_applied_cents = 5000 WHERE id = $1`, invoiceID); err != nil {
		t.Fatalf("leave the invoice open with nothing due: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

type openAtZeroRig struct {
	t        *testing.T
	db       *postgres.DB
	ctx      context.Context
	tenantID string
	inv      domain.Invoice
	h        *invoice.Handler
	audit    *auditActions
}

// newOpenAtZeroRig seeds a finalized 5000c invoice with the payment status
// given, left open with nothing due, behind a Collect with no card.
func newOpenAtZeroRig(t *testing.T, db *postgres.DB, name string, paymentStatus domain.InvoicePaymentStatus, store invoice.Store) *openAtZeroRig {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	inv := seedInvoice(t, db, ctx, tenantID, domain.Invoice{
		InvoiceNumber: "INV-" + strings.ReplaceAll(name, " ", "-"), Status: domain.InvoiceFinalized, PaymentStatus: paymentStatus,
		SubtotalCents: 5000, TotalAmountCents: 5000, AmountDueCents: 5000,
	})
	leaveOpenAtZero(t, db, inv.ID)
	if store == nil {
		pg := invoice.NewPostgresStore(db)
		pg.SetOutboxEnqueuer(webhook.NewOutboxStore(db))
		store = pg
	}
	h := testparts.Fill(invoice.NewHandler(testparts.Fill(invoice.NewService(store, nil, tenant.NewSettingsStore(db))), nil, nil, invoice.HandlerDeps{}))
	aud := &auditActions{}
	h.SetAuditLogger(aud)
	return &openAtZeroRig{t: t, db: db, ctx: ctx, tenantID: tenantID, inv: inv, h: h, audit: aud}
}

func (r *openAtZeroRig) invoice() domain.Invoice {
	r.t.Helper()
	got, err := invoice.NewPostgresStore(r.db).Get(r.ctx, r.tenantID, r.inv.ID)
	if err != nil {
		r.t.Fatalf("get invoice: %v", err)
	}
	return got
}

func (r *openAtZeroRig) paidEvents() int {
	r.t.Helper()
	return len(queuedEvents(r.t, r.db, r.tenantID, domain.EventInvoicePaid, r.inv.ID))
}

// Collect settles the invoice with no card, once, and writes one audit row.
// Sent again, it answers that the invoice is already paid and writes nothing
// more.
func TestCollect_OpenAtZero_SettlesWithNoCharge(t *testing.T) {
	db := testutil.SetupTestDB(t)
	for _, ps := range []domain.InvoicePaymentStatus{domain.PaymentPending, domain.PaymentFailed} {
		t.Run(string(ps), func(t *testing.T) {
			r := newOpenAtZeroRig(t, db, "Collect Open At Zero "+string(ps), ps, nil)

			rr := postCollect(t, r.h, r.tenantID, r.inv.ID)
			if rr.Code != http.StatusOK {
				t.Fatalf("collect: %d %s, want 200", rr.Code, rr.Body.String())
			}
			got := r.invoice()
			if got.Status != domain.InvoicePaid || got.PaymentStatus != domain.PaymentSucceeded ||
				got.AmountPaidCents != 0 || got.CreditsAppliedCents != 5000 {
				t.Fatalf("after collect: %s/%s, %dc paid, %dc credit applied; want paid/succeeded, 0c paid, 5000c credit applied",
					got.Status, got.PaymentStatus, got.AmountPaidCents, got.CreditsAppliedCents)
			}
			if n := r.paidEvents(); n != 1 {
				t.Fatalf("%d invoice.paid rows, want 1", n)
			}

			rr = postCollect(t, r.h, r.tenantID, r.inv.ID)
			if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "invoice_already_paid") {
				t.Fatalf("collect again: %d %s, want 409 invoice_already_paid", rr.Code, rr.Body.String())
			}
			if n := r.paidEvents(); n != 1 || len(r.audit.actions) != 1 {
				t.Fatalf("%d invoice.paid rows and audit rows %v after collect again, want 1 and one", n, r.audit.actions)
			}
		})
	}
}

// A charge hold, live or ended, does not stop the settle: no charge takes
// money for an invoice with nothing due (SettleZeroDue says why). Collect
// settles it at once, and the paid write clears the hold.
func TestCollect_OpenAtZero_ChargeHold_Settles(t *testing.T) {
	db := testutil.SetupTestDB(t)
	for _, tc := range []struct {
		name string
		ago  time.Duration
	}{
		{"live", -5 * time.Minute},
		{"ended", 11 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOpenAtZeroRig(t, db, "Collect Open At Zero Hold "+tc.name, domain.PaymentPending, nil)
			setHoldAgo(t, db, r.inv.ID, tc.ago)

			rr := postCollect(t, r.h, r.tenantID, r.inv.ID)
			if rr.Code != http.StatusOK {
				t.Fatalf("collect: %d %s, want 200", rr.Code, rr.Body.String())
			}
			if got := r.invoice(); got.Status != domain.InvoicePaid {
				t.Fatalf("after collect: %s, want paid", got.Status)
			}
			if holdIsSet(t, db, r.inv.ID) {
				t.Fatal("the paid invoice keeps its charge hold")
			}
		})
	}
}

// settledByAnother is the real store, except that another writer (a second
// Collect, say) settles the invoice between Collect's read and its settle.
type settledByAnother struct {
	*invoice.PostgresStore
}

func (s settledByAnother) SettleZeroDue(ctx context.Context, tenantID, id string, paidAt time.Time) (domain.Invoice, error) {
	if _, err := s.PostgresStore.SettleZeroDue(ctx, tenantID, id, paidAt); err != nil {
		return domain.Invoice{}, err
	}
	return s.PostgresStore.SettleZeroDue(ctx, tenantID, id, paidAt)
}

// When another writer settles the invoice first, Collect's settle finds it
// paid. Collect answers that it is already paid and writes no audit row: the
// writer that settled it owns the effects.
func TestCollect_OpenAtZero_SettledByAnother_AnswersAlreadyPaid(t *testing.T) {
	db := testutil.SetupTestDB(t)
	pg := invoice.NewPostgresStore(db)
	pg.SetOutboxEnqueuer(webhook.NewOutboxStore(db))
	r := newOpenAtZeroRig(t, db, "Collect Open At Zero Race", domain.PaymentPending, settledByAnother{PostgresStore: pg})

	rr := postCollect(t, r.h, r.tenantID, r.inv.ID)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "invoice_already_paid") {
		t.Fatalf("collect: %d %s, want 409 invoice_already_paid", rr.Code, rr.Body.String())
	}
	if got := r.invoice(); got.Status != domain.InvoicePaid {
		t.Fatalf("after collect: %s, want paid", got.Status)
	}
	if n := r.paidEvents(); n != 1 || len(r.audit.actions) != 0 {
		t.Fatalf("%d invoice.paid rows, audit rows %v; want 1, none", n, r.audit.actions)
	}
}
