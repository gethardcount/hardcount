package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A subscription is on one plan. These tests drive the routes that name it
// through the real server (the close-lag rig): the create takes plan_id, a
// read carries plan_id and the scheduled change, and the plan changes through
// POST schedule-plan-change and DELETE scheduled-plan-change. The 404s of the
// item routes these replace are in TestRemovedRoutes.

// subAuditRow is one audit_log row of a subscription.
type subAuditRow struct {
	action   string
	metadata map[string]any
}

// subAudit reads the subscription's audit rows, oldest first, outside
// row-level security.
func (r *lagRig) subAudit(subID string) []subAuditRow {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `SELECT action, metadata FROM audit_log
		WHERE resource_type = 'subscription' AND resource_id = $1 ORDER BY created_at, id`, subID)
	if err != nil {
		r.t.Fatalf("read audit rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []subAuditRow
	for rows.Next() {
		var row subAuditRow
		var raw []byte
		if err := rows.Scan(&row.action, &raw); err != nil {
			r.t.Fatalf("scan audit row: %v", err)
		}
		if err := json.Unmarshal(raw, &row.metadata); err != nil {
			r.t.Fatalf("decode audit metadata: %v", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatalf("read audit rows: %v", err)
	}
	return out
}

// subEvents reads the webhook events of eventType queued for the
// subscription, oldest first.
func (r *lagRig) subEvents(subID, eventType string) []outboxEvent {
	r.t.Helper()
	var out []outboxEvent
	for _, ev := range outboxEvents(r.t, r.db, r.tenantID) {
		if ev.Type == eventType && flowStr(ev.Data, "subscription", "id") == subID {
			out = append(out, ev)
		}
	}
	return out
}

// errParam reads the param of an error answer.
func errParam(raw []byte) string {
	var body struct {
		Error struct {
			Param string `json:"param"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	return body.Error.Param
}

// wantPlanFields fails unless sub (a subscription as the API sends it) is on
// planID with pendingID scheduled for pendingAt, and carries no items. An
// empty pendingID wants neither pending field.
func wantPlanFields(t *testing.T, what string, sub map[string]any, planID, pendingID string, pendingAt time.Time) {
	t.Helper()
	if got := flowStr(sub, "plan_id"); got != planID {
		t.Errorf("%s: plan_id = %q, want %q", what, got, planID)
	}
	if v, ok := sub["items"]; ok {
		t.Errorf("%s: carries items %v, want none", what, v)
	}
	if pendingID == "" {
		for _, k := range []string{"pending_plan_id", "pending_plan_effective_at"} {
			if v, ok := sub[k]; ok {
				t.Errorf("%s: %s = %v, want it left out with no change scheduled", what, k, v)
			}
		}
		return
	}
	if got := flowStr(sub, "pending_plan_id"); got != pendingID {
		t.Errorf("%s: pending_plan_id = %q, want %q", what, got, pendingID)
	}
	at, err := time.Parse(time.RFC3339, flowStr(sub, "pending_plan_effective_at"))
	if err != nil || !at.Equal(pendingAt) {
		t.Errorf("%s: pending_plan_effective_at = %v, want %v", what, sub["pending_plan_effective_at"], pendingAt)
	}
}

// TestE2E_SubscriptionCreate_TakesPlanIDNotItems: the create takes the plan
// as plan_id. A body with items, the earlier shape, is a 422 naming items
// even beside a plan_id, so a client still sending items learns it at once
// instead of getting a subscription on part of what it asked for; a body
// with neither is a 422 naming plan_id. Nothing is written for a refused
// create. The accepted create answers the subscription on its plan, with no
// items, and opens one billing interval on that plan.
func TestE2E_SubscriptionCreate_TakesPlanIDNotItems(t *testing.T) {
	r := newLagRigBare(t, "in_advance", 0)
	body := func(code string, extra map[string]any) map[string]any {
		b := map[string]any{"code": code, "display_name": code, "customer_id": r.custID}
		for k, v := range extra {
			b[k] = v
		}
		return b
	}
	refused := []struct {
		name, param string
		body        map[string]any
	}{
		{"items alone", "items", body("items-alone", map[string]any{
			"items": []map[string]any{{"plan_id": r.planA}},
		})},
		{"items beside plan_id", "items", body("items-and-plan", map[string]any{
			"plan_id": r.planA, "items": []map[string]any{{"plan_id": r.planC}},
		})},
		{"no plan", "plan_id", body("no-plan", nil)},
	}
	for _, tc := range refused {
		code, raw := r.do(http.MethodPost, "/v1/subscriptions", lagP0, tc.body)
		if code != http.StatusUnprocessableEntity || errParam(raw) != tc.param {
			t.Errorf("%s: %d %s, want 422 naming %s", tc.name, code, raw, tc.param)
		}
	}
	if subs, invs := r.customerCounts(); subs != 0 || invs != 0 {
		t.Fatalf("refused creates wrote %d subscriptions and %d invoices, want none", subs, invs)
	}

	sub := r.must(http.MethodPost, "/v1/subscriptions", lagP0, body("on-plan-a", map[string]any{"plan_id": r.planA}), http.StatusCreated)
	wantPlanFields(t, "create answer", sub, r.planA, "", time.Time{})
	subID := flowStr(sub, "id")
	if n := flowCount(t, r.db, `SELECT count(*) FROM billing_intervals
		WHERE subscription_id = $1 AND plan_id = $2 AND starts_at = $3 AND ends_at IS NULL`, subID, r.planA, lagP0); n != 1 {
		t.Errorf("billing intervals open on plan_a from %v: %d, want 1", lagP0, n)
	}
	if n := flowCount(t, r.db, `SELECT count(*) FROM billing_intervals WHERE subscription_id = $1`, subID); n != 1 {
		t.Errorf("billing intervals: %d, want 1", n)
	}
}

// TestE2E_SubscriptionRead_CarriesThePlanNotItems: GET of one subscription
// and the list carry plan_id, no items, and the scheduled change as
// pending_plan_id and pending_plan_effective_at (the period end) once one is
// scheduled. With no change scheduled both pending fields are left out.
func TestE2E_SubscriptionRead_CarriesThePlanNotItems(t *testing.T) {
	r := newLagRig(t, "in_advance")
	at := lagP0.Add(5 * 24 * time.Hour)
	listed := func() map[string]any {
		t.Helper()
		page := r.must(http.MethodGet, "/v1/subscriptions?customer_id="+r.custID, at, nil, http.StatusOK)
		data := flowList(page, "data")
		if len(data) != 1 {
			t.Fatalf("list: %d subscriptions, want 1", len(data))
		}
		return data[0]
	}
	get := func() map[string]any {
		t.Helper()
		return r.must(http.MethodGet, "/v1/subscriptions/"+r.subID, at, nil, http.StatusOK)
	}

	wantPlanFields(t, "GET before the schedule", get(), r.planA, "", time.Time{})
	wantPlanFields(t, "list before the schedule", listed(), r.planA, "", time.Time{})

	r.must(http.MethodPost, "/v1/subscriptions/"+r.subID+"/schedule-plan-change", at, map[string]any{"plan_id": r.planB}, http.StatusOK)
	wantPlanFields(t, "GET after the schedule", get(), r.planA, r.planB, lagB)
	wantPlanFields(t, "list after the schedule", listed(), r.planA, r.planB, lagB)
}

// TestE2E_SubscriptionPlanChange_ScheduleAndClear: POST schedule-plan-change
// answers 200 with the subscription, still on its plan, with the change
// pending for the period end. It writes one audit row (the plan change, from
// the old plan to the new one, landing at the period end) and queues one
// subscription.pending_change.scheduled event; neither names an item. DELETE
// scheduled-plan-change answers 200 with the subscription and no change
// pending, writes one audit row and queues one
// subscription.pending_change.canceled event. A second DELETE, with nothing
// to cancel, answers 200 and writes and queues nothing.
func TestE2E_SubscriptionPlanChange_ScheduleAndClear(t *testing.T) {
	r := newLagRig(t, "in_advance")
	at := lagP0.Add(5 * 24 * time.Hour)
	base := "/v1/subscriptions/" + r.subID
	audit := len(r.subAudit(r.subID))

	// newAudit returns the audit rows written since the last call.
	newAudit := func() []subAuditRow {
		t.Helper()
		all := r.subAudit(r.subID)
		fresh := all[audit:]
		audit = len(all)
		return fresh
	}
	// noItem fails when an audit row or event names an item.
	noItem := func(what string, m map[string]any) {
		t.Helper()
		for _, k := range []string{"item_id", "items"} {
			if v, ok := m[k]; ok {
				t.Errorf("%s carries %s = %v", what, k, v)
			}
		}
	}

	scheduled := r.must(http.MethodPost, base+"/schedule-plan-change", at, map[string]any{"plan_id": r.planB}, http.StatusOK)
	if flowStr(scheduled, "id") != r.subID {
		t.Fatalf("schedule answer is subscription %v, want %s", scheduled["id"], r.subID)
	}
	wantPlanFields(t, "schedule answer", scheduled, r.planA, r.planB, lagB)
	rows := newAudit()
	if len(rows) != 1 {
		t.Fatalf("schedule audit rows = %v, want 1", rows)
	}
	if rows[0].action != domain.AuditActionSubscriptionPlanChange || rows[0].metadata["action"] != domain.SubAuditPlanChangeScheduled ||
		rows[0].metadata["old_plan_id"] != r.planA || rows[0].metadata["new_plan_id"] != r.planB {
		t.Errorf("schedule audit row = %s %v, want %s with action %s, old_plan_id %s and new_plan_id %s",
			rows[0].action, rows[0].metadata, domain.AuditActionSubscriptionPlanChange, domain.SubAuditPlanChangeScheduled, r.planA, r.planB)
	}
	if eff, err := time.Parse(time.RFC3339, flowStr(rows[0].metadata, "effective_at")); err != nil || !eff.Equal(lagB) {
		t.Errorf("schedule audit row effective_at = %v, want the period end %v", rows[0].metadata["effective_at"], lagB)
	}
	noItem("schedule audit row", rows[0].metadata)
	evs := r.subEvents(r.subID, domain.EventSubscriptionPendingChangeScheduled)
	if len(evs) != 1 {
		t.Fatalf("subscription.pending_change.scheduled events = %d, want 1", len(evs))
	}
	if len(evs[0].Data) != 1 {
		t.Errorf("subscription.pending_change.scheduled data = %v, want the subscription alone", evs[0].Data)
	}
	noItem("subscription.pending_change.scheduled", evs[0].Data)
	wantPlanFields(t, "subscription.pending_change.scheduled subscription", flowObj(evs[0].Data, "subscription"), r.planA, r.planB, lagB)

	cleared := r.must(http.MethodDelete, base+"/scheduled-plan-change", at.Add(time.Hour), nil, http.StatusOK)
	wantPlanFields(t, "clear answer", cleared, r.planA, "", time.Time{})
	rows = newAudit()
	if len(rows) != 1 {
		t.Fatalf("clear audit rows = %v, want 1", rows)
	}
	if rows[0].action != domain.AuditActionUpdate || rows[0].metadata["action"] != domain.SubAuditPendingPlanChangeCanceled || len(rows[0].metadata) != 1 {
		t.Errorf("clear audit row = %s %v, want %s with only action %s", rows[0].action, rows[0].metadata, domain.AuditActionUpdate, domain.SubAuditPendingPlanChangeCanceled)
	}
	evs = r.subEvents(r.subID, domain.EventSubscriptionPendingChangeCanceled)
	if len(evs) != 1 {
		t.Fatalf("subscription.pending_change.canceled events = %d, want 1", len(evs))
	}
	if len(evs[0].Data) != 1 {
		t.Errorf("subscription.pending_change.canceled data = %v, want the subscription alone", evs[0].Data)
	}
	noItem("subscription.pending_change.canceled", evs[0].Data)
	wantPlanFields(t, "subscription.pending_change.canceled subscription", flowObj(evs[0].Data, "subscription"), r.planA, "", time.Time{})

	again := r.must(http.MethodDelete, base+"/scheduled-plan-change", at.Add(2*time.Hour), nil, http.StatusOK)
	wantPlanFields(t, "second clear answer", again, r.planA, "", time.Time{})
	if rows := newAudit(); len(rows) != 0 {
		t.Errorf("second clear audit rows = %v, want none", rows)
	}
	if n := len(r.subEvents(r.subID, domain.EventSubscriptionPendingChangeCanceled)); n != 1 {
		t.Errorf("subscription.pending_change.canceled events after the second clear = %d, want 1", n)
	}
}

// TestE2E_SchedulePlanChange_RefusesWhatItDoesNotTake: the route takes
// plan_id alone. The earlier item route's keys (new_plan_id, immediate) are
// 422s naming the key, a body with no plan is a 422 naming plan_id, and so are
// the plan the subscription is on and a plan with another billing timing. Each
// refusal leaves nothing scheduled, writes no audit row and queues no event.
func TestE2E_SchedulePlanChange_RefusesWhatItDoesNotTake(t *testing.T) {
	for timing, other := range map[string]string{"in_advance": "in_arrears", "in_arrears": "in_advance"} {
		t.Run(timing, func(t *testing.T) { refusesWhatItDoesNotTake(t, timing, other) })
	}
}

func refusesWhatItDoesNotTake(t *testing.T, timing, other string) {
	r := newLagRig(t, timing)
	at := lagP0.Add(5 * 24 * time.Hour)
	otherTiming := r.must(http.MethodPost, "/v1/plans", at, map[string]any{
		"code": "other-timing", "name": "Other timing", "currency": "USD", "billing_interval": "monthly",
		"base_amount_cents": 2000, "base_bill_timing": other, "prices": []map[string]any{},
	}, http.StatusCreated)["id"]
	// The message names the plan that bills at the start of each period.
	timingMessage := "This subscription's plan bills its base fee at the start of each period, and the new plan doesn't."
	if other == "in_advance" {
		timingMessage = "The new plan bills its base fee at the start of each period, and this subscription's plan doesn't."
	}
	audit := len(r.subAudit(r.subID))
	cases := []struct {
		name, param, begins string
		body                map[string]any
	}{
		{"new_plan_id", "new_plan_id", "", map[string]any{"new_plan_id": r.planB}},
		{"immediate", "immediate", "", map[string]any{"plan_id": r.planB, "immediate": true}},
		{"no plan", "plan_id", "", map[string]any{}},
		{"the same plan", "plan_id", "", map[string]any{"plan_id": r.planA}},
		{"another billing timing", "plan_id", timingMessage, map[string]any{"plan_id": otherTiming}},
	}
	for _, tc := range cases {
		code, raw := r.do(http.MethodPost, "/v1/subscriptions/"+r.subID+"/schedule-plan-change", at, tc.body)
		if code != http.StatusUnprocessableEntity || errParam(raw) != tc.param {
			t.Errorf("%s: %d %s, want 422 naming %s", tc.name, code, raw, tc.param)
		}
		if !strings.Contains(string(raw), `"message":"`+tc.begins) {
			t.Errorf("%s: %s, want a message that begins %q", tc.name, raw, tc.begins)
		}
	}
	wantPlanFields(t, "GET after the refusals", r.must(http.MethodGet, "/v1/subscriptions/"+r.subID, at, nil, http.StatusOK), r.planA, "", time.Time{})
	if n := len(r.subAudit(r.subID)); n != audit {
		t.Errorf("audit rows after the refusals = %d, want %d", n, audit)
	}
	if n := len(r.subEvents(r.subID, domain.EventSubscriptionPendingChangeScheduled)); n != 0 {
		t.Errorf("subscription.pending_change.scheduled events after the refusals = %d, want 0", n)
	}
}

// TestE2E_SchedulePlanChange_RefusedWhenTheTimingIsEditedBesideIt: a change is
// refused when the new plan's billing timing is edited beside it. Accepted,
// the close that applied it failed on every run: the invoice for its usage had
// the period of the base fee's invoice.
func TestE2E_SchedulePlanChange_RefusedWhenTheTimingIsEditedBesideIt(t *testing.T) {
	r := newPPRig(t, "timing race")
	ctx := context.Background()
	admin := testutil.AdminPool(t)
	calls := r.meter("calls", "sum")
	from, prices := r.shapePlan("from", "monthly", 1000, "in_advance", perUnit(calls, "10", nil))
	to, _ := r.shapePlan("to", "monthly", 2000, "in_advance")
	sub, p0, p1 := r.subscribe(time.Time{}, r.customer("tr-cus"), from)
	r.ingest(time.Time{}, "tr-cus", "calls", 10, recent(p0), nil)

	// Raw SQL, locked as pricing's UpdatePlan locks: the edit must commit while
	// the change's write waits for the plan.
	edit := hold(t, admin, `SELECT 1 FROM plans WHERE id = $1 FOR UPDATE`, to)
	if _, err := edit.tx.Exec(`UPDATE plans SET base_bill_timing = 'in_arrears' WHERE id = $1`, to); err != nil {
		t.Fatal(err)
	}
	schedule := r.async(http.MethodPost, "/v1/subscriptions/"+sub+"/schedule-plan-change", map[string]any{"plan_id": to})
	testutil.WaitForLockWaiter(t, ctx, admin, "SET pending_plan_id = $1")
	if err := edit.tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got := wait(t, "schedule", schedule)
	if got.code != http.StatusUnprocessableEntity || flowStr(got.body, "error", "param") != "plan_id" {
		t.Errorf("schedule: %d %s, want 422 on plan_id", got.code, got.raw)
	}

	// The close bills the usage and the next period's base fee, on the plan the
	// subscription has.
	r.run(p1.Add(time.Hour))
	wantLines(t, "the close", r.cycle(sub, p1), names(prices[0], "calls"), `
base_fee "from - base fee" amount=1000
usage "calls (units)" qty=10 amount=100 price=calls`)
}
