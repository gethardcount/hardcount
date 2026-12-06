package api

import (
	"fmt"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/doctor"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestE2E_MonthEndAnchor_SurvivesTheClose: a subscription anchored on the
// 31st is closed three times through the real server and billing engine:
// Jan 31 to Feb 28, back to Mar 31, then Apr 30. The date maths is pinned by
// anniversary_month_end_test.go (ADR-055); what it cannot prove is that the
// close keeps the anchor: a drift (31 becomes 28 and stays) shows by the
// second close. Each close makes exactly one invoice for the period that
// ended, and the money-invariant doctor sweeps the database after each.
func TestE2E_MonthEndAnchor_SurvivesTheClose(t *testing.T) {
	db := testutil.SetupTestDB(t)
	start := time.Date(2026, 1, 31, 10, 0, 0, 0, time.UTC)
	wall := clock.NewFake(start)
	srv := NewServer(db, wall, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// The doctor sweep and this test's own invoice reads run on the admin
	// pool, which reads past row-level security.
	admin := testutil.AdminPool(t)

	tenantID := testutil.CreateTestTenant(t, db, "Month End Co")
	auth := "Bearer " + createAPIKeyWithMode(t, db, tenantID, false)

	resp := doPost(t, ts, "/v1/customers", auth, map[string]any{
		"external_id": "month_end_cust", "display_name": "Month End Cust", "email": "",
	})
	assertStatus(t, resp, 201)
	custID := readJSON(t, resp)["id"].(string)

	resp = doPost(t, ts, "/v1/meters", auth, map[string]any{"event_name": "month_end_calls", "name": "Calls", "unit": "calls"})
	assertStatus(t, resp, 201)
	meterID := readJSON(t, resp)["id"].(string)
	resp = doPost(t, ts, "/v1/plans", auth, map[string]any{
		"code": "month-end-mo", "name": "Month End Monthly", "currency": "USD",
		"billing_interval": "monthly", "status": "active",
		"prices": []map[string]any{{"meter_id": meterID, "mode": "per_unit", "unit_amount_cents": "100"}},
	})
	assertStatus(t, resp, 201)
	planID := readJSON(t, resp)["id"].(string)

	resp = doPost(t, ts, "/v1/subscriptions", auth, map[string]any{
		"code": "month-end-sub", "display_name": "Month End Sub", "customer_id": custID,
		"plan_id": planID, "billing_time": "anniversary",
	})
	assertStatus(t, resp, 201)
	subID := readJSON(t, resp)["id"].(string)

	// The period ends for a day-31 anchor (ADR-055 clamp): the anchor clamps
	// to Feb 28 and must come back to the 31st after it.
	ends := []time.Time{
		time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 4, 30, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 5, 31, 0, 0, 0, 0, time.UTC),
	}

	assertPeriodEndDay := func(step int, wantDate time.Time) {
		t.Helper()
		resp := doGet(t, ts, "/v1/subscriptions/"+subID, auth)
		assertStatus(t, resp, 200)
		peRaw, _ := readJSON(t, resp)["current_billing_period_end"].(string)
		pe, err := time.Parse(time.RFC3339, peRaw)
		if err != nil {
			t.Fatalf("step %d: parse period end %q: %v", step, peRaw, err)
		}
		gy, gm, gd := pe.UTC().Date()
		wy, wm, wd := wantDate.Date()
		if gy != wy || gm != wm || gd != wd {
			t.Fatalf("step %d: period end = %04d-%02d-%02d, want %04d-%02d-%02d — the month-end anchor drifted (the exact ratchet ADR-055 exists to prevent)",
				step, gy, gm, gd, wy, wm, wd)
		}
	}

	// Creating the subscription must open the first period ending Feb 28.
	assertPeriodEndDay(0, ends[0])

	countInvoices := func() int {
		var n int
		if err := admin.QueryRow(`SELECT count(*) FROM invoices WHERE customer_id = $1`, custID).Scan(&n); err != nil {
			t.Fatalf("count invoices: %v", err)
		}
		return n
	}

	assertDoctorClean := func(step int) {
		t.Helper()
		res := doctor.Run(t.Context(), admin, doctor.Checks)
		for _, e := range res.Errors {
			t.Errorf("step %d: doctor check failed to run: %v", step, e)
		}
		for _, v := range res.Violations {
			t.Errorf("step %d: invariant violated: [%s/%s] %s %s", step, v.Check.Domain, v.Check.Name, v.RowID, v.Detail)
		}
		if t.Failed() {
			t.FailNow()
		}
	}

	// --- expected amounts, derived from this test's inputs (issue #988) ---
	//
	// Inputs: a monthly plan pricing one meter at 100c a call, 50 calls in
	// each period, no credit grant, and no tax setup on a freshly
	// bootstrapped tenant.
	//
	// Each cycle close bills the period that just ENDED, so close i bills
	// [periodStart_i, ends[i]] (periodStart_0 is the Jan 31 00:00 snap of the
	// 10:00 start, ADR-012). Per invoice: one usage line, quantity 50, amount
	// 5000; subtotal = 5000 (the one line); discount 0; tax 0 (no tax provider
	// configured); total = 5000. The doctor only checks total = subtotal +
	// tax - discount, which a self-consistent wrong amount (the usage of two
	// periods, say) would pass.
	const (
		callsPerPeriod    = 50
		wantLineCents     = int64(5000) // 50 calls at 100c
		wantLines         = 1           // the one usage line: no tax lines
		wantDiscountCents = int64(0)
		wantTaxCents      = int64(0)
		wantSubtotalCents = wantLineCents                                        // sum of the single line
		wantTotalCents    = wantSubtotalCents + wantTaxCents - wantDiscountCents // 5000
	)
	// useCalls reports the period's calls at the wall clock's instant, which
	// is inside the open period.
	useCalls := func(step int) {
		t.Helper()
		resp := doPost(t, ts, "/v1/usage-events", auth, map[string]any{
			"external_customer_id": "month_end_cust", "event_name": "month_end_calls", "quantity": callsPerPeriod,
			"idempotency_key": fmt.Sprintf("month-end-%d", step),
		})
		assertStatus(t, resp, 201)
	}

	num := func(m map[string]any, k string) int64 {
		t.Helper()
		f, ok := m[k].(float64)
		if !ok {
			t.Fatalf("field %q missing or not a number: %v", k, m[k])
		}
		return int64(f)
	}
	sameDay := func(raw any, want time.Time) bool {
		s, _ := raw.(string)
		got, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return false
		}
		gy, gm, gd := got.UTC().Date()
		wy, wm, wd := want.Date()
		return gy == wy && gm == wm && gd == wd
	}

	seen := map[string]bool{}
	// newInvoiceID returns the one invoice that did not exist before this
	// step, failing if there is not exactly one.
	newInvoiceID := func(step int) string {
		t.Helper()
		rows, err := admin.Query(`SELECT id FROM invoices WHERE customer_id = $1`, custID)
		if err != nil {
			t.Fatalf("list invoices: %v", err)
		}
		defer func() { _ = rows.Close() }()
		var fresh []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatalf("scan invoice id: %v", err)
			}
			if !seen[id] {
				fresh = append(fresh, id)
				seen[id] = true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate invoices: %v", err)
		}
		if len(fresh) != 1 {
			t.Fatalf("step %d: %d new invoices, want 1 (%v)", step, len(fresh), fresh)
		}
		return fresh[0]
	}

	// assertInvoiceAmounts reads the invoice through the API (what a caller
	// sees) and pins its money fields and lines to the derived numbers.
	assertInvoiceAmounts := func(step int, id string, periodStart, periodEnd time.Time) {
		t.Helper()
		resp := doGet(t, ts, "/v1/invoices/"+id, auth)
		assertStatus(t, resp, 200)
		body := readJSON(t, resp)
		inv, ok := body["invoice"].(map[string]any)
		if !ok {
			t.Fatalf("step %d: response has no invoice object: %v", step, body)
		}
		if !sameDay(inv["billing_period_start"], periodStart) || !sameDay(inv["billing_period_end"], periodEnd) {
			t.Errorf("step %d: invoice period = %v → %v, want %s → %s (a close bills the period that just ended)",
				step, inv["billing_period_start"], inv["billing_period_end"], periodStart.Format("2006-01-02"), periodEnd.Format("2006-01-02"))
		}
		if got := num(inv, "subtotal_cents"); got != wantSubtotalCents {
			t.Errorf("step %d: subtotal_cents = %d, want %d", step, got, wantSubtotalCents)
		}
		if got := num(inv, "discount_cents"); got != wantDiscountCents {
			t.Errorf("step %d: discount_cents = %d, want %d", step, got, wantDiscountCents)
		}
		if got := num(inv, "tax_amount_cents"); got != wantTaxCents {
			t.Errorf("step %d: tax_amount_cents = %d, want %d", step, got, wantTaxCents)
		}
		if got := num(inv, "total_amount_cents"); got != wantTotalCents {
			t.Errorf("step %d: total_amount_cents = %d, want %d", step, got, wantTotalCents)
		}
		items, ok := body["line_items"].([]any)
		if !ok {
			t.Fatalf("step %d: line_items missing or not an array: %v", step, body["line_items"])
		}
		if len(items) != wantLines {
			t.Fatalf("step %d: %d line items, want %d: %v", step, len(items), wantLines, items)
		}
		li := items[0].(map[string]any)
		if lt, _ := li["line_type"].(string); lt != "usage" {
			t.Errorf("step %d: line_type = %q, want usage", step, lt)
		}
		if got := li["quantity"]; got != strconv.Itoa(callsPerPeriod) {
			t.Errorf("step %d: line quantity = %v, want \"%d\"", step, got, callsPerPeriod)
		}
		if got := num(li, "amount_cents"); got != wantLineCents {
			t.Errorf("step %d: line amount_cents = %d, want %d", step, got, wantLineCents)
		}
	}

	periodStart := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC) // ADR-012 snap of the 10:00 start
	for i := 0; i < len(ends)-1; i++ {
		step := i + 1
		useCalls(step)
		tickAt(t, srv, wall, tenantID, ends[i].Add(26*time.Hour)) // past boundary i, well short of boundary i+1

		// One close per tick: the new open period must end at ends[i+1]…
		assertPeriodEndDay(step, ends[i+1])
		// …exactly one more invoice must exist (the closed period's)…
		if got, want := countInvoices(), step; got != want {
			t.Fatalf("step %d: invoice count = %d, want %d — a close either skipped or double-billed", step, got, want)
		}
		// …billing exactly the derived amount for the period that closed…
		assertInvoiceAmounts(step, newInvoiceID(step), periodStart, ends[i])
		periodStart = ends[i]
		// …and the WHOLE database must still satisfy every money invariant.
		assertDoctorClean(step)
	}
}
