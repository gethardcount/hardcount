package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A subscription's period ends at a boundary B, and the billing run closes it
// on a later tick: up to an hour later today, longer after downtime or a
// failed attempt. In that gap the subscription row still describes the ended,
// unbilled period. A write the operator makes in the gap must act on the NEW
// period, as if the billing run had gone first: it closes the ended period
// first, the way an immediate cancel does (Service.Cancel), or it is refused
// with 409 unbilled_period when that close cannot bill.
//
// The rig drives the real server over HTTP with every collaborator wired as
// in production. Each request is served at a chosen instant
// (clock.WithEffectiveNow on the request ctx, and the server's clock set to
// the same instant), which is how a request at that instant is served. The
// billing run is POST /v1/billing/run, the
// scheduler's run on demand.
//
// Fixture: a 1c/call sum meter; plan A monthly, base 3000c; the subscription
// starts 2026-04-01 (UTC), so P0 = [Apr 1, May 1) and B = May 1.

var (
	lagP0 = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	lagB  = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	lagP2 = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
)

type lagRig struct {
	t        *testing.T
	db       *postgres.DB
	clk      *clock.Fake
	srv      *Server
	auth     string
	tenantID string
	timing   string
	meterID  string
	planA    string
	planB    string // monthly, base 6000c, same meter, same timing
	planC    string // monthly, base 1000c, no meter, same timing (an add-on)
	custExt  string
	custID   string
	subID    string
	itemA    string
	eventSeq int
}

func newLagRig(t *testing.T, timing string, withAddOn bool) *lagRig {
	t.Helper()
	return newLagRigWith(t, timing, withAddOn)
}

// newLagRigWith is newLagRig on a server built with opts (for example an
// invoice grace).
func newLagRigWith(t *testing.T, timing string, withAddOn bool, opts ...ServerOption) *lagRig {
	t.Helper()
	return newLagRigGranted(t, timing, withAddOn, 0, opts...)
}

// newLagRigGranted is newLagRigWith with grantCents of customer credit
// granted before the subscription is created, so its first invoice applies
// them (ADR-088). 0 grants nothing.
func newLagRigGranted(t *testing.T, timing string, withAddOn bool, grantCents int64, opts ...ServerOption) *lagRig {
	t.Helper()
	r := newLagRigBare(t, timing, grantCents, opts...)
	items := []map[string]any{{"plan_id": r.planA, "quantity": 1}}
	if withAddOn {
		items = append(items, map[string]any{"plan_id": r.planC, "quantity": 1})
	}
	sub := r.must(http.MethodPost, "/v1/subscriptions", lagP0, map[string]any{
		"code": "lag-sub", "display_name": "Lag Sub", "customer_id": r.custID, "items": items,
	}, http.StatusCreated)
	r.subID = sub["id"].(string)
	s := r.sub()
	if !s.CurrentBillingPeriodStart.Equal(lagP0) || !s.CurrentBillingPeriodEnd.Equal(lagB) {
		t.Fatalf("fixture period = [%v, %v), want [%v, %v)", s.CurrentBillingPeriodStart, s.CurrentBillingPeriodEnd, lagP0, lagB)
	}
	for _, it := range s.Items {
		if it.PlanID == r.planA {
			r.itemA = it.ID
		}
	}
	return r
}

// centPrices is a 1c-per-unit price for every event of each meter.
func centPrices(meters []string) []map[string]any {
	out := []map[string]any{}
	for _, m := range meters {
		out = append(out, map[string]any{"meter_id": m, "mode": "per_unit", "unit_amount_cents": "1"})
	}
	return out
}

