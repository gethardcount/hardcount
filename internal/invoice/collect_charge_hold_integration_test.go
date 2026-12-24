package invoice_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// Collect payment and the charge hold (#976, ADR-127), on the real store
// through the real handler. Only the charge is faked.

type readyPaymentSetup struct{}

func (readyPaymentSetup) GetPaymentSetup(_ context.Context, _, customerID string) (domain.CustomerPaymentSetup, error) {
	return domain.CustomerPaymentSetup{
		CustomerID: customerID, SetupStatus: domain.PaymentSetupReady,
		StripeCustomerID: "cus_stripe_collect", StripePaymentMethodID: "pm_collect",
	}, nil
}

// creditsCoverAll stands in for the credit drain: the customer's balance
// covers the whole invoice.
type creditsCoverAll struct {
	db *postgres.DB
}

func (c creditsCoverAll) ApplyToInvoiceAt(ctx context.Context, _, _, invoiceID string, amountCents int64, _ time.Time, _ ...string) (int64, error) {
	tx, err := c.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `UPDATE invoices SET amount_due_cents = 0, credits_applied_cents = credits_applied_cents + $2 WHERE id = $1`,
		invoiceID, amountCents); err != nil {
		return 0, err
	}
	return amountCents, tx.Commit()
}

func postCollect(t *testing.T, h *invoice.Handler, tenantID, invoiceID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/"+invoiceID+"/collect", nil)
	req = req.WithContext(auth.WithTenantID(postgres.WithLivemode(req.Context(), false), tenantID))
	rr := httptest.NewRecorder()
	h.Routes().ServeHTTP(rr, req)
	return rr
}

