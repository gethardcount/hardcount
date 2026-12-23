package api

import (
	"fmt"
	"maps"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/doctor"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A customer with 120.00 of credit in two grants uses 50.00 of calls a month
// for three months. The first invoice draws on the first grant, the second on
// both, and the third takes the last 20.00 and leaves 30.00 due. A second
// billing run after each close changes no invoice and no ledger row, and the
// doctor finds nothing.
func TestE2E_CreditPaysSeveralMonths(t *testing.T) {
	db := testutil.SetupTestDB(t)
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	wall := clock.NewFake(day(time.January, 1).Add(10 * time.Hour))
	srv := NewServer(db, wall, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	admin := testutil.AdminPool(t)
	key := createAPIKeyWithMode(t, db, testutil.CreateTestTenant(t, db, "Credit Months Co"), false)
	do := func(status int, method, path string, body any) map[string]any {
		t.Helper()
		return flowDo(t, ts, method, path, flowReq{bearer: key, body: body}).want(t, status, method+" "+path).body
	}
	meter := flowStr(do(201, "POST", "/v1/meters", map[string]any{"event_name": "calls", "name": "Calls", "unit": "calls"}), "id")
	plan := flowStr(do(201, "POST", "/v1/plans", map[string]any{
		"code": "calls", "name": "Calls", "currency": "USD",
		"prices": []map[string]any{{"meter_id": meter, "unit_amount_cents": "100"}},
	}), "id")
	cust := flowStr(do(201, "POST", "/v1/customers", map[string]any{"external_id": "months", "display_name": "Months", "plan_id": plan}), "id")
	for _, cents := range []int{7000, 5000} {
		do(201, "POST", "/v1/credits/grant", map[string]any{"customer_id": cust, "currency": "USD", "amount_cents": cents, "description": "credit"})
	}
	// Every invoice, line and ledger row, as text.
	written := func() string {
		t.Helper()
		var s string
		if err := admin.QueryRow(`SELECT concat(
			(SELECT string_agg(i::text, E'\n' ORDER BY id) FROM invoices i),
			(SELECT string_agg(l::text, E'\n' ORDER BY id) FROM invoice_line_items l),
			(SELECT string_agg(e::text, E'\n' ORDER BY id) FROM customer_credit_ledger e))`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	ledger := []string{"grant 7000 -> 7000", "grant 5000 -> 12000"}
	for i, m := range []struct {
		start        time.Time
		credits, due int64
		status, row  string
		used         map[int64]int64 // by each grant's amount
	}{
		{day(time.January, 1), 5000, 0, "paid", "usage -5000 -> 7000", map[int64]int64{7000: 5000, 5000: 0}},
		{day(time.February, 1), 5000, 0, "paid", "usage -5000 -> 2000", map[int64]int64{7000: 7000, 5000: 3000}},
		{day(time.March, 1), 2000, 3000, "finalized", "usage -2000 -> 0", map[int64]int64{7000: 7000, 5000: 5000}},
	} {
		do(201, "POST", "/v1/usage-events", map[string]any{
			"external_customer_id": "months", "event_name": "calls", "quantity": 50, "idempotency_key": fmt.Sprintf("m%d", i),
		})
		end := m.start.AddDate(0, 1, 0)
		tickAt(t, srv, wall, end.Add(26*time.Hour))

		var id string
		if err := admin.QueryRow(`SELECT id FROM invoices WHERE customer_id = $1 AND billing_period_start = $2`, cust, m.start).Scan(&id); err != nil {
			t.Fatalf("the invoice for %s: %v", m.start.Format("January"), err)
		}
		got := do(200, "GET", "/v1/invoices/"+id, nil)
		inv, lines := flowObj(got, "invoice"), flowList(got, "line_items")
		if len(lines) != 1 || flowStr(lines[0], "quantity") != "50" || flowInt(lines[0], "amount_cents") != 5000 {
			t.Errorf("%s: lines %v, want one of 50 calls for 5000", m.start.Format("January"), lines)
		}
		if total, credits, due := flowInt(inv, "total_amount_cents"), flowInt(inv, "credits_applied_cents"), flowInt(inv, "amount_due_cents"); total != 5000 || credits != m.credits || due != m.due || flowStr(inv, "status") != m.status {
			t.Errorf("%s: total %d, credits %d, due %d, %s; want 5000, %d, %d, %s", m.start.Format("January"),
				total, credits, due, flowStr(inv, "status"), m.credits, m.due, m.status)
		}
		ledger = append(ledger, m.row)
		var rows []string
		for _, e := range flowList(do(200, "GET", "/v1/credits/ledger/"+cust, nil), "data") {
			rows = append(rows, fmt.Sprintf("%s %d -> %d", flowStr(e, "entry_type"), flowInt(e, "amount_cents"), flowInt(e, "balance_after")))
		}
		slices.Reverse(rows) // the API lists the newest first
		if !slices.Equal(rows, ledger) {
			t.Errorf("%s: ledger %v, want %v", m.start.Format("January"), rows, ledger)
		}
		used := map[int64]int64{}
		for _, g := range flowList(do(200, "GET", "/v1/credits/grants/"+cust+"?include_exhausted=true", nil), "grants") {
			used[flowInt(g, "amount_cents")] = flowInt(g, "consumed_cents")
		}
		if !maps.Equal(used, m.used) {
			t.Errorf("%s: used of each grant %v, want %v", m.start.Format("January"), used, m.used)
		}

		before := written()
		tickAt(t, srv, wall, end.Add(27*time.Hour))
		if after := written(); after != before {
			t.Errorf("%s: a second billing run wrote something:\n%s\nbefore:\n%s", m.start.Format("January"), after, before)
		}
	}

	res := doctor.Run(t.Context(), admin, doctor.Checks)
	for _, e := range res.Errors {
		t.Errorf("a doctor check did not run: %v", e)
	}
	for _, v := range res.Violations {
		t.Errorf("doctor: %s: %s %s", v.Check.Name, v.RowID, v.Detail)
	}
}
