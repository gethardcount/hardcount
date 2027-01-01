package creditnote_test

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// errInjectedEmit is the fault injected into the in-tx emission hooks — the
// shared-fate direction (ADR-090): if the audit row cannot be written, the
// money-document mutation it evidences must not commit.
var errInjectedEmit = errors.New("injected audit emission failure")

// seedRefundableCN creates a customer + paid invoice + issued credit note
// carrying stripeRefundID with refund_status = `status`. Column sets mirror
// issue_atomicity_integration_test.go; the refund id is stamped through the
// store's own UpdateRefundStatusAudited (the create does not set it).
func seedRefundableCN(t *testing.T, db *postgres.DB, tenantID, suffix, stripeRefundID string, status domain.RefundStatus) domain.CreditNote {
	t.Helper()
	return seedRefundableCNIn(t, db, postgres.WithLivemode(context.Background(), false), tenantID, suffix, stripeRefundID, status)
}

// seedRefundableCNIn is seedRefundableCN in the mode ctx carries.
func seedRefundableCNIn(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, suffix, stripeRefundID string, status domain.RefundStatus) domain.CreditNote {
	t.Helper()

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_refundaudit_" + suffix, DisplayName: "Refund Audit " + suffix,
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	now := time.Now().UTC()
	issued := now
	inv, err := testutil.CreateInvoice(ctx, invoice.NewPostgresStore(db), tenantID, domain.Invoice{
		CustomerID:         cust.ID,
		InvoiceNumber:      "INV-REFUNDAUDIT-" + suffix,
		Status:             domain.InvoicePaid,
		PaymentStatus:      domain.PaymentSucceeded,
		Currency:           "USD",
		SubtotalCents:      10000,
		TotalAmountCents:   10000,
		AmountDueCents:     0,
		AmountPaidCents:    10000,
		BillingPeriodStart: now.Add(-30 * 24 * time.Hour),
		BillingPeriodEnd:   now,
		IssuedAt:           &issued,
	}, nil)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}

	store := creditnote.NewPostgresStore(db)
	cn := creditnote.CreateForTest(ctx, t, store, tenantID, domain.CreditNote{
		InvoiceID:         inv.ID,
		CustomerID:        cust.ID,
		CreditNoteNumber:  "CN-REFUNDAUDIT-" + suffix,
		Status:            domain.CreditNoteIssued,
		Reason:            "fraudulent",
		SubtotalCents:     5000,
		TotalCents:        5000,
		RefundAmountCents: 5000,
		Currency:          "USD",
		RefundStatus:      domain.RefundNone,
	})
	// Stamp the Stripe refund id + starting refund status the webhook keys on.
	if err := store.UpdateRefundStatusAudited(ctx, tenantID, cn.ID, creditnote.RefundStatusWrite{Status: status, StripeRefundID: stripeRefundID}, nil); err != nil {
		t.Fatalf("stamp refund id/status: %v", err)
	}
	got, err := store.Get(ctx, tenantID, cn.ID)
	if err != nil {
		t.Fatalf("re-read seeded credit note: %v", err)
	}
	return got
}

func cnAuditRows(ctx context.Context, t *testing.T, logger *audit.Logger, tenantID, cnID string) []domain.AuditEntry {
	t.Helper()
	rows, _, err := logger.Query(ctx, tenantID, audit.QueryFilter{
		ResourceType: "credit_note", ResourceID: cnID,
	})
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	return rows
}

// countingAudit counts the audit rows it is asked to write and answers each
// with err.
type countingAudit struct {
	err   error
	calls int
}

func (a *countingAudit) LogInTx(context.Context, *sql.Tx, audit.Entry) error {
	a.calls++
	return a.err
}

