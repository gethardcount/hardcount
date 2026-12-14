package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Usage prices belong to the plan (ADR-130). These tests drive the real
// server over HTTP against real Postgres, as an integrator would, and check
// the invoices to the cent.
//
// Time. A price version on a used plan takes effect at the database's wall
// clock when it is saved (clock_timestamp()), so the rig works in real time:
// a subscription starts now, its first period P0 started at midnight UTC
// today, and a price written during the test is written inside P0. The
// subscription bills usage from its start, not from midnight (ADR-012), so
// the tests send their P0 usage after it (recent). The period closes are run
// at later instants (the server's fake clock and the request's bound
// instant), as the scheduler would run them at the end of each period.

type ppRig struct {
	t        *testing.T
	db       *postgres.DB
	clk      *clock.Fake
	srv      *Server
	auth     string
	tenantID string
	seq      int
}

// newPPRig is a tenant with a test-mode key.
func newPPRig(t *testing.T, name string) *ppRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	clk := clock.NewFake(time.Now().UTC())
	r := &ppRig{t: t, db: db, clk: clk, srv: NewServer(db, clk, nil)}
	r.tenantID = testutil.CreateTestTenant(t, db, "plan prices "+name)
	r.auth = "Bearer " + createAPIKeyWithMode(t, db, r.tenantID, false)
	return r
}

// do serves one request at `at` (the zero time is real now).
func (r *ppRig) do(at time.Time, method, path string, body any) (int, map[string]any, []byte) {
	r.t.Helper()
	if at.IsZero() {
		at = time.Now().UTC()
	}
	r.clk.Set(at)
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req = req.WithContext(clock.WithEffectiveNow(context.Background(), at))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", r.auth)
	rec := httptest.NewRecorder()
	r.srv.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.Bytes()
}

func (r *ppRig) must(at time.Time, method, path string, body any, want int) map[string]any {
	r.t.Helper()
	code, out, raw := r.do(at, method, path, body)
	if code != want {
		r.t.Fatalf("%s %s: %d %s, want %d", method, path, code, raw, want)
	}
	return out
}

// refused checks a write is refused with the status and error code, and
// returns the error message.
func (r *ppRig) refused(method, path string, body any, wantStatus int, wantCode string) string {
	r.t.Helper()
	code, out, raw := r.do(time.Time{}, method, path, body)
	if code != wantStatus || flowStr(out, "error", "code") != wantCode {
		r.t.Fatalf("%s %s: %d %s, want %d with code %s", method, path, code, raw, wantStatus, wantCode)
	}
	return flowStr(out, "error", "message")
}

func (r *ppRig) meter(eventName string) string {
	r.t.Helper()
	return flowStr(r.must(time.Time{}, http.MethodPost, "/v1/meters", map[string]any{
		"event_name": eventName, "name": eventName, "unit": "units",
	}, http.StatusCreated), "id")
}

// perUnit is a per_unit price body.
func perUnit(meterID, cents string, match map[string]string) map[string]any {
	m := map[string]any{}
	for k, v := range match {
		m[k] = v
	}
	return map[string]any{"meter_id": meterID, "dimension_match": m, "unit_amount_cents": cents}
}

// plan creates a monthly plan with prices, and
// returns its id and its prices' ids in order.
func (r *ppRig) plan(code string, prices ...map[string]any) (string, []string) {
	r.t.Helper()
	if prices == nil {
		prices = []map[string]any{}
	}
	out := r.must(time.Time{}, http.MethodPost, "/v1/plans", map[string]any{
		"code": code, "name": code, "currency": "USD", "prices": prices,
	}, http.StatusCreated)
	var ids []string
	for _, p := range flowList(out, "prices") {
		ids = append(ids, flowStr(p, "id"))
	}
	if len(ids) != len(prices) {
		r.t.Fatalf("plan %s: %d prices back, want %d: %v", code, len(ids), len(prices), out)
	}
	return flowStr(out, "id"), ids
}

func (r *ppRig) customer(ext string) string {
	r.t.Helper()
	body := map[string]any{"external_id": ext, "display_name": ext, "email": ext + "@example.test"}
	return flowStr(r.must(time.Time{}, http.MethodPost, "/v1/customers", body, http.StatusCreated), "id")
}

// editTo sets the per_unit price's rate and wants effective.
func (r *ppRig) editTo(planID, priceID, cents, effective string) {
	r.t.Helper()
	out := r.must(time.Time{}, http.MethodPatch, "/v1/plans/"+planID+"/prices/"+priceID, map[string]any{"unit_amount_cents": cents}, http.StatusOK)
	if got := flowStr(out, "effective"); got != effective {
		r.t.Fatalf("edit to %s: effective %q, want %s", cents, got, effective)
	}
}

// subscribe puts the customer on planID now (at, or real now). It returns
// the new subscription's id and its first period, which ends on the first of
// the next month.
func (r *ppRig) subscribe(at time.Time, customerID, planID string) (string, time.Time, time.Time) {
	r.t.Helper()
	r.must(at, http.MethodPost, "/v1/customers/"+customerID+"/plan", map[string]any{"plan_id": planID}, http.StatusOK)
	return r.activeSub(customerID)
}