// newLagRigBare is the rig's meter, plans and customer, with no subscription
// yet: r.subID is empty until the test creates one.
func newLagRigBare(t *testing.T, timing string, grantCents int64, opts ...ServerOption) *lagRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	clk := clock.NewFake(lagP0)
	r := &lagRig{t: t, db: db, clk: clk, srv: NewServer(db, clk, nil, opts...), timing: timing, custExt: "lag_cust"}
	tenantID := testutil.CreateTestTenant(t, db, "close lag "+timing)
	r.tenantID = tenantID
	r.auth = "Bearer " + createTestAPIKey(t, db, tenantID)

	meter := r.must(http.MethodPost, "/v1/meters", lagP0, map[string]any{
		"event_name": "calls", "name": "Calls", "unit": "calls", "aggregation": "sum",
	}, http.StatusCreated)
	r.meterID = meter["id"].(string)
	plan := func(code, interval string, base int64, meters []string) string {
		p := r.must(http.MethodPost, "/v1/plans", lagP0, map[string]any{
			"code": code, "name": code, "currency": "USD", "billing_interval": interval,
			"base_amount_cents": base, "base_bill_timing": timing, "prices": centPrices(meters),
		}, http.StatusCreated)
		return p["id"].(string)
	}
	r.planA = plan("plan_a", "monthly", 3000, []string{r.meterID})
	r.planB = plan("plan_b", "monthly", 6000, []string{r.meterID})
	r.planC = plan("plan_c", "monthly", 1000, []string{})
	cust := r.must(http.MethodPost, "/v1/customers", lagP0, map[string]any{
		"external_id": r.custExt, "display_name": "Lag Customer", "email": "lag@example.test",
	}, http.StatusCreated)
	r.custID = cust["id"].(string)
	if grantCents > 0 {
		r.must(http.MethodPost, "/v1/credits/grant", lagP0, map[string]any{
			"customer_id": r.custID, "currency": "USD", "amount_cents": grantCents, "description": "lag rig fixture",
		}, http.StatusCreated)
	}
	return r
}

// do serves one request at the instant `at`.
func (r *lagRig) do(method, path string, at time.Time, body any) (int, []byte) {
	r.t.Helper()
	r.clk.Set(at)
	return serveJSON(r.srv, r.auth, method, path, clock.WithEffectiveNow(context.Background(), at), body)
}

// serveJSON serves one JSON request through srv with the bearer auth, on ctx,
// and returns the status and the body.
func serveJSON(srv *Server, auth, method, path string, ctx context.Context, body any) (int, []byte) {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", auth)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func (r *lagRig) must(method, path string, at time.Time, body any, want int) map[string]any {
	r.t.Helper()
	code, raw := r.do(method, path, at, body)
	if code != want {
		r.t.Fatalf("%s %s at %v: %d %s, want %d", method, path, at, code, raw, want)
	}
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out
}

func (r *lagRig) sub() domain.Subscription {
	r.t.Helper()
	code, raw := r.do(http.MethodGet, "/v1/subscriptions/"+r.subID, r.clk.Now(context.Background()), nil)
	if code != http.StatusOK {
		r.t.Fatalf("get subscription: %d %s", code, raw)
	}
	var s domain.Subscription
	if err := json.Unmarshal(raw, &s); err != nil {
		r.t.Fatalf("decode subscription: %v", err)
	}
	return s
}

func (r *lagRig) ingest(ts time.Time, qty int64) {
	r.t.Helper()
	r.eventSeq++
	r.must(http.MethodPost, "/v1/usage-events", ts.Add(time.Minute), map[string]any{
		"external_customer_id": r.custExt, "event_name": "calls", "quantity": qty,
		"timestamp": ts.Format(time.RFC3339), "idempotency_key": fmt.Sprintf("lag-%d", r.eventSeq),
	}, http.StatusCreated)
}

func (r *lagRig) run(at time.Time) int {
	r.t.Helper()
	out := r.must(http.MethodPost, "/v1/billing/run", at, nil, http.StatusOK)
	n, _ := out["invoices_generated"].(float64)
	return int(n)
}

type lagLine struct {
	typ    string
	amount int64
	start  *time.Time
}

type lagInvoice struct {
	id, reason, status string
	start, end         time.Time
	subtotal           int64
	lines              []lagLine
}

