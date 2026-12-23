package api

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
)

// An invoice records whether its prices include tax, from the settings read
// that priced its lines. These tests drive every writer of an invoice whose
// lines are priced over the real server and Postgres, under both settings,
// and read invoices.tax_inclusive.

// newTaxFlagRig is the lag rig's meter, plans and customer, at 20% manual tax
// with the tenant's prices including tax or not.
func newTaxFlagRig(t *testing.T, inclusive bool) *lagRig {
	t.Helper()
	r := newLagRigBare(t, 0)
	r.setTaxInclusive(inclusive)
	return r
}

func (r *lagRig) setTaxInclusive(inclusive bool) {
	r.t.Helper()
	if _, err := tenant.NewSettingsStore(r.db).Update(postgres.WithLivemode(context.Background(), false), r.tenantID, func(ts *domain.TenantSettings) error {
		ts.TaxProvider, ts.TaxRate, ts.TaxName, ts.TaxInclusive = "manual", 20, "VAT", inclusive
		return nil
	}); err != nil {
		r.t.Fatalf("set the tax: %v", err)
	}
}

// createSub creates the rig's subscription on plan A at `at`.
func (r *lagRig) createSub(at time.Time) {
	r.t.Helper()
	r.setPlan(at, r.planA)
}

// onlyInvoice is the subscription's one invoice with the billing reason.
func (r *lagRig) onlyInvoice(reason domain.InvoiceBillingReason) string {
	r.t.Helper()
	var found []string
	invs := r.invoices()
	for _, inv := range invs {
		if inv.reason == string(reason) {
			found = append(found, inv.id)
		}
	}
	if len(found) != 1 {
		r.logInvoices(invs)
		r.t.Fatalf("%d invoices with billing reason %s, want 1", len(found), reason)
	}
	return found[0]
}

// taxInclusiveOf reads invoices.tax_inclusive.
func (r *lagRig) taxInclusiveOf(invoiceID string) bool {
	r.t.Helper()
	tx, err := r.db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var got bool
	if err := tx.QueryRow(`SELECT tax_inclusive FROM invoices WHERE id = $1`, invoiceID).Scan(&got); err != nil {
		r.t.Fatalf("read tax_inclusive of %s: %v", invoiceID, err)
	}
	return got
}

// taxFlagWriters is every writer of an invoice whose lines are priced, one per
// billing reason. Each writes its invoice and returns its id. A usage invoice
// carries no tax, so its prices never include it: it records false under
// both settings.
var taxFlagWriters = []struct {
	name  string
	usage bool
	write func(r *lagRig) string
}{
	{"cycle close", true, func(r *lagRig) string {
		r.createSub(lagP0)
		r.ingest(lagP0.AddDate(0, 0, 5), 100)
		r.run(lagB)
		return r.onlyInvoice(domain.BillingReasonSubscriptionCycle)
	}},
	{"cancel", true, func(r *lagRig) string {
		r.createSub(lagP0)
		r.ingest(lagP0.AddDate(0, 0, 5), 100)
		r.cancelNow(lagP0.AddDate(0, 0, 10))
		return r.onlyInvoice(domain.BillingReasonSubscriptionCancel)
	}},
	{"manual invoice", false, func(r *lagRig) string {
		inv := r.must(http.MethodPost, "/v1/invoices", lagP0, map[string]any{
			"customer_id": r.custID,
			"line_items":  []map[string]any{{"description": "setup", "quantity": 1, "unit_amount_cents": 5000}},
		}, http.StatusCreated)
		return inv["id"].(string)
	}},
}

func TestInvoiceTaxInclusive_EveryWriterRecordsTheSetting(t *testing.T) {
	for _, inclusive := range []bool{false, true} {
		for _, w := range taxFlagWriters {
			t.Run(fmt.Sprintf("%s/inclusive=%v", w.name, inclusive), func(t *testing.T) {
				r := newTaxFlagRig(t, inclusive)
				id := w.write(r)
				if got, want := r.taxInclusiveOf(id), inclusive && !w.usage; got != want {
					t.Errorf("tax_inclusive = %v on the %s invoice, want %v", got, w.name, want)
				}
			})
		}
	}
}

// The flag is written once, by the invoice's insert, and nothing after it
// changes it: not finalize, even with the tenant's
// setting switched in between.
func TestInvoiceTaxInclusive_WrittenOnceAndNeverUpdated(t *testing.T) {
	t.Run("a manual invoice, finalized after the switch", func(t *testing.T) {
		r := newTaxFlagRig(t, true)
		inv := r.must(http.MethodPost, "/v1/invoices", lagP0, map[string]any{
			"customer_id": r.custID,
			"line_items":  []map[string]any{{"description": "setup", "quantity": 1, "unit_amount_cents": 5000}},
		}, http.StatusCreated)
		id := inv["id"].(string)
		r.setTaxInclusive(false)
		r.must(http.MethodPost, "/v1/invoices/"+id+"/finalize", lagP0, nil, http.StatusOK)
		if !r.taxInclusiveOf(id) {
			t.Error("finalize changed tax_inclusive")
		}
	})
}

// The invoice answers with tax_inclusive, read-only: the terms it was
// created in, under both settings.
func TestInvoiceTaxInclusive_OnTheAPI(t *testing.T) {
	for _, inclusive := range []bool{false, true} {
		t.Run(fmt.Sprintf("inclusive=%v", inclusive), func(t *testing.T) {
			r := newTaxFlagRig(t, inclusive)
			inv := r.must(http.MethodPost, "/v1/invoices", lagP0, map[string]any{
				"customer_id": r.custID,
				"line_items":  []map[string]any{{"description": "setup", "quantity": 1, "unit_amount_cents": 5000}},
			}, http.StatusCreated)
			if got := inv["tax_inclusive"]; got != inclusive {
				t.Errorf("POST answers tax_inclusive %v, want %v", got, inclusive)
			}
			if got := r.invoice(inv["id"].(string))["tax_inclusive"]; got != inclusive {
				t.Errorf("GET answers tax_inclusive %v, want %v", got, inclusive)
			}
		})
	}
}