// activeSub is the customer's active subscription: its id and its period.
func (r *ppRig) activeSub(customerID string) (string, time.Time, time.Time) {
	r.t.Helper()
	out := flowList(r.must(time.Time{}, http.MethodGet, "/v1/subscriptions?customer_id="+customerID+"&status=active", nil, http.StatusOK), "data")[0]
	start := ppTime(r.t, flowStr(out, "current_billing_period_start"))
	end := ppTime(r.t, flowStr(out, "current_billing_period_end"))
	return flowStr(out, "id"), start, end
}

// started is the instant the subscription's plan started, where its usage
// windows start.
func (r *ppRig) started(subID string) time.Time {
	r.t.Helper()
	return ppTime(r.t, flowStr(r.must(time.Time{}, http.MethodGet, "/v1/subscriptions/"+subID, nil, http.StatusOK), "started_at"))
}

func ppTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("time %q: %v", s, err)
	}
	return v.UTC()
}

// ingest sends one event at ts, served at the instant served (zero: ts).
func (r *ppRig) ingest(served time.Time, ext, event string, qty int64, ts time.Time, dims map[string]string) {
	r.t.Helper()
	r.seq++
	if served.IsZero() {
		served = ts.Add(time.Second)
	}
	body := map[string]any{
		"external_customer_id": ext, "event_name": event, "quantity": qty,
		"timestamp": ts.Format(time.RFC3339Nano), "idempotency_key": fmt.Sprintf("pp-%d", r.seq),
	}
	if len(dims) > 0 {
		d := map[string]any{}
		for k, v := range dims {
			d[k] = v
		}
		body["dimensions"] = d
	}
	r.must(served, http.MethodPost, "/v1/usage-events", body, http.StatusCreated)
}

// run is the billing run at `at`.
func (r *ppRig) run(at time.Time) {
	r.t.Helper()
	r.must(at, http.MethodPost, "/v1/billing/run", nil, http.StatusOK)
}

type ppLine struct {
	typ, priceID, desc string
	amount             int64
	qty                decimal.Decimal
	start, end         *time.Time
}

type ppInvoice struct {
	id, reason string
	start, end time.Time
	lines      []ppLine
}

func (i ppInvoice) usage() []ppLine {
	var out []ppLine
	for _, l := range i.lines {
		if l.typ == "usage" {
			out = append(out, l)
		}
	}
	return out
}

func (i ppInvoice) usageCents() int64 {
	var n int64
	for _, l := range i.usage() {
		n += l.amount
	}
	return n
}

// invoices reads the subscription's live invoices with their lines, oldest
// period first, outside tenant scope.
func (r *ppRig) invoices(subID string) []ppInvoice {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `SELECT id, billing_reason, billing_period_start, billing_period_end
		FROM invoices WHERE subscription_id = $1 AND status <> 'voided' ORDER BY billing_period_start, created_at`, subID)
	if err != nil {
		r.t.Fatalf("list invoices: %v", err)
	}
	var out []ppInvoice
	for rows.Next() {
		var i ppInvoice
		if err := rows.Scan(&i.id, &i.reason, &i.start, &i.end); err != nil {
			r.t.Fatalf("scan invoice: %v", err)
		}
		out = append(out, i)
	}
	_ = rows.Close()
	for k := range out {
		lr, err := tx.QueryContext(ctx, `SELECT line_type, COALESCE(price_id, ''), description, amount_cents, quantity_decimal,
			billing_period_start, billing_period_end FROM invoice_line_items WHERE invoice_id = $1 ORDER BY created_at, id`, out[k].id)
		if err != nil {
			r.t.Fatalf("list lines: %v", err)
		}
		for lr.Next() {
			var l ppLine
			if err := lr.Scan(&l.typ, &l.priceID, &l.desc, &l.amount, &l.qty, &l.start, &l.end); err != nil {
				r.t.Fatalf("scan line: %v", err)
			}
			out[k].lines = append(out[k].lines, l)
		}
		_ = lr.Close()
	}
	return out
}

// cycle returns the one cycle invoice whose period starts at start.
func (r *ppRig) cycle(subID string, start time.Time) ppInvoice {
	r.t.Helper()
	var found []ppInvoice
	for _, i := range r.invoices(subID) {
		if i.reason == "subscription_cycle" && i.start.Equal(start) {
			found = append(found, i)
		}
	}
	if len(found) != 1 {
		r.t.Fatalf("%d cycle invoices for the period starting %v, want 1: %+v", len(found), start, r.invoices(subID))
	}
	return found[0]
}

// wantUsage checks an invoice's usage lines: by price id, the cents billed.
func wantUsage(t *testing.T, what string, inv ppInvoice, want map[string]int64) {
	t.Helper()
	got := map[string]int64{}
	for _, l := range inv.usage() {
		got[l.priceID] += l.amount
	}
	if fmt.Sprint(sortedCents(got)) != fmt.Sprint(sortedCents(want)) {
		t.Errorf("%s: usage cents by price = %v, want %v (lines %+v)", what, got, want, inv.usage())
	}
}

func sortedCents(m map[string]int64) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, fmt.Sprintf("%s=%d", k, v))
	}
	sort.Strings(out)
	return out
}

// midpoint is an instant halfway through [a, b).
func midpoint(a, b time.Time) time.Time { return a.Add(b.Sub(a) / 2) }