func (i lagInvoice) sum(typ string) int64 {
	var n int64
	for _, l := range i.lines {
		if l.typ == typ {
			n += l.amount
		}
	}
	return n
}

// invoices reads the subscription's live invoices with their lines.
func (r *lagRig) invoices() []lagInvoice {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `SELECT id, billing_reason, status, billing_period_start, billing_period_end, subtotal_cents
		FROM invoices WHERE subscription_id = $1 AND status <> 'voided' ORDER BY billing_period_start, created_at`, r.subID)
	if err != nil {
		r.t.Fatalf("list invoices: %v", err)
	}
	var out []lagInvoice
	for rows.Next() {
		var i lagInvoice
		if err := rows.Scan(&i.id, &i.reason, &i.status, &i.start, &i.end, &i.subtotal); err != nil {
			r.t.Fatalf("scan invoice: %v", err)
		}
		out = append(out, i)
	}
	_ = rows.Close()
	for k := range out {
		lr, err := tx.QueryContext(ctx, `SELECT line_type, amount_cents, billing_period_start FROM invoice_line_items WHERE invoice_id = $1`, out[k].id)
		if err != nil {
			r.t.Fatalf("list lines: %v", err)
		}
		for lr.Next() {
			var l lagLine
			if err := lr.Scan(&l.typ, &l.amount, &l.start); err != nil {
				r.t.Fatalf("scan line: %v", err)
			}
			out[k].lines = append(out[k].lines, l)
		}
		_ = lr.Close()
	}
	return out
}

// invoice is the invoice as GET /v1/invoices/{id} returns it.
func (r *lagRig) invoice(invID string) map[string]any {
	r.t.Helper()
	return flowObj(r.must(http.MethodGet, "/v1/invoices/"+invID, r.clk.Now(r.t.Context()), nil, http.StatusOK), "invoice")
}

func (r *lagRig) logInvoices(invs []lagInvoice) {
	r.t.Helper()
	for _, i := range invs {
		r.t.Logf("invoice reason=%s status=%s [%s, %s) subtotal=%dc base=%dc usage=%dc",
			i.reason, i.status, i.start.Format("Jan 2 15:04"), i.end.Format("Jan 2 15:04"), i.subtotal, i.sum("base_fee"), i.sum("usage"))
	}
}

// cycleInvoice returns the one cycle invoice whose header starts at start.
func (r *lagRig) cycleInvoice(invs []lagInvoice, start time.Time) lagInvoice {
	r.t.Helper()
	var found []lagInvoice
	for _, i := range invs {
		if i.reason == string(domain.BillingReasonSubscriptionCycle) && i.start.Equal(start) {
			found = append(found, i)
		}
	}
	if len(found) != 1 {
		r.logInvoices(invs)
		r.t.Fatalf("%d cycle invoices headed at %v, want 1", len(found), start)
	}
	return found[0]
}

func (r *lagRig) creditBalance() int64 {
	r.t.Helper()
	out := r.must(http.MethodGet, "/v1/credits/balance/"+r.custID, r.clk.Now(context.Background()), nil, http.StatusOK)
	// One balance per currency (ADR-129); the rig bills in USD.
	for _, b := range flowList(out, "data") {
		if flowStr(b, "currency") == "USD" {
			return flowInt(b, "balance_cents")
		}
	}
	return 0
}

// wantAPIError checks an error answer: its status, its error code and a part
// of its message.
func wantAPIError(t *testing.T, code int, raw []byte, wantStatus int, wantCode, wantMsg string) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	if code != wantStatus || body.Error.Code != wantCode || !strings.Contains(body.Error.Message, wantMsg) {
		t.Fatalf("answer = %d %s, want %d with code %s and a message containing %q", code, raw, wantStatus, wantCode, wantMsg)
	}
}