func setHoldAgo(t *testing.T, db *postgres.DB, invoiceID string, ago time.Duration) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.Exec(`UPDATE invoices SET auto_charge_claimed_until = now() - make_interval(secs => $2) WHERE id = $1`,
		invoiceID, ago.Seconds()); err != nil {
		t.Fatalf("set hold: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func holdIsSet(t *testing.T, db *postgres.DB, invoiceID string) bool {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var set bool
	if err := tx.QueryRow(`SELECT auto_charge_claimed_until IS NOT NULL FROM invoices WHERE id = $1`, invoiceID).Scan(&set); err != nil {
		t.Fatalf("read hold: %v", err)
	}
	return set
}

// 1 (Collect). A charge holds the invoice. While its hold is live, Collect
// charges nothing and answers 409 with the words void and offline payment
// use, saying the charge is being confirmed with Stripe. Once the hold has
// ended on the pending invoice, that charge never stamped it and can confirm
// nothing: Collect takes the hold, moves the charge counter, and charges once
// under the next key.
func TestCollect_ChargeHold_LiveRefusedWith409_EndedTaken(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Collect Charge Hold")
	store := invoice.NewPostgresStore(db)
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-COLLECT-HOLD")
	if h, err := store.ClaimAutoCollect(ctx, tenantID, inv.ID); err != nil || !h.Held() {
		t.Fatalf("ClaimAutoCollect: held=%v err=%v", h.Held(), err)
	}

	charger := &collectCharger{}
	h := testparts.Fill(invoice.NewHandler(testparts.Fill(invoice.NewService(store, nil, tenant.NewSettingsStore(db))), nil, nil, invoice.HandlerDeps{Charger: charger, PaymentSetups: readyPaymentSetup{}}))
	rr := postCollect(t, h, tenantID, inv.ID)
	if charger.calls != 0 {
		t.Fatalf("Collect charged %d times while another charge held the invoice", charger.calls)
	}
	if rr.Code != http.StatusConflict {
		t.Fatalf("live hold: status %d, want 409. body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, "payment_in_flight") || !strings.Contains(body, "being confirmed with Stripe") {
		t.Errorf("body = %s, want code payment_in_flight and the 'being confirmed with Stripe' copy", body)
	}
	if !holdIsSet(t, db, inv.ID) {
		t.Error("Collect cleared another charge's live hold")
	}

	setHoldAgo(t, db, inv.ID, time.Minute)
	rr = postCollect(t, h, tenantID, inv.ID)
	if rr.Code != http.StatusOK {
		t.Fatalf("ended hold: status %d, want 200. body=%s", rr.Code, rr.Body.String())
	}
	if charger.calls != 1 {
		t.Fatalf("ended hold: Collect charged %d times, want 1", charger.calls)
	}
	if want := inv.ChargeAttemptSeq + 1; charger.lastSeq != want {
		t.Errorf("Collect charged with counter %d, want %d: the charge's key must be the next one", charger.lastSeq, want)
	}
}

// 14 (Collect). Credits cover the whole usage invoice, so Collect settles it
// with no charge — and releases its hold. Left set, it would block the
// invoice's other paths until it ended, for no reason.
func TestCollect_CreditsCoverIt_SettledAndHoldReleased(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Collect Credit Covered")
	store := invoice.NewPostgresStore(db)
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-COLLECT-CREDIT")
	markUsageInvoice(t, db, ctx, tenantID, inv.ID)

	svc := testparts.Fill(invoice.NewService(store, nil, tenant.NewSettingsStore(db)))
	svc.SetCreditApplier(creditsCoverAll{db: db})
	charger := &collectCharger{}
	h := testparts.Fill(invoice.NewHandler(svc, nil, nil, invoice.HandlerDeps{Charger: charger, PaymentSetups: readyPaymentSetup{}}))
	rr := postCollect(t, h, tenantID, inv.ID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200. body=%s", rr.Code, rr.Body.String())
	}
	if charger.calls != 0 {
		t.Fatalf("charged %d times an invoice credits covered", charger.calls)
	}
	got, err := store.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != domain.InvoicePaid {
		t.Fatalf("status %s, want paid", got.Status)
	}
	if holdIsSet(t, db, inv.ID) {
		t.Error("the charge hold is still set after a settle that sent no charge")
	}
}

// paidByAnotherAfterCredit is the credit drain covering the invoice, after
// which another writer pays it, before Collect's settle.
type paidByAnotherAfterCredit struct {
	creditsCoverAll
	store *invoice.PostgresStore
}

func (c paidByAnotherAfterCredit) ApplyToInvoiceAt(ctx context.Context, tenantID, customerID, invoiceID string, amountCents int64, at time.Time, number ...string) (int64, error) {
	n, err := c.creditsCoverAll.ApplyToInvoiceAt(ctx, tenantID, customerID, invoiceID, amountCents, at, number...)
	if err != nil {
		return 0, err
	}
	_, err = c.store.MarkPaidOffline(ctx, tenantID, invoiceID, at, nil, nil)
	return n, err
}

// auditActions records the action of each audit row written.
type auditActions struct{ actions []string }

func (a *auditActions) Log(_ context.Context, _, action, _, _, _ string, _ map[string]any) error {
	a.actions = append(a.actions, action)
	return nil
}

// Credit covers the usage invoice, and another writer pays it before
// Collect's settle. Collect answers that it is already paid and writes no
// collect audit row: the writer that paid it owns the row.
func TestCollect_CreditsCoverIt_PaidByAnother_NoAuditRow(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Collect Credit Paid By Another")
	store := invoice.NewPostgresStore(db)
	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-COLLECT-CREDIT-OTHER")
	markUsageInvoice(t, db, ctx, tenantID, inv.ID)

	svc := testparts.Fill(invoice.NewService(store, nil, tenant.NewSettingsStore(db)))
	svc.SetCreditApplier(paidByAnotherAfterCredit{creditsCoverAll: creditsCoverAll{db: db}, store: store})
	h := testparts.Fill(invoice.NewHandler(svc, nil, nil, invoice.HandlerDeps{Charger: &collectCharger{}, PaymentSetups: readyPaymentSetup{}}))
	aud := &auditActions{}
	h.SetAuditLogger(aud)

	rr := postCollect(t, h, tenantID, inv.ID)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "invoice_already_paid") {
		t.Fatalf("collect: %d %s, want 409 invoice_already_paid", rr.Code, rr.Body.String())
	}
	if len(aud.actions) != 0 {
		t.Fatalf("audit rows %v, want none", aud.actions)
	}
}