// monthAfter is the end of the period that starts at p: the engine's own
// step (the rigs' tenants bill in UTC).
func monthAfter(p time.Time) time.Time {
	return domain.NextBillingPeriodEnd(p, time.UTC)
}

// recent is an instant halfway between start, the instant a subscription
// started, and now: in its first window, and before every later write.
func recent(start time.Time) time.Time { return midpoint(start, time.Now().UTC()) }

// TestE2E_PlanPrices_TwoPlansPriceOneMeterDifferently is pricing shape 3 of
// the design (§4.17): Pro and Enterprise price the same token events at
// their own rates. Each customer's invoice bills its own plan's prices.
//
// Mutation: price the window with every plan's prices, or with the meter's
// first plan, and one of the two invoices bills the other plan's rate.
func TestE2E_PlanPrices_TwoPlansPriceOneMeterDifferently(t *testing.T) {
	r := newPPRig(t, "two plans")
	tokens := r.meter("tokens")
	pro, proPrices := r.plan("pro",
		perUnit(tokens, "3", map[string]string{"model": "a"}),
		perUnit(tokens, "1", nil))
	ent, entPrices := r.plan("enterprise",
		perUnit(tokens, "2", map[string]string{"model": "a"}),
		perUnit(tokens, "1", nil))
	custA, custB := r.customer("pp-a"), r.customer("pp-b")
	subA, p0, p1 := r.subscribe(time.Time{}, custA, pro)
	subB, _, _ := r.subscribe(time.Time{}, custB, ent)
	at := recent(r.started(subB))
	for _, ext := range []string{"pp-a", "pp-b"} {
		r.ingest(time.Time{}, ext, "tokens", 100, at, map[string]string{"model": "a"})
		r.ingest(time.Time{}, ext, "tokens", 10, at, map[string]string{"model": "b"})
	}
	r.run(p1.Add(time.Hour))
	wantUsage(t, "Pro", r.cycle(subA, p0), map[string]int64{proPrices[0]: 300, proPrices[1]: 10})
	wantUsage(t, "Enterprise", r.cycle(subB, p0), map[string]int64{entPrices[0]: 200, entPrices[1]: 10})
}

// TestE2E_PlanPrices_MostSpecificWins: of the prices whose dimension_match
// an event's labels contain, the one with the most labels takes the event
// (ADR-130 §4), and a {} price takes the rest.
//
// Mutation: claim in creation order instead of by specificity, and the
// 2-label price's events bill at the 1-label rate.
func TestE2E_PlanPrices_MostSpecificWins(t *testing.T) {
	r := newPPRig(t, "most specific")
	tokens := r.meter("tokens")
	plan, ids := r.plan("pro",
		perUnit(tokens, "1", nil),
		perUnit(tokens, "2", map[string]string{"model": "a"}),
		perUnit(tokens, "5", map[string]string{"model": "a", "token_type": "input"}))
	cust := r.customer("pp-ms")
	sub, p0, p1 := r.subscribe(time.Time{}, cust, plan)
	at := recent(r.started(sub))
	r.ingest(time.Time{}, "pp-ms", "tokens", 10, at, map[string]string{"model": "a", "token_type": "input"})
	r.ingest(time.Time{}, "pp-ms", "tokens", 10, at, map[string]string{"model": "a", "token_type": "output"})
	r.ingest(time.Time{}, "pp-ms", "tokens", 10, at, map[string]string{"model": "b"})
	r.run(p1.Add(time.Hour))
	inv := r.cycle(sub, p0)
	wantUsage(t, "close", inv, map[string]int64{ids[2]: 50, ids[1]: 20, ids[0]: 10})
	for _, l := range inv.usage() {
		if l.priceID == ids[2] && !strings.Contains(l.desc, "a · input") {
			t.Errorf("line of the 2-label price is described %q, want its labels", l.desc)
		}
	}
}

