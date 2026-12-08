package api

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/doctor"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A subscription whose period ends Feb 15, as one an earlier release opened
// on an anniversary plan does, is closed three times through the real server
// and billing engine: Jan 15 to Feb 15, then the short Feb 15 to Mar 1, then
// Mar 1 to Apr 1. Each close makes exactly one invoice, for the period that
// ended, billing that period's 50 calls at 100c and nothing else, and the
// next period ends on the following first. The money-invariant doctor sweeps
// the database after each close. A wrong step shows as a missing or extra
// invoice, a day billed twice or skipped, or a period that never reaches
// the first.
func TestE2E_MidMonthEnd_RealignsToTheFirst(t *testing.T) {
	db := testutil.SetupTestDB(t)
	wall := clock.NewFake(time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC))
	srv := NewServer(db, wall, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	// The doctor and this test's own reads and writes run on the admin pool,
	// which reads past row-level security.
	admin := testutil.AdminPool(t)
	tenantID := testutil.CreateTestTenant(t, db, "Mid Month Co")
	auth := "Bearer " + createAPIKeyWithMode(t, db, tenantID, false)

	resp := doPost(t, ts, "/v1/customers", auth, map[string]any{"external_id": "mid_month_cust", "display_name": "Mid Month Cust"})
	assertStatus(t, resp, 201)
	custID := readJSON(t, resp)["id"].(string)
	resp = doPost(t, ts, "/v1/meters", auth, map[string]any{"event_name": "mid_month_calls", "name": "Calls", "unit": "calls"})
	assertStatus(t, resp, 201)
	meterID := readJSON(t, resp)["id"].(string)
	resp = doPost(t, ts, "/v1/plans", auth, map[string]any{
		"code": "mid-month", "name": "Mid Month", "currency": "USD",
		"prices": []map[string]any{{"meter_id": meterID, "unit_amount_cents": "100"}},
	})
	assertStatus(t, resp, 201)
	planID := readJSON(t, resp)["id"].(string)
	resp = doPost(t, ts, "/v1/customers/"+custID+"/plan", auth, map[string]any{"plan_id": planID})
	assertStatus(t, resp, 200)
	resp = doGet(t, ts, "/v1/subscriptions?customer_id="+custID+"&status=active", auth)
	assertStatus(t, resp, 200)
	subID := readJSON(t, resp)["data"].([]any)[0].(map[string]any)["id"].(string)

	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	// This release opened Jan 15 to Feb 1; the earlier release's end replaces it.
	if _, err := admin.Exec(`UPDATE subscriptions SET current_billing_period_end = $1, next_billing_at = $1 WHERE id = $2`,
		day(2026, 2, 15), subID); err != nil {
		t.Fatal(err)
	}

	periodEnd := func() time.Time {
		t.Helper()
		resp := doGet(t, ts, "/v1/subscriptions/"+subID, auth)
		assertStatus(t, resp, 200)
		end, err := time.Parse(time.RFC3339, readJSON(t, resp)["current_billing_period_end"].(string))
		if err != nil {
			t.Fatal(err)
		}
		return end.UTC()
	}
	seen := map[string]bool{}
	// newInvoice returns the one invoice made since the last call, read
	// through the API, failing unless there is exactly one.
	newInvoice := func(step int) (invoice map[string]any, lines []any) {
		t.Helper()
		rows, err := admin.Query(`SELECT id FROM invoices WHERE customer_id = $1`, custID)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var fresh []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			if !seen[id] {
				seen[id] = true
				fresh = append(fresh, id)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(fresh) != 1 {
			t.Fatalf("close %d: %d new invoices, want 1: a close skipped or billed twice", step, len(fresh))
		}
		resp := doGet(t, ts, "/v1/invoices/"+fresh[0], auth)
		assertStatus(t, resp, 200)
		body := readJSON(t, resp)
		lines, _ = body["line_items"].([]any)
		return body["invoice"].(map[string]any), lines
	}

	closes := []struct{ start, end, next time.Time }{
		{day(2026, 1, 15), day(2026, 2, 15), day(2026, 3, 1)},
		{day(2026, 2, 15), day(2026, 3, 1), day(2026, 4, 1)},
		{day(2026, 3, 1), day(2026, 4, 1), day(2026, 5, 1)},
	}
	for i, c := range closes {
		step := i + 1
		// The calls land inside the open period, at the clock's instant.
		resp := doPost(t, ts, "/v1/usage-events", auth, map[string]any{
			"external_customer_id": "mid_month_cust", "event_name": "mid_month_calls", "quantity": 50,
			"idempotency_key": fmt.Sprintf("mid-month-%d", step),
		})
		assertStatus(t, resp, 201)
		tickAt(t, srv, wall, c.end.Add(26*time.Hour))

		if got := periodEnd(); !got.Equal(c.next) {
			t.Fatalf("close %d: the next period ends %s, want %s", step, got.Format(time.DateOnly), c.next.Format(time.DateOnly))
		}
		inv, lines := newInvoice(step)
		if inv["billing_period_start"] != c.start.Format(time.RFC3339) || inv["billing_period_end"] != c.end.Format(time.RFC3339) {
			t.Errorf("close %d: invoice period %v to %v, want %s to %s", step,
				inv["billing_period_start"], inv["billing_period_end"], c.start.Format(time.DateOnly), c.end.Format(time.DateOnly))
		}
		if inv["total_amount_cents"] != float64(5000) || len(lines) != 1 || lines[0].(map[string]any)["quantity"] != "50" {
			t.Errorf("close %d: total %v with lines %v, want 5000 from one line of 50 calls", step, inv["total_amount_cents"], lines)
		}
		res := doctor.Run(t.Context(), admin, doctor.Checks)
		for _, e := range res.Errors {
			t.Errorf("close %d: a doctor check did not run: %v", step, e)
		}
		for _, v := range res.Violations {
			t.Errorf("close %d: [%s/%s] %s %s", step, v.Check.Domain, v.Check.Name, v.RowID, v.Detail)
		}
		if t.Failed() {
			t.FailNow()
		}
	}
}
