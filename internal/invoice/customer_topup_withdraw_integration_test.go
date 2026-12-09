package invoice_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/walk"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/webhook"
)

type stripeConnected struct{}

func (stripeConnected) HasFor(context.Context, string, bool) (bool, error) { return true, nil }

// startCustomerTopup makes a top-up as the customer's purchase from their
// cost link does, made ago before now.
func (h *commitHarness) startCustomerTopup(t *testing.T, ctx context.Context, ago time.Duration) domain.Invoice {
	t.Helper()
	bypassExec(t, h.db, `INSERT INTO tenant_settings (tenant_id, customer_topup_min_cents) VALUES ($1, 500)
		ON CONFLICT (tenant_id) DO UPDATE SET customer_topup_min_cents = 500`, h.tenantID)
	h.invSvc.SetStripeChecker(stripeConnected{})
	inv, err := h.invSvc.StartCustomerTopup(ctx, h.tenantID, h.custID, 2000)
	if err != nil {
		t.Fatalf("start customer top-up: %v", err)
	}
	h.age(t, inv.ID, ago)
	return inv
}

func (h *commitHarness) age(t *testing.T, id string, ago time.Duration) {
	t.Helper()
	bypassExec(t, h.db, `UPDATE invoices SET created_at = now() - make_interval(secs => $2) WHERE id = $1`, id, ago.Seconds())
}

func (h *commitHarness) openPaymentPage(t *testing.T, id string) {
	t.Helper()
	bypassExec(t, h.db, `INSERT INTO checkout_sessions (id, tenant_id, invoice_id, livemode, stripe_session_id, amount_cents, currency, status, expires_at)
		VALUES ($1, $2, $3, false, 'cs_' || $1, 2000, 'USD', 'open', now() + interval '50 minutes')`, postgres.NewID("hc_cks"), h.tenantID, id)
}

func (h *commitHarness) status(t *testing.T, ctx context.Context, id string) domain.InvoiceStatus {
	t.Helper()
	inv, err := h.invStore.Get(ctx, h.tenantID, id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return inv.Status
}

// The scheduler withdraws a top-up the customer started and left unpaid for
// 2 hours, with invoice.voided, and leaves every other top-up as it is.
func TestWithdrawAbandonedTopups_OnlyTheCustomersUnpaidAfterTwoHours(t *testing.T) {
	h, ctx := newCommitHarness(t, "Withdraw Abandoned")
	h.invStore.SetOutboxEnqueuer(webhook.NewOutboxStore(h.db))
	abandoned := h.startCustomerTopup(t, ctx, 3*time.Hour)
	young := h.startCustomerTopup(t, ctx, time.Hour)
	paying := h.startCustomerTopup(t, ctx, 3*time.Hour)
	h.openPaymentPage(t, paying.ID)
	sellers := h.createTopup(t, ctx, "USD", 2000, 2000)
	h.age(t, sellers.ID, 3*time.Hour)

	n, errs := h.invSvc.WithdrawAbandonedTopups(ctx, 1)
	if n != 1 || len(errs) != 0 {
		t.Fatalf("withdrew %d, errors %v; want 1 and none", n, errs)
	}
	for _, c := range []struct {
		name string
		id   string
		want domain.InvoiceStatus
	}{
		{"unpaid 3 hours", abandoned.ID, domain.InvoiceVoided},
		{"unpaid 1 hour", young.ID, domain.InvoiceDraft},
		{"its payment page open", paying.ID, domain.InvoiceDraft},
		{"the seller's", sellers.ID, domain.InvoiceDraft},
	} {
		if got := h.status(t, ctx, c.id); got != c.want {
			t.Errorf("%s: status %s, want %s", c.name, got, c.want)
		}
	}

	var started string
	tx, err := h.db.BeginTx(ctx, postgres.TxTenant, h.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if err := tx.QueryRowContext(ctx, `SELECT payload->'invoice'->>'customer_started' FROM webhook_outbox
		WHERE event_type = 'invoice.voided' AND payload->'invoice'->>'id' = $1`, abandoned.ID).Scan(&started); err != nil {
		t.Fatalf("read invoice.voided: %v", err)
	}
	if started != "true" {
		t.Errorf("invoice.voided customer_started = %q, want true", started)
	}
}

// pageOpensAfterTheList is the invoice store with a payment page opened on
// every listed top-up after the list is read: the customer clicks Pay
// between the sweep's read and its lock.
type pageOpensAfterTheList struct {
	*invoice.PostgresStore
	h *commitHarness
	t *testing.T
}

func (s pageOpensAfterTheList) ListAbandonedCustomerTopups(ctx context.Context, madeBy time.Time, after walk.Key, limit int) ([]domain.Invoice, error) {
	listed, err := s.PostgresStore.ListAbandonedCustomerTopups(ctx, madeBy, after, limit)
	for _, inv := range listed {
		s.h.openPaymentPage(s.t, inv.ID)
	}
	return listed, err
}

// A payment page opened after the sweep listed the top-up keeps it: the
// check runs again on the locked row (playbook item 7).
func TestWithdrawAbandonedTopups_PageOpenedAfterTheListKeepsIt(t *testing.T) {
	h, ctx := newCommitHarness(t, "Withdraw Race")
	inv := h.startCustomerTopup(t, ctx, 3*time.Hour)

	svc := invoice.NewService(pageOpensAfterTheList{PostgresStore: h.invStore, h: h, t: t}, nil, tenant.NewSettingsStore(h.db))
	n, errs := svc.WithdrawAbandonedTopups(ctx, 50)
	if n != 0 || len(errs) != 0 {
		t.Fatalf("withdrew %d, errors %v; want 0 and none", n, errs)
	}
	if got := h.status(t, ctx, inv.ID); got != domain.InvoiceDraft {
		t.Errorf("status %s, want draft: the customer may be paying", got)
	}
}