// TestE2E_PlanPrices_TiesRefusedWhenSaved: two prices of one plan and meter
// that could both take one event with the same number of labels are refused
// when the second is saved (409 price_conflict, naming the other price), an
// identical dimension_match is 409 price_exists, and prices that share a
// label with different values are fine (ADR-130 §4).
//
// Mutation: drop the tie check, and the conflicting add answers 201.
func TestE2E_PlanPrices_TiesRefusedWhenSaved(t *testing.T) {
	r := newPPRig(t, "ties")
	tokens := r.meter("tokens")
	plan, ids := r.plan("pro", perUnit(tokens, "2", map[string]string{"model": "a"}))
	path := "/v1/plans/" + plan + "/prices"

	msg := r.refused(http.MethodPost, path, perUnit(tokens, "3", map[string]string{"token_type": "input"}), http.StatusConflict, "price_conflict")
	if !strings.Contains(msg, ids[0]) {
		t.Errorf("price_conflict message %q does not name the other price %s", msg, ids[0])
	}
	r.refused(http.MethodPost, path, perUnit(tokens, "3", map[string]string{"model": "a"}), http.StatusConflict, "price_exists")
	r.must(time.Time{}, http.MethodPost, path, perUnit(tokens, "4", map[string]string{"model": "b"}), http.StatusCreated)
	r.must(time.Time{}, http.MethodPost, path, perUnit(tokens, "1", nil), http.StatusCreated)

	// One request with two tying prices: the plan is not created.
	code, out, raw := r.do(time.Time{}, http.MethodPost, "/v1/plans", map[string]any{
		"code": "tied", "name": "tied", "currency": "USD",
		"prices": []map[string]any{
			perUnit(tokens, "1", map[string]string{"model": "a"}),
			perUnit(tokens, "1", map[string]string{"region": "eu"}),
		},
	})
	if code != http.StatusConflict || flowStr(out, "error", "code") != "price_conflict" || flowStr(out, "error", "param") != "prices[1].dimension_match" {
		t.Errorf("plan with two tying prices: %d %s, want 409 price_conflict on prices[1].dimension_match", code, raw)
	}
	if code, _, _ := r.do(time.Time{}, http.MethodGet, "/v1/plans", nil); code != http.StatusOK {
		t.Fatalf("list plans: %d", code)
	}
	if n := r.count(`SELECT count(*) FROM plans WHERE tenant_id = $1 AND code = 'tied'`, r.tenantID); n != 0 {
		t.Errorf("the refused plan was created: %d rows", n)
	}

	// A label value is a string; a number is refused by name.
	code, out, raw = r.do(time.Time{}, http.MethodPost, path, map[string]any{
		"meter_id": tokens, "dimension_match": map[string]any{"tier": 2}, "unit_amount_cents": "1",
	})
	if code != http.StatusUnprocessableEntity || flowStr(out, "error", "param") != "dimension_match" {
		t.Errorf("numeric label value: %d %s, want 422 on dimension_match", code, raw)
	}
}

func (r *ppRig) count(query string, args ...any) int {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var n int
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	return n
}

// priceOf is the content GET /v1/plans/{id} shows for the price.
func (r *ppRig) priceOf(planID, priceID string) map[string]any {
	r.t.Helper()
	for _, p := range flowList(r.must(time.Time{}, http.MethodGet, "/v1/plans/"+planID, nil, http.StatusOK), "prices") {
		if flowStr(p, "id") == priceID {
			return p
		}
	}
	return nil
}

// TestE2E_PlanPrices_NeverUsedPlanAppliesAtOnce: on a plan no subscription
// has used, a price add, edit or removal applies at once (effective "now"):
// the price keeps one version, from the beginning of time, so the first
// period bills the edited rate. Adding a removed price back keeps its id.
//
// Mutation: append a version on a never-used plan too, and the first period
// (pinned at its start, before the edit) bills the old rate.
func TestE2E_PlanPrices_NeverUsedPlanAppliesAtOnce(t *testing.T) {
	r := newPPRig(t, "never used")
	calls := r.meter("calls")
	plan, ids := r.plan("basic", perUnit(calls, "1", nil))
	path := "/v1/plans/" + plan + "/prices/" + ids[0]

	edit := r.must(time.Time{}, http.MethodPatch, path, map[string]any{"unit_amount_cents": "4"}, http.StatusOK)
	if flowStr(edit, "effective") != "now" {
		t.Errorf("edit on a never-used plan: effective %q, want now", flowStr(edit, "effective"))
	}
	if got := r.priceOf(plan, ids[0]); flowStr(got, "unit_amount_cents") != "4" {
		t.Errorf("price after the edit = %v, want unit_amount_cents 4", got)
	}
	if n := r.count(`SELECT count(*) FROM plan_price_versions WHERE price_id = $1`, ids[0]); n != 1 {
		t.Errorf("versions of the price = %d, want 1 (the edit replaces it)", n)
	}
	removed := r.must(time.Time{}, http.MethodDelete, path, nil, http.StatusOK)
	if flowStr(removed, "effective") != "now" || removed["removed"] != true {
		t.Errorf("removal on a never-used plan: %v, want effective now and removed", removed)
	}
	if got := flowList(r.must(time.Time{}, http.MethodGet, "/v1/plans/"+plan+"/prices", nil, http.StatusOK), "data"); len(got) != 0 {
		t.Errorf("prices after the removal = %v, want none", got)
	}
	back := r.must(time.Time{}, http.MethodPost, "/v1/plans/"+plan+"/prices", perUnit(calls, "6", nil), http.StatusCreated)
	if flowStr(back, "id") != ids[0] {
		t.Errorf("the price added back has id %s, want its old id %s", flowStr(back, "id"), ids[0])
	}

	cust := r.customer("pp-nu")
	sub, p0, p1 := r.subscribe(time.Time{}, cust, plan)
	r.ingest(time.Time{}, "pp-nu", "calls", 10, recent(r.started(sub)), nil)
	r.run(p1.Add(time.Hour))
	wantUsage(t, "first period", r.cycle(sub, p0), map[string]int64{ids[0]: 60})
}