// exec runs one fixture statement outside tenant scope.
func (r *lagRig) exec(query string, args ...any) {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	// Live, like the rig's API key: the livemode trigger stamps inserted rows
	// from this setting and refuses an insert without it.
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.livemode', 'on', true)`); err != nil {
		r.t.Fatalf("set livemode: %v", err)
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		r.t.Fatalf("fixture %q: %v", query, err)
	}
	if err := tx.Commit(); err != nil {
		r.t.Fatalf("commit fixture: %v", err)
	}
}

// --- D1: cancel schedule ------------------------------------------------------

// TestCloseLag_ScheduleCancelAtPeriodEnd_InGap: the operator schedules
// cancel-at-period-end two hours after B, before the billing run closed P0.
// "Period end" means the end of the period that is running, May's. The
// subscription must stay active through May, and May's prepaid base must be
// billed when P0 closes.
//
// Mutation seam: drop the pre-close from Service.ScheduleCancel → the close
// cancels the subscription retroactively at B and May is never billed.
func TestCloseLag_ScheduleCancelAtPeriodEnd_InGap(t *testing.T) {
	r := newLagRig(t, "in_advance", false)
	r.ingest(lagP0.AddDate(0, 0, 19), 100)
	r.ingest(lagB.Add(time.Hour), 50)

	r.must(http.MethodPost, "/v1/subscriptions/"+r.subID+"/schedule-cancel", lagB.Add(2*time.Hour), nil, http.StatusOK)
	r.run(lagB.Add(3 * time.Hour))

	s := r.sub()
	invs := r.invoices()
	r.logInvoices(invs)
	t.Logf("after the run: status=%s canceled_at=%v period=[%v, %v) cancel_at_period_end=%v", s.Status, s.CanceledAt, s.CurrentBillingPeriodStart, s.CurrentBillingPeriodEnd, s.CancelAtPeriodEnd)
	if s.Status != domain.SubscriptionActive || !s.CurrentBillingPeriodStart.Equal(lagB) || !s.CancelAtPeriodEnd {
		t.Errorf("status=%s period start=%v cancel_at_period_end=%v, want active in [May 1, Jun 1) and canceling at Jun 1", s.Status, s.CurrentBillingPeriodStart, s.CancelAtPeriodEnd)
	}
	may := r.cycleInvoice(invs, lagB)
	if may.sum("base_fee") != 3000 || may.sum("usage") != 100 {
		t.Errorf("P0's close (header [May 1, Jun 1)): base=%dc usage=%dc, want May's prepaid 3000c base and April's 100c usage", may.sum("base_fee"), may.sum("usage"))
	}
}

// TestCloseLag_ClearScheduledCancel_InGap: the subscription was scheduled to
// cancel at the end of April. Two hours after B the operator clears the
// schedule. The cancel took effect at B; a clear after B cannot undo it. The
// subscription is canceled at B and May is not billed.
func TestCloseLag_ClearScheduledCancel_InGap(t *testing.T) {
	r := newLagRig(t, "in_advance", false)
	r.must(http.MethodPost, "/v1/subscriptions/"+r.subID+"/schedule-cancel", lagP0.AddDate(0, 0, 9), nil, http.StatusOK)

	code, raw := r.do(http.MethodDelete, "/v1/subscriptions/"+r.subID+"/scheduled-cancel", lagB.Add(2*time.Hour), nil)
	// The answer must say the clear did not happen: a 200 would show the
	// operator "Scheduled cancellation cleared" for a cancel already in force.
	wantAPIError(t, code, raw, http.StatusConflict, "invalid_state", "already took effect")
	r.run(lagB.Add(3 * time.Hour))

	s := r.sub()
	invs := r.invoices()
	r.logInvoices(invs)
	if s.Status != domain.SubscriptionCanceled || s.CanceledAt == nil || !s.CanceledAt.Equal(lagB) {
		t.Errorf("status=%s canceled_at=%v, want canceled at B (%v): the schedule had already taken effect", s.Status, s.CanceledAt, lagB)
	}
	for _, i := range invs {
		if i.sum("base_fee") > 0 && !i.start.Before(lagB) {
			t.Errorf("May base billed (%dc on %s [%v, %v)) after a cancel that took effect at B", i.sum("base_fee"), i.reason, i.start, i.end)
		}
	}
}

