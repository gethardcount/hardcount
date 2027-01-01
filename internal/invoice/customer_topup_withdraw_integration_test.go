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
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
	"github.com/gethardcount/hardcount/internal/webhook"
)

type stripeConnected struct{}

func (stripeConnected) KeyStateFor(context.Context, string, bool) (domain.StripeKeyState, error) {
	return domain.StripeKeyConnected, nil
}

// startCustomerTopup makes a top-up as the customer's purchase from their
// cost link does, made ago before now.
func (h *commitHarness) startCustomerTopup(t *testing.T, ctx context.Context, ago time.Duration) domain.Invoice {
	t.Helper()
	bypassExec(t, h.db, `INSERT INTO tenant_settings (tenant_id, customer_topup_min_cents) VALUES ($1, 500)
		ON CONFLICT (tenant_id) DO UPDATE SET customer_topup_min_cents = 500`, h.tenantID)
	h.invSvc.SetStripeReadiness(stripeConnected{})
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
	h.recordSession(t, id, "open", 50*time.Minute)
}

// recordSession records a hosted Checkout session on the invoice in status,
// expiring expiresIn from now (negative: in the past).
func (h *commitHarness) recordSession(t *testing.T, id, status string, expiresIn time.Duration) {
	t.Helper()
	bypassExec(t, h.db, `INSERT INTO checkout_sessions (id, tenant_id, invoice_id, livemode, stripe_session_id, amount_cents, currency, status, expires_at)
		VALUES ($1, $2, $3, false, 'cs_' || $1, 2000, 'USD', $4, now() + make_interval(secs => $5))`,
		postgres.NewID("hc_cks"), h.tenantID, id, status, expiresIn.Seconds())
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
// 2 hours, with invoice.voided. It leaves every top-up a payment may be under
// way on, the seller's, and the other mode's.
func TestWithdrawAbandonedTopups_OnlyTheCustomersUnpaidAfterTwoHours(t *testing.T) {
	h, ctx := newCommitHarness(t, "Withdraw Abandoned")
	h.invStore.SetOutboxEnqueuer(webhook.NewOutboxStore(h.db))
	abandoned := h.startCustomerTopup(t, ctx, 3*time.Hour)
	young := h.startCustomerTopup(t, ctx, time.Hour)
	paying := h.startCustomerTopup(t, ctx, 3*time.Hour)
	h.openPaymentPage(t, paying.ID)
	// Paid on its page a day and more ago; the payment is not recorded yet.
	paidNotRecorded := h.startCustomerTopup(t, ctx, 30*time.Hour)
	h.recordSession(t, paidNotRecorded.ID, "completed", -25*time.Hour)
	charging := h.startCustomerTopup(t, ctx, 3*time.Hour)
	bypassExec(t, h.db, `UPDATE invoices SET payment_status = 'unknown' WHERE id = $1`, charging.ID)
	held := h.startCustomerTopup(t, ctx, 3*time.Hour)
	bypassExec(t, h.db, `UPDATE invoices SET auto_charge_claimed_until = now() + interval '5 minutes' WHERE id = $1`, held.ID)
	live := h.startCustomerTopup(t, ctx, 3*time.Hour)
	bypassExec(t, h.db, `UPDATE invoices SET livemode = true WHERE id = $1`, live.ID)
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
		{"paid on its page, not recorded", paidNotRecorded.ID, domain.InvoiceDraft},
		{"a charge's result not known", charging.ID, domain.InvoiceDraft},
		{"a charge held", held.ID, domain.InvoiceDraft},
		{"the seller's", sellers.ID, domain.InvoiceDraft},
	} {
		if got := h.status(t, ctx, c.id); got != c.want {
			t.Errorf("%s: status %s, want %s", c.name, got, c.want)
		}
	}
	if got := h.status(t, postgres.WithLivemode(ctx, true), live.ID); got != domain.InvoiceDraft {
		t.Errorf("the other mode's: status %s, want draft", got)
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
	h      *commitHarness
	t      *testing.T
	opened *int
}

func (s pageOpensAfterTheList) ListAbandonedCustomerTopups(ctx context.Context, madeBy time.Time, after walk.Key, limit int) ([]domain.Invoice, error) {
	listed, err := s.PostgresStore.ListAbandonedCustomerTopups(ctx, madeBy, after, limit)
	for _, inv := range listed {
		s.h.openPaymentPage(s.t, inv.ID)
		*s.opened++
	}
	return listed, err
}

// A payment page opened after the sweep listed the top-up keeps it: the
// check runs again on the locked row (playbook item 7).
func TestWithdrawAbandonedTopups_PageOpenedAfterTheListKeepsIt(t *testing.T) {
	h, ctx := newCommitHarness(t, "Withdraw Race")
	inv := h.startCustomerTopup(t, ctx, 3*time.Hour)

	opened := 0
	svc := testparts.Fill(invoice.NewService(pageOpensAfterTheList{PostgresStore: h.invStore, h: h, t: t, opened: &opened}, nil, tenant.NewSettingsStore(h.db)))
	n, errs := svc.WithdrawAbandonedTopups(ctx, 50)
	if opened != 1 || n != 0 || len(errs) != 0 {
		t.Fatalf("opened %d pages, withdrew %d, errors %v; want 1, 0 and none", opened, n, errs)
	}
	if got := h.status(t, ctx, inv.ID); got != domain.InvoiceDraft {
		t.Errorf("status %s, want draft: the customer may be paying", got)
	}
}