// TestE2E_PlanPrices_NeverUsedAgainForgetsVersionsWrittenWhileUsed: a plan
// that loses its last reference is never-used again, though it holds
// versions written while it was used. Its next write applies at once: every
// price goes to its latest content from the beginning of time (ADR-130 §5).
// An add that ties with the price removed while the plan was used then takes
// its events, and the price edited meanwhile bills its latest rate.
// Such a plan is one an earlier release scheduled a change onto and the
// change was canceled before the upgrade.
//
// Mutations in settleNeverUsedTx: do nothing, and the prices keep the
// versions written while the plan was used; keep from_now, and the edited
// price's version stays flagged; keep the plan's from_now instant, and it
// stays set, so a join timed before it would be refused; keep each price's
// oldest version instead of its latest, and the removed price ties with the
// added price and wins by age, and the edited price bills its old rate.
// Doing nothing fails only the counts here: a subscriber's prices are
// pinned at its request's arrival, so the kept versions bill only a
// subscriber that arrived before they were written, such as a create that
// waited on a lock meanwhile. This subscriber arrives after them.
func TestE2E_PlanPrices_NeverUsedAgainForgetsVersionsWrittenWhileUsed(t *testing.T) {
	r := newPPRig(t, "never used again")
	tokens := r.meter("tokens")
	calls := r.meter("calls")
	current, _ := r.plan("current", perUnit(calls, "1", nil))
	plan, ids := r.plan("pending", perUnit(tokens, "1", map[string]string{"model": "a"}), perUnit(calls, "1", nil))
	removed, edited := ids[0], ids[1]

	sub, _, _ := r.subscribe(time.Time{}, r.customer("pp-pending"), current)
	// A zero-width billing interval of sub on the plan stands in for the
	// scheduled change that referenced it, with raw SQL because no writer
	// makes one now.
	reference := func(query string, args ...any) {
		t.Helper()
		ctx := postgres.WithLivemode(context.Background(), false)
		if err := r.db.WithTenantTx(ctx, r.tenantID, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, query, args...)
			return err
		}); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	reference(`INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source)
		VALUES ($1, $2, $3, now(), now(), 'test')`, r.tenantID, sub, plan)
	if out := r.must(time.Time{}, http.MethodPatch, "/v1/plans/"+plan+"/prices/"+edited, map[string]any{"unit_amount_cents": "3", "effective": "from_now"}, http.StatusOK); flowStr(out, "effective") != "from_now" {
		t.Fatalf("from_now edit while the plan is used: %v", out)
	}
	r.must(time.Time{}, http.MethodDelete, "/v1/plans/"+plan+"/prices/"+removed, nil, http.StatusOK)
	reference(`DELETE FROM billing_intervals WHERE plan_id = $1`, plan)

	add := r.must(time.Time{}, http.MethodPost, "/v1/plans/"+plan+"/prices", perUnit(tokens, "9", map[string]string{"token_type": "input"}), http.StatusCreated)
	if flowStr(add, "effective") != "now" {
		t.Fatalf("add on a plan never used again: effective %q, want now", flowStr(add, "effective"))
	}
	added := flowStr(add, "id")
	if n := r.count(`SELECT count(*) FROM plan_price_versions v JOIN plan_prices p ON p.id = v.price_id
		WHERE p.plan_id = $1 AND v.valid_from <> '-infinity'`, plan); n != 0 {
		t.Errorf("versions not from the beginning of time after the never-used write = %d, want 0", n)
	}
	if n := r.count(`SELECT count(*) FROM plan_price_versions v JOIN plan_prices p ON p.id = v.price_id
		WHERE p.plan_id = $1 AND v.from_now`, plan); n != 0 {
		t.Errorf("from_now versions after the never-used write = %d, want 0: from the beginning of time, a version counts everywhere", n)
	}
	if n := r.count(`SELECT count(*) FROM plans WHERE id = $1 AND latest_from_now_at IS NOT NULL`, plan); n != 0 {
		t.Errorf("the plan's from_now instant after the never-used write is set, want none")
	}

	newSub, p0, p1 := r.subscribe(time.Time{}, r.customer("pp-new-on-pending"), plan)
	at := recent(r.started(newSub))
	r.ingest(time.Time{}, "pp-new-on-pending", "tokens", 10, at, map[string]string{"model": "a", "token_type": "input"})
	r.ingest(time.Time{}, "pp-new-on-pending", "calls", 10, at, nil)
	r.run(p1.Add(time.Hour))
	wantUsage(t, "the added price and the edited rate", r.cycle(newSub, p0), map[string]int64{added: 90, edited: 30})
}