// --- D1: collection pause -----------------------------------------------------

// TestCloseLag_PauseCollection_InGap: collection is paused two hours after B.
// April was not paused at its end, so its invoice is finalized for
// collection, not left as a draft.
func TestCloseLag_PauseCollection_InGap(t *testing.T) {
	r := newLagRig(t, "in_arrears", false)
	r.ingest(lagP0.AddDate(0, 0, 19), 100)
	r.must(http.MethodPut, "/v1/subscriptions/"+r.subID+"/pause-collection", lagB.Add(2*time.Hour), map[string]any{"behavior": "keep_as_draft"}, http.StatusOK)
	r.run(lagB.Add(3 * time.Hour))

	invs := r.invoices()
	r.logInvoices(invs)
	apr := r.cycleInvoice(invs, lagP0)
	if apr.status == string(domain.InvoiceDraft) {
		t.Errorf("April's invoice is %s, want finalized: collection was paused after April ended", apr.status)
	}
}

// TestCloseLag_ResumeCollection_InGap: collection was paused during April and
// is resumed two hours after B. April was paused at its end, so its invoice
// stays a draft and is not collected.
func TestCloseLag_ResumeCollection_InGap(t *testing.T) {
	r := newLagRig(t, "in_arrears", false)
	r.ingest(lagP0.AddDate(0, 0, 19), 100)
	r.must(http.MethodPut, "/v1/subscriptions/"+r.subID+"/pause-collection", lagP0.AddDate(0, 0, 9), map[string]any{"behavior": "keep_as_draft"}, http.StatusOK)
	r.must(http.MethodDelete, "/v1/subscriptions/"+r.subID+"/pause-collection", lagB.Add(2*time.Hour), nil, http.StatusOK)
	r.run(lagB.Add(3 * time.Hour))

	invs := r.invoices()
	r.logInvoices(invs)
	apr := r.cycleInvoice(invs, lagP0)
	if apr.status != string(domain.InvoiceDraft) {
		t.Errorf("April's invoice is %s, want draft: collection was paused when April ended", apr.status)
	}
}

// --- D1: plan changes ---------------------------------------------------------

// TestCloseLag_ScheduledPlanChange_InGap: two hours after B the operator
// schedules a change to plan B "at period end". The period running is May,
// so the change takes effect on Jun 1, and May's prepaid base is plan A's.
func TestCloseLag_ScheduledPlanChange_InGap(t *testing.T) {
	r := newLagRig(t, "in_advance", false)
	r.must(http.MethodPatch, "/v1/subscriptions/"+r.subID+"/items/"+r.itemA, lagB.Add(2*time.Hour),
		map[string]any{"new_plan_id": r.planB}, http.StatusOK)
	r.run(lagB.Add(3 * time.Hour))

	invs := r.invoices()
	r.logInvoices(invs)
	may := r.cycleInvoice(invs, lagB)
	if may.sum("base_fee") != 3000 {
		t.Errorf("May's prepaid base = %dc, want 3000c (plan A; the change was scheduled for the end of May)", may.sum("base_fee"))
	}
	s := r.sub()
	if it := s.Items[0]; it.PlanID != r.planA || it.PendingPlanEffectiveAt == nil || !it.PendingPlanEffectiveAt.Equal(lagP2) {
		t.Errorf("item plan=%s pending effective=%v, want plan A with the change pending at %v", it.PlanID, it.PendingPlanEffectiveAt, lagP2)
	}
}

