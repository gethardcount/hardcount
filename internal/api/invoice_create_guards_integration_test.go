package api

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Operator invoice writes through the real router and database: what a
// new invoice takes, and that a refused create does not use up an invoice
// number.

type invoiceGuardEnv struct {
	ts  *httptest.Server
	key string
}

func newInvoiceGuardEnv(t *testing.T, name string) invoiceGuardEnv {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	t.Cleanup(ts.Close)
	tenantID := testutil.CreateTestTenant(t, db, name)
	return invoiceGuardEnv{ts: ts, key: createAPIKeyWithMode(t, db, tenantID, false)}
}

func (e invoiceGuardEnv) call(t *testing.T, method, path string, body any) flowResp {
	t.Helper()
	return flowDo(t, e.ts, method, path, flowReq{bearer: e.key, body: body})
}

func (e invoiceGuardEnv) customer(t *testing.T, ext string) string {
	t.Helper()
	return flowStr(e.call(t, "POST", "/v1/customers", map[string]any{
		"external_id": ext, "display_name": ext, "email": ext + "@guards.test",
	}).want(t, 201, "create customer "+ext).body, "id")
}

// addOnInvoice creates a valid one-off invoice and returns its number.
func (e invoiceGuardEnv) addOnInvoice(t *testing.T, customerID string) string {
	t.Helper()
	return flowStr(e.call(t, "POST", "/v1/invoices", map[string]any{
		"customer_id": customerID,
		"line_items":  []map[string]any{{"description": "Setup", "quantity": 1, "unit_amount_cents": 4900}},
	}).want(t, 201, "create valid invoice").body, "invoice_number")
}

func (e invoiceGuardEnv) invoiceCount(t *testing.T, customerID string) int {
	t.Helper()
	return len(flowList(e.call(t, "GET", "/v1/invoices?customer_id="+customerID, nil).want(t, 200, "list invoices").body, "data"))
}

// numberSeq is the trailing sequence of an invoice number (HC-000042 → 42).
func numberSeq(t *testing.T, number string) int {
	t.Helper()
	i := strings.LastIndexFunc(number, func(r rune) bool { return r < '0' || r > '9' })
	n, err := strconv.Atoi(number[i+1:])
	if err != nil {
		t.Fatalf("invoice number %q has no trailing sequence: %v", number, err)
	}
	return n
}

// wantNextNumber creates a valid invoice and checks it takes the number
// right after prev: the refused request in between used none up.
func (e invoiceGuardEnv) wantNextNumber(t *testing.T, customerID, prev string) {
	t.Helper()
	if next := e.addOnInvoice(t, customerID); numberSeq(t, next) != numberSeq(t, prev)+1 {
		t.Errorf("next invoice number %s after %s: the refused request used up a number", next, prev)
	}
}

func wantInvalid(t *testing.T, r flowResp, param, what string) {
	t.Helper()
	if r.status != 422 {
		t.Errorf("%s: status %d, want 422; body: %s", what, r.status, r.raw)
		return
	}
	if got := flowStr(r.body, "error", "param"); got != param {
		t.Errorf("%s: error param %q, want %q; body: %s", what, got, param, r.raw)
	}
}

// Each line passes the per-line rules; only the invoice-level rule (a commit
// line is alone on its invoice) refuses the pair, and it must do so before
// the number is taken.
func TestInvoiceCreate_CommitLineBesideAnotherUsesNoNumber(t *testing.T) {
	e := newInvoiceGuardEnv(t, "Invoice Commit Alone Co")
	cust := e.customer(t, "commit-alone")
	first := e.addOnInvoice(t, cust)
	commit := map[string]any{"description": "Commit", "quantity": 1, "unit_amount_cents": 10000, "commit_granted_cents": 10000}
	setup := map[string]any{"description": "Setup", "quantity": 1, "unit_amount_cents": 1000}
	for name, lines := range map[string][]map[string]any{
		"two commit lines":             {commit, commit},
		"a commit line and a charge":   {commit, setup},
		"a charge, then a commit line": {setup, commit},
	} {
		t.Run(name, func(t *testing.T) {
			r := e.call(t, "POST", "/v1/invoices", map[string]any{"customer_id": cust, "line_items": lines})
			wantInvalid(t, r, "commit_granted_cents", "create with "+name)
		})
	}
	if n := e.invoiceCount(t, cust); n != 1 {
		t.Errorf("customer has %d invoices, want only the first", n)
	}
	e.wantNextNumber(t, cust, first)
}

// A new invoice needs a line, names no subscription, and takes no line type:
// each of its lines is stored as add_on.
func TestInvoiceCreate_TakesLinesOnly(t *testing.T) {
	e := newInvoiceGuardEnv(t, "Invoice Lines Only Co")
	cust := e.customer(t, "lines-only")
	first := e.addOnInvoice(t, cust)
	line := func(extra string) map[string]any {
		l := map[string]any{"description": "Setup", "quantity": 1, "unit_amount_cents": 700}
		if extra != "" {
			l[extra] = "usage"
		}
		return l
	}
	for param, body := range map[string]map[string]any{
		"line_items":      {"customer_id": cust},
		"subscription_id": {"customer_id": cust, "subscription_id": "hc_sub_x", "line_items": []any{line("")}},
		"line_type":       {"customer_id": cust, "line_items": []any{line("line_type")}},
	} {
		wantInvalid(t, e.call(t, "POST", "/v1/invoices", body), param, "create refused on "+param)
	}
	if n := e.invoiceCount(t, cust); n != 1 {
		t.Errorf("customer has %d invoices, want only the first", n)
	}
	e.wantNextNumber(t, cust, first)

	id := flowStr(e.call(t, "POST", "/v1/invoices", map[string]any{
		"customer_id": cust, "line_items": []any{line("")},
	}).want(t, 201, "create").body, "id")
	lines := flowList(e.call(t, "GET", "/v1/invoices/"+id, nil).want(t, 200, "get invoice").body, "line_items")
	if len(lines) != 1 || flowStr(lines[0], "line_type") != "add_on" {
		t.Errorf("lines %v, want one add_on line", lines)
	}
}