// TestE2E_PlanPrices_UsedPlanAppliesNextPeriod: on a plan a subscription has
// used, a price edit, add or removal applies from each subscriber's next
// billing period (effective "next_period"). The open period keeps the prices
// it started with, and its preview says the same as its invoice.
//
// Mutation: resolve prices at the latest version instead of the period
// start, and the first close bills the edited rate.
func TestE2E_PlanPrices_UsedPlanAppliesNextPeriod(t *testing.T) {
	r := newPPRig(t, "used")
	tokens := r.meter("tokens")
	plan, ids := r.plan("pro", perUnit(tokens, "1", nil))
	catchAll := ids[0]
	cust := r.customer("pp-used")
	sub, p0, p1 := r.subscribe(time.Time{}, cust, plan)
	p2 := monthAfter(p1)
	r.ingest(time.Time{}, "pp-used", "tokens", 10, recent(r.started(sub)), map[string]string{"model": "a"})

	edit := r.must(time.Time{}, http.MethodPatch, "/v1/plans/"+plan+"/prices/"+catchAll, map[string]any{"unit_amount_cents": "2"}, http.StatusOK)
	if flowStr(edit, "effective") != "next_period" {
		t.Errorf("edit on a used plan: effective %q, want next_period", flowStr(edit, "effective"))
	}
	add := r.must(time.Time{}, http.MethodPost, "/v1/plans/"+plan+"/prices", perUnit(tokens, "5", map[string]string{"model": "a"}), http.StatusCreated)
	modelA := flowStr(add, "id")
	if flowStr(add, "effective") != "next_period" {
		t.Errorf("add on a used plan: effective %q, want next_period", flowStr(add, "effective"))
	}
	if got := r.priceOf(plan, catchAll); flowStr(got, "unit_amount_cents") != "2" {
		t.Errorf("GET shows %v, want the content from now on (2)", got)
	}
	plan2 := r.must(time.Time{}, http.MethodGet, "/v1/plans/"+plan, nil, http.StatusOK)
	if plan2["used"] != true {
		t.Errorf("used = %v, want true", plan2["used"])
	}

	// The preview of the open period is priced as its close will be.
	preview := r.must(time.Time{}, http.MethodPost, "/v1/invoices/create_preview", map[string]any{"customer_id": cust, "subscription_id": sub}, http.StatusOK)
	var previewUsage int64
	for _, l := range flowList(preview, "lines") {
		if flowStr(l, "line_type") == "usage" {
			previewUsage += flowInt(l, "amount_cents")
		}
	}
	if previewUsage != 10 {
		t.Errorf("preview usage = %dc, want 10 (the old {} rate; the new model a price is next period's)", previewUsage)
	}

	r.run(p1.Add(time.Hour))
	wantUsage(t, "P0: the prices it started with", r.cycle(sub, p0), map[string]int64{catchAll: 10})

	// P1: the edit and the add are in force.
	r.ingest(p1.Add(2*time.Hour), "pp-used", "tokens", 10, p1.Add(time.Hour), map[string]string{"model": "a"})
	r.ingest(p1.Add(2*time.Hour), "pp-used", "tokens", 10, p1.Add(time.Hour), map[string]string{"model": "b"})
	r.run(p2.Add(time.Hour))
	wantUsage(t, "P1: the edit and the add", r.cycle(sub, p1), map[string]int64{modelA: 50, catchAll: 20})
}

// TestE2E_PlanPrices_FromNowCountsInTheOpenPeriod: on a used plan, a write
// sent with effective from_now counts from its instant inside the open
// period. Acme takes tokens from 1¢ to 3¢, removes its model b price and
// adds a model c price at 5¢, all from now. Bob's 2000 tokens before the
// writes bill $20.00 at 1¢; his 2000 after them bill $60.00 at 3¢, model
// b's 10 included, and model c's 10 bill 50¢, each rate in its own line, on
// the preview and on the invoice. A DELETE sends effective in its query.
//
// Mutation: make any of the three handlers drop effective, and its answer
// says next_period.
func TestE2E_PlanPrices_FromNowCountsInTheOpenPeriod(t *testing.T) {
	r := newPPRig(t, "from-now")
	tokens := r.meter("tokens")
	plan, ids := r.plan("pro", perUnit(tokens, "1", nil), perUnit(tokens, "2", map[string]string{"model": "b"}))
	catchAll, modelB := ids[0], ids[1]
	cust := r.customer("pp-from-now")
	// Bob joined two seconds ago, so his first tokens are a second before
	// the writes, on the database's clock too. The plan was never used
	// then: its prices hold from the beginning of time.
	sub, p0, p1 := r.subscribe(time.Now().UTC().Add(-2*time.Second), cust, plan)
	r.ingest(time.Time{}, "pp-from-now", "tokens", 2000, recent(r.started(sub)), nil)

	edit := r.must(time.Time{}, http.MethodPatch, "/v1/plans/"+plan+"/prices/"+catchAll, map[string]any{"unit_amount_cents": "3", "effective": "from_now"}, http.StatusOK)
	removed := r.must(time.Time{}, http.MethodDelete, "/v1/plans/"+plan+"/prices/"+modelB+"?effective=from_now", nil, http.StatusOK)
	addC := perUnit(tokens, "5", map[string]string{"model": "c"})
	addC["effective"] = "from_now"
	added := r.must(time.Time{}, http.MethodPost, "/v1/plans/"+plan+"/prices", addC, http.StatusCreated)
	if flowStr(edit, "effective") != "from_now" || flowStr(removed, "effective") != "from_now" || removed["removed"] != true || flowStr(added, "effective") != "from_now" {
		t.Fatalf("edit %v, removal %v, add %v; want effective from_now on each", edit, removed, added)
	}
	// A second after the write, so the database's clock has passed it too.
	after := time.Now().UTC().Add(time.Second)
	r.ingest(time.Time{}, "pp-from-now", "tokens", 1990, after, map[string]string{"model": "a"})
	r.ingest(time.Time{}, "pp-from-now", "tokens", 10, after, map[string]string{"model": "b"})
	r.ingest(time.Time{}, "pp-from-now", "tokens", 10, after, map[string]string{"model": "c"})

	amounts := func(lines []ppLine) []int64 {
		var out []int64
		for _, l := range lines {
			out = append(out, l.amount)
		}
		slices.Sort(out)
		return out
	}
	want := []int64{50, 2000, 6000}
	preview := r.must(after.Add(time.Minute), http.MethodPost, "/v1/invoices/create_preview", map[string]any{"customer_id": cust, "subscription_id": sub}, http.StatusOK)
	var previewLines []ppLine
	for _, l := range flowList(preview, "lines") {
		if flowStr(l, "line_type") == "usage" {
			previewLines = append(previewLines, ppLine{amount: flowInt(l, "amount_cents")})
		}
	}
	if got := amounts(previewLines); !slices.Equal(got, want) {
		t.Errorf("preview usage lines = %v¢, want %v¢", got, want)
	}
	r.run(p1.Add(time.Hour))
	if got := amounts(r.cycle(sub, p0).usage()); !slices.Equal(got, want) {
		t.Errorf("invoice usage lines = %v¢, want %v¢", got, want)
	}
}