// TestApplyRefundWebhook_SharedFate pins a refund webhook's status write and
// its audit row (ADR-090) on the real store: the row is written only when the
// status moved, so a redelivery or a late event writes none, and when the row
// cannot be written the status does not move either. A refund no note holds
// is TestApplyRefundWebhook_NoNoteBindsOneReadAndWritesNothing's.
func TestApplyRefundWebhook_SharedFate(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "CN Refund Webhook Audit")

	store := creditnote.NewPostgresStore(db)
	logger := audit.NewLogger(db)
	newSvc := func(a creditnote.AuditTxLogger) *creditnote.Service {
		svc := testparts.Fill(creditnote.NewService(store, invoice.NewPostgresStore(db), nil, nil))
		svc.SetAuditLogger(a)
		return svc
	}
	svc := newSvc(logger)
	status := func(t *testing.T, cn domain.CreditNote) domain.RefundStatus {
		t.Helper()
		got, err := store.Get(ctx, tenantID, cn.ID)
		if err != nil {
			t.Fatalf("get credit note: %v", err)
		}
		return got.RefundStatus
	}

	t.Run("pending to succeeded writes one audit row and commits the move", func(t *testing.T) {
		cn := seedRefundableCN(t, db, tenantID, "ok", "re_audit_ok", domain.RefundPending)
		if err := svc.ApplyRefundWebhook(ctx, tenantID, "re_audit_ok", domain.RefundSucceeded, ""); err != nil {
			t.Fatalf("ApplyRefundWebhook: %v", err)
		}
		if got := status(t, cn); got != domain.RefundSucceeded {
			t.Fatalf("refund_status: got %q, want succeeded", got)
		}
		rows := cnAuditRows(ctx, t, logger, tenantID, cn.ID)
		if len(rows) != 1 {
			t.Fatalf("want exactly one audit row for the move; got %+v", rows)
		}
		want := map[string]any{
			"action": "refund_status_changed", "refund_status": "succeeded", "stripe_refund_id": "re_audit_ok",
			"invoice_id": cn.InvoiceID, "customer_id": cn.CustomerID,
		}
		if rows[0].Action != domain.AuditActionUpdate || !reflect.DeepEqual(rows[0].Metadata, want) {
			t.Errorf("audit row %q %v, want %q %v", rows[0].Action, rows[0].Metadata, domain.AuditActionUpdate, want)
		}
	})

	// failed wins over pending and over succeeded (a bank can reject a refund
	// it accepted), and nothing an event says moves it back: a refund the
	// customer never received must not read as paid.
	t.Run("failed wins and is final", func(t *testing.T) {
		for _, from := range []domain.RefundStatus{domain.RefundPending, domain.RefundSucceeded} {
			refundID := "re_audit_final_" + string(from)
			cn := seedRefundableCN(t, db, tenantID, "final-"+string(from), refundID, from)
			if err := svc.ApplyRefundWebhook(ctx, tenantID, refundID, domain.RefundFailed, "lost_or_stolen_card"); err != nil {
				t.Fatalf("from %s, failed: %v", from, err)
			}
			for _, late := range []domain.RefundStatus{domain.RefundSucceeded, domain.RefundPending} {
				if err := svc.ApplyRefundWebhook(ctx, tenantID, refundID, late, ""); err != nil {
					t.Fatalf("from %s, a late %s: %v", from, late, err)
				}
			}
			if got := status(t, cn); got != domain.RefundFailed {
				t.Errorf("from %s: refund_status %q after failed and two late events, want failed", from, got)
			}
			rows := cnAuditRows(ctx, t, logger, tenantID, cn.ID)
			if len(rows) != 1 || rows[0].Metadata["refund_status"] != "failed" || rows[0].Metadata["provider_failure_reason"] != "lost_or_stolen_card" {
				t.Errorf("from %s: audit rows %+v, want the one for failed, with its reason", from, rows)
			}
		}
	})

	t.Run("an audit row that cannot be written rolls the move back", func(t *testing.T) {
		cn := seedRefundableCN(t, db, tenantID, "fail", "re_audit_fail", domain.RefundPending)
		failing := &countingAudit{err: errInjectedEmit}
		err := newSvc(failing).ApplyRefundWebhook(ctx, tenantID, "re_audit_fail", domain.RefundSucceeded, "")
		if !errors.Is(err, errInjectedEmit) || failing.calls != 1 {
			t.Fatalf("err %v after %d audit tries; want the injected error after one", err, failing.calls)
		}
		if got := status(t, cn); got != domain.RefundPending {
			t.Fatalf("refund_status: got %q, want pending: the move must roll back with its audit row", got)
		}
	})

	t.Run("an event that moves nothing writes no audit row", func(t *testing.T) {
		counter := &countingAudit{}
		quiet := newSvc(counter)
		for _, tc := range []struct {
			name     string
			from, to domain.RefundStatus
		}{
			{"same-value redelivery", domain.RefundPending, domain.RefundPending},
			{"late pending over succeeded", domain.RefundSucceeded, domain.RefundPending},
		} {
			slug := strings.ReplaceAll(tc.name, " ", "-")
			cn := seedRefundableCN(t, db, tenantID, slug, "re_audit_"+slug, tc.from)
			if err := quiet.ApplyRefundWebhook(ctx, tenantID, "re_audit_"+slug, tc.to, ""); err != nil {
				t.Fatalf("%s: %v, want nil", tc.name, err)
			}
			if got := status(t, cn); got != tc.from {
				t.Errorf("%s: refund_status %q, want %q", tc.name, got, tc.from)
			}
			if counter.calls != 0 {
				t.Errorf("%s: %d audit rows asked for, want none", tc.name, counter.calls)
			}
		}
	})
}
