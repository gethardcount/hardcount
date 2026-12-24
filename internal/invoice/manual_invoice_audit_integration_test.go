package invoice_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// POST /v1/invoices writes its audit row on the transaction that inserts the
// invoice, so the two commit or roll back together (ADR-090).

// oneLine is the line of a new invoice in a test about something else.
var oneLine = []invoice.LineItemInput{{Description: "Setup fee", Quantity: 1, UnitAmountCents: 5000}}

var errEmitBoom = errors.New("injected audit emission failure")

// failingEmitter satisfies invoice.AuditLogger and fails every in-tx emission.
// Log (the legacy own-tx writer) is a no-op: only LogInTx is under test.
type failingEmitter struct{ calls int }

func (f *failingEmitter) Log(context.Context, string, string, string, string, string, map[string]any) error {
	return nil
}

func (f *failingEmitter) LogInTx(context.Context, *sql.Tx, audit.Entry) error {
	f.calls++
	return errEmitBoom
}

// fixedNumberer is the tenant's settings for these tests: a deterministic
// invoice number, so a rolled-back create can be proven absent by number
// lookup, and a tenant on Net 30, in UTC, in USD, with prices before tax.
type fixedNumberer struct{ number string }

func (n *fixedNumberer) Get(context.Context, string) (domain.TenantSettings, error) {
	return domain.TenantSettings{NetPaymentTerms: 30, DefaultCurrency: "USD"}, nil
}

func (n *fixedNumberer) NextInvoiceNumberTx(context.Context, *sql.Tx, string) (string, error) {
	return n.number, nil
}

func newAuditedInvoiceService(t *testing.T, db *postgres.DB, logger invoice.AuditLogger, number string) *invoice.Service {
	t.Helper()
	svc := testparts.Fill(invoice.NewService(invoice.NewPostgresStore(db), nil, &fixedNumberer{number: number}))
	svc.SetAuditLogger(logger)
	return svc
}

func seedAuditCustomer(t *testing.T, db *postgres.DB, tenantID, suffix string) domain.Customer {
	t.Helper()
	cust, err := customer.NewPostgresStore(db).Create(postgres.WithLivemode(context.Background(), false), tenantID, domain.Customer{
		ExternalID:  "cus_manual_audit_" + suffix,
		DisplayName: "Manual Invoice Audit " + suffix,
	})
	if err != nil {
		t.Fatalf("seed customer: %v", err)
	}
	return cust
}

// invoiceAuditRows returns every audit row the tenant has for resource_type
// "invoice". A fresh tenant per leg makes "exactly one row" / "no rows" exact.
func invoiceAuditRows(t *testing.T, logger *audit.Logger, ctx context.Context, tenantID string) []domain.AuditEntry {
	t.Helper()
	rows, _, err := logger.Query(ctx, tenantID, audit.QueryFilter{ResourceType: "invoice"})
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	return rows
}

// wantNum compares a JSONB-round-tripped metadata number (float64) to an int64.
func wantNum(t *testing.T, meta map[string]any, key string, want int64) {
	t.Helper()
	got, ok := meta[key].(float64)
	if !ok {
		t.Errorf("metadata[%q]: got %#v (%T), want a number", key, meta[key], meta[key])
		return
	}
	if int64(got) != want {
		t.Errorf("metadata[%q]: got %d, want %d", key, int64(got), want)
	}
}

func TestInvoiceCreate_AuditsAndSharesFate(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	logger := audit.NewLogger(db)
	store := invoice.NewPostgresStore(db)

	t.Run("create-with-line-items commits one create row carrying the line count", func(t *testing.T) {
		tenantID := testutil.CreateTestTenant(t, db, "Invoice Create Lines OK")
		cust := seedAuditCustomer(t, db, tenantID, "lines_ok")
		svc := newAuditedInvoiceService(t, db, logger, "INV-LINES-OK")

		inv, err := svc.Create(ctx, tenantID, invoice.CreateInput{
			CustomerID: cust.ID,
			Currency:   "USD",
			LineItems: []invoice.LineItemInput{
				{Description: "Setup fee", Quantity: 1, UnitAmountCents: 5000},
				{Description: "Support", Quantity: 2, UnitAmountCents: 2500},
			},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if inv.TotalAmountCents != 10000 {
			t.Fatalf("invoice total: got %d, want 10000", inv.TotalAmountCents)
		}

		rows := invoiceAuditRows(t, logger, ctx, tenantID)
		if len(rows) != 1 {
			t.Fatalf("want exactly one audit row for the create-with-lines path; got %d: %+v", len(rows), rows)
		}
		row := rows[0]
		if row.Action != domain.AuditActionCreate {
			t.Errorf("action: got %q, want %q", row.Action, domain.AuditActionCreate)
		}
		if row.ResourceID != inv.ID || row.ResourceLabel != inv.InvoiceNumber {
			t.Errorf("resource: got (%q,%q), want (%q,%q)", row.ResourceID, row.ResourceLabel, inv.ID, inv.InvoiceNumber)
		}
		wantNum(t, row.Metadata, "total_amount_cents", 10000)
		wantNum(t, row.Metadata, "line_item_count", 2)
	})

	t.Run("emit failure rolls the create-with-line-items back", func(t *testing.T) {
		tenantID := testutil.CreateTestTenant(t, db, "Invoice Create Lines Fail")
		cust := seedAuditCustomer(t, db, tenantID, "lines_fail")
		emitter := &failingEmitter{}
		svc := newAuditedInvoiceService(t, db, emitter, "INV-LINES-FAIL")

		_, err := svc.Create(ctx, tenantID, invoice.CreateInput{
			CustomerID: cust.ID,
			Currency:   "USD",
			LineItems: []invoice.LineItemInput{
				{Description: "Setup fee", Quantity: 1, UnitAmountCents: 5000},
			},
		})
		if !errors.Is(err, errEmitBoom) {
			t.Fatalf("want the injected emission error surfaced (shared fate); got %v", err)
		}
		if emitter.calls != 1 {
			t.Fatalf("emitter ran %d times, want exactly 1", emitter.calls)
		}

		if _, total, err := store.List(ctx, invoice.ListFilter{TenantID: tenantID}); err != nil || total != 0 {
			t.Fatalf("the composed invoice (header + lines) must roll back with its failed audit emission; tenant has %d invoices (err = %v), want 0", total, err)
		}
		if rows := invoiceAuditRows(t, logger, ctx, tenantID); len(rows) != 0 {
			t.Errorf("audit row leaked from a rolled-back create: %+v", rows)
		}
	})
}