// TestE2E_PlanPrices_OldContractRefused: the rating rules and meter pricing
// rules are gone (ADR-130 §16), and so are a meter's default price and a
// plan's meter list.
func TestE2E_PlanPrices_OldContractRefused(t *testing.T) {
	r := newPPRig(t, "old contract")
	calls := r.meter("calls")
	for _, path := range []string{"/v1/rating-rules", "/v1/meter-pricing-rules", "/v1/meters/" + calls + "/pricing-rules"} {
		if code, _, raw := r.do(time.Time{}, http.MethodGet, path, nil); code != http.StatusNotFound {
			t.Errorf("GET %s: %d %s, want 404", path, code, raw)
		}
	}
	if code, out, raw := r.do(time.Time{}, http.MethodPost, "/v1/meters", map[string]any{
		"event_name": "other", "name": "other", "rating_rule_version_id": "hc_rrv_x",
	}); code != http.StatusUnprocessableEntity || flowStr(out, "error", "param") != "rating_rule_version_id" {
		t.Errorf("meter with a default price: %d %s, want 422 unknown field", code, raw)
	}
	if code, out, raw := r.do(time.Time{}, http.MethodPost, "/v1/plans", map[string]any{
		"code": "m", "name": "m", "currency": "USD", "meter_ids": []string{calls},
	}); code != http.StatusUnprocessableEntity || flowStr(out, "error", "param") != "meter_ids" {
		t.Errorf("plan with meter_ids: %d %s, want 422 unknown field", code, raw)
	}
	plan, ids := r.plan("pro", perUnit(calls, "1", nil))
	if code, out, raw := r.do(time.Time{}, http.MethodPatch, "/v1/plans/"+plan+"/prices/"+ids[0], map[string]any{
		"dimension_match": map[string]any{"model": "a"}, "unit_amount_cents": "1",
	}); code != http.StatusUnprocessableEntity || flowStr(out, "error", "param") != "dimension_match" {
		t.Errorf("PATCH a price's dimension_match: %d %s, want 422: it is the identity", code, raw)
	}
}

// TestE2E_PlanPrices_SwapPricesEachWindowByItsPlan: after a mid-period swap
// between two plans that price one meter, the close prices each window by
// its own plan, as two lines (ADR-130 §9). The swap is the rows a release
// before migration 00254 left when it changed the plan at once.
//
// Mutation: merge the windows per meter, and the pre-swap usage bills at the
// new plan's rate.
func TestE2E_PlanPrices_SwapPricesEachWindowByItsPlan(t *testing.T) {
	r := newPPRig(t, "swap")
	calls := r.meter("calls")
	planA, aIDs := r.plan("plan_a", perUnit(calls, "1", nil))
	planB, bIDs := r.plan("plan_b", perUnit(calls, "3", nil))
	cust := r.customer("pp-swap")
	sub, p0, p1 := r.subscribe(time.Time{}, cust, planA)
	swapAt := time.Now().UTC()
	r.ingest(swapAt, "pp-swap", "calls", 10, recent(r.started(sub)), nil)
	testutil.EarlierReleasePlanChange(t, postgres.WithLivemode(context.Background(), false), r.db, r.tenantID,
		sub, swapAt.Add(time.Second), planB)
	after := swapAt.Add(time.Minute)
	r.ingest(after.Add(time.Second), "pp-swap", "calls", 10, after, nil)
	r.ingest(after.Add(time.Minute), "pp-swap", "calls", 5, after.Add(30*time.Second), nil)
	r.run(p1.Add(time.Hour))
	wantUsage(t, "close", r.cycle(sub, p0), map[string]int64{aIDs[0]: 10, bIDs[0]: 45})
}