// TestCloseLag_CancelPendingPlanChange_InGap: a change to plan B was scheduled
// in April for the end of April. Two hours after B the operator cancels the
// pending change. It took effect at B; May is billed on plan B.
func TestCloseLag_CancelPendingPlanChange_InGap(t *testing.T) {
	r := newLagRig(t, "in_advance", false)
	r.must(http.MethodPatch, "/v1/subscriptions/"+r.subID+"/items/"+r.itemA, lagP0.AddDate(0, 0, 9),
		map[string]any{"new_plan_id": r.planB}, http.StatusOK)
	code, raw := r.do(http.MethodDelete, "/v1/subscriptions/"+r.subID+"/items/"+r.itemA+"/pending-change", lagB.Add(2*time.Hour), nil)
	wantAPIError(t, code, raw, http.StatusConflict, "invalid_state", "already took effect")
	r.run(lagB.Add(3 * time.Hour))

	invs := r.invoices()
	r.logInvoices(invs)
	may := r.cycleInvoice(invs, lagB)
	if may.sum("base_fee") != 6000 {
		t.Errorf("May's prepaid base = %dc, want 6000c (plan B; the change took effect at B)", may.sum("base_fee"))
	}
}

// TestCloseLag_PlanChangeWhileBillingFails_Refused: P0 ended and its close
// fails (the tenant's net terms are negative). A plan change in the gap is
// refused with 409 unbilled_period, and nothing is scheduled: acting on the
// ended period would decide what its close bills.
func TestCloseLag_PlanChangeWhileBillingFails_Refused(t *testing.T) {
	r := newLagRig(t, "in_advance", false)
	r.exec(`UPDATE tenant_settings SET net_payment_terms = -1 WHERE tenant_id = (SELECT tenant_id FROM subscriptions WHERE id = $1)`, r.subID)
	code, raw := r.do(http.MethodPatch, "/v1/subscriptions/"+r.subID+"/items/"+r.itemA, lagB.Add(time.Hour), map[string]any{"new_plan_id": r.planB})
	wantAPIError(t, code, raw, http.StatusConflict, "unbilled_period", "not invoiced yet")
	s := r.sub()
	if !s.CurrentBillingPeriodStart.Equal(lagP0) {
		t.Fatalf("after the refusal: period start=%v, want Apr 1", s.CurrentBillingPeriodStart)
	}
	if it := s.Items[0]; it.PlanID != r.planA || it.PendingPlanID != "" {
		t.Errorf("item plan=%s pending=%q, want plan A and nothing scheduled", it.PlanID, it.PendingPlanID)
	}
	if s.BillingFailure == nil {
		t.Errorf("billing failure not saved; want the refused write's attempt recorded")
	}
	for _, i := range r.invoices() {
		if i.reason != string(domain.BillingReasonSubscriptionCreate) {
			t.Errorf("invoice %s [%v, %v) written by a refused write", i.reason, i.start, i.end)
		}
	}
}

// TestCloseLag_NoItemsFailure_WriteNotRefused: the close of P0 fails because
// the subscription has no items. A write in the gap is not refused with
// unbilled_period: with nothing to bill, there is nothing on the ended period
// it could change.
//
// Mutation seam: drop the no-items exemption from CloseEndedPeriodFirst → the
// pause answers 409 unbilled_period.
func TestCloseLag_NoItemsFailure_WriteNotRefused(t *testing.T) {
	r := newLagRig(t, "in_arrears", false)
	r.ingest(lagP0.AddDate(0, 0, 19), 100)
	r.exec(`UPDATE subscription_items SET deleted_at = $1 WHERE id = $2`, lagP0.AddDate(0, 0, 1), r.itemA)

	if code, raw := r.do(http.MethodPost, "/v1/billing/run", lagB.Add(time.Hour), nil); code != http.StatusPartialContent {
		t.Fatalf("billing run with no items: %d %s, want 206 with the failure", code, raw)
	}
	if f := r.sub().BillingFailure; f == nil {
		t.Fatal("billing failure not saved, want the no-items failure")
	}

	r.must(http.MethodPut, "/v1/subscriptions/"+r.subID+"/pause-collection", lagB.Add(2*time.Hour),
		map[string]any{"behavior": "keep_as_draft"}, http.StatusOK)
}