// TestE2E_PlanPrices_AJoinBeforeAFromNowChangeIsRefused: a customer joining
// a plan must not start before a from_now price change that committed
// first. Acme's plan is used: Bob joined and left, so no subscription is
// active on it. Acme removes its model a price from the next period, then
// adds a {region: eu} price from now. The two tie, but no running period
// bills model a, so the add is allowed. A join timed before both would
// start where model a is still in force, beside the eu price.
//
// Carol, on another plan, moves while the add holds the plan's lock: her
// move waits for it, then reads the add. Dave's create comes after the add
// committed. Each is refused with 409 concurrent_change and writes nothing:
// Carol keeps her plan, with no final invoice. Sent again, each starts
// after the change, and Carol's old plan is billed once.
//
// Mutations: drop the check in CreateOnPlanTx, and both joins commit; set
// the plan's from_now instant on a next_period write too, and it is set
// after the removal.
func TestE2E_PlanPrices_AJoinBeforeAFromNowChangeIsRefused(t *testing.T) {
	r := newPPRig(t, "join-before-from-now")
	tokens := r.meter("tokens")
	plan, ids := r.plan("pro", perUnit(tokens, "1", map[string]string{"model": "a"}))
	other, _ := r.plan("other", perUnit(tokens, "1", nil))
	bob := r.customer("pp-join-bob")
	r.subscribe(time.Time{}, bob, plan)
	r.must(time.Time{}, http.MethodDelete, "/v1/customers/"+bob+"/plan", nil, http.StatusOK)
	carol := r.customer("pp-join-carol")
	r.subscribe(time.Now().UTC().Add(-time.Hour), carol, other)
	r.ingest(time.Time{}, "pp-join-carol", "tokens", 100, time.Now().UTC().Add(-30*time.Minute), nil)

	// A second before the writes, so the database's clock is past it too.
	joinAt := time.Now().UTC().Add(-time.Second)
	if out := r.must(time.Time{}, http.MethodDelete, "/v1/plans/"+plan+"/prices/"+ids[0], nil, http.StatusOK); flowStr(out, "effective") != "next_period" {
		t.Fatalf("removal of model a: %v, want next_period", out)
	}
	if n := r.count(`SELECT count(*) FROM plans WHERE id = $1 AND latest_from_now_at IS NOT NULL`, plan); n != 0 {
		t.Errorf("the plan's from_now instant is set after a next_period removal, want none")
	}

	ctx := postgres.WithLivemode(context.Background(), false)
	writer, err := r.db.BeginTx(ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(writer)
	prices := pricing.NewPostgresStore(r.db)
	if _, err := prices.LockPlanTx(ctx, writer, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := prices.WritePricesLockedTx(ctx, writer, r.tenantID, plan, []pricing.PriceChange{{Op: pricing.PriceAdd, MeterID: tokens,
		Match: map[string]string{"region": "eu"}, Shape: domain.PriceShape{UnitAmountCents: decimal.NewFromInt(2)}}}, true, nil); err != nil {
		t.Fatalf("add eu from now: %v", err)
	}
	canceled := `SELECT count(*) FROM webhook_outbox WHERE tenant_id = $1 AND event_type = 'subscription.canceled'`
	canceledBefore := r.count(canceled, r.tenantID)

	type answer struct {
		code    int
		errCode string
		raw     []byte
	}
	move := map[string]any{"plan_id": plan}
	moved := make(chan answer, 1)
	go func() {
		code, out, raw := r.do(joinAt, http.MethodPost, "/v1/customers/"+carol+"/plan", move)
		moved <- answer{code, flowStr(out, "error", "code"), raw}
	}()
	waiting := false
	for deadline := time.Now().Add(10 * time.Second); !waiting && time.Now().Before(deadline); {
		select {
		case a := <-moved:
			t.Fatalf("Carol's move finished (%d %s) while the add held the plan; want it to wait", a.code, a.raw)
		case <-time.After(20 * time.Millisecond):
		}
		if err := r.db.Pool.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if !waiting {
		t.Fatal("Carol's move never waited on the plan's lock")
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if a := <-moved; a.code != http.StatusConflict || a.errCode != "concurrent_change" {
		t.Errorf("Carol's move timed before the add, which it waited for: %d %s, want 409 concurrent_change", a.code, a.raw)
	}
	dave := map[string]any{"external_id": "pp-join-dave", "display_name": "Dave", "email": "dave@example.test", "plan_id": plan}
	if code, out, raw := r.do(joinAt, http.MethodPost, "/v1/customers", dave); code != http.StatusConflict || flowStr(out, "error", "code") != "concurrent_change" {
		t.Errorf("Dave's create timed before the add: %d %s, want 409 concurrent_change", code, raw)
	}
	subs := flowList(r.must(time.Time{}, http.MethodGet, "/v1/subscriptions?customer_id="+carol+"&status=active", nil, http.StatusOK), "data")
	if len(subs) != 1 || flowStr(subs[0], "plan_id") != other {
		t.Errorf("Carol after the refused move: %v, want her other plan", subs)
	}
	invoices := `SELECT count(*) FROM invoices WHERE customer_id = $1`
	if n, c := r.count(invoices, carol), r.count(canceled, r.tenantID); n != 0 || c != canceledBefore {
		t.Errorf("after the refused move: %d invoices for Carol, %d subscription.canceled events (want 0, %d)", n, c, canceledBefore)
	}

	// Sent again, each starts after the change; the create would be 409
	// customer exists had the refused one written its customer.
	later := time.Now().UTC().Add(time.Second)
	r.must(later, http.MethodPost, "/v1/customers/"+carol+"/plan", move, http.StatusOK)
	r.must(later, http.MethodPost, "/v1/customers", dave, http.StatusCreated)
	if n := r.count(invoices, carol); n != 1 {
		t.Errorf("Carol's invoices after the move: %d, want her old plan's final invoice once", n)
	}
}
