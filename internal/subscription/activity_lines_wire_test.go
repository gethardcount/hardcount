package subscription

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
)

// TestActivityLines_SubscriptionWire asserts the subscription timeline's rows
// as the dashboard receives them (ADR-128): a `line` on every row, keyed by
// its audit row, with the actor from that row; and description / detail /
// detail_timestamp / error / status filled from it. Rows only an earlier
// release wrote read as one line, and the facts they carry, such as a raw Go
// error or a time, stay in the audit entry.
func TestActivityLines_SubscriptionWire(t *testing.T) {
	tenantID := "t1"
	store := newMemStore()
	subID := seedSub(t, store, tenantID, "cus_1", "plan_a")

	base := time.Date(2026, 10, 19, 5, 3, 0, 0, time.UTC)

	type row struct {
		id, action, actorType, actorName string
		meta                             map[string]any
	}
	// The audit store returns newest first; rows are listed oldest first here
	// and reversed below.
	rows := []row{
		{"aud_created", domain.AuditActionCreate, "api_key", "billing-sync", map[string]any{"customer_id": "cus_1"}},
		{"aud_retried", domain.AuditActionUpdate, "user", "alice@example.com", map[string]any{
			"action": domain.SubAuditBillingRetried, "attempts_before": float64(2)}},
		{"aud_cancel_sched", domain.AuditActionUpdate, "user", "alice@example.com", map[string]any{
			"action": "cancel_scheduled", "cancel_at_period_end": true, "cancel_effective_at": "2026-11-19T05:03:00Z"}},
		{"aud_proration_failed", "subscription.proration_failed", "user", "alice@example.com", map[string]any{
			"change_type": "add", "plan_id": "plan_b", "error": "pq: deadlock detected in proration insert"}},
		{"aud_below_zero", domain.AuditActionSubscriptionNetNegativeUsage, "system", "", map[string]any{
			"meters": []any{map[string]any{"meter_id": "mtr_1", "event_name": "api_calls", "meter_name": "API calls", "quantity": "-120"}}}},
		{"aud_canceled", domain.AuditActionCancel, "system", "", map[string]any{
			"canceled_by": "schedule"}},
		{"aud_unknown", "subscription.some_future_action", "system", "", map[string]any{}},
	}
	entries := make([]domain.AuditEntry, 0, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		r := rows[i]
		entries = append(entries, domain.AuditEntry{
			ID: r.id, Action: r.action, ResourceType: "subscription", ResourceID: subID,
			ActorType: r.actorType, ActorName: r.actorName, Metadata: r.meta,
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
		})
	}

	h := NewHandler(NewService(store, nil))
	h.SetAuditLogger(&auditRecorderMock{entries: entries, total: len(entries)})
	rr := httptest.NewRecorder()
	h.activityTimeline(rr, timelineRequest(auth.WithTenantID(context.Background(), tenantID), subID))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	byID := map[string]map[string]any{}
	for _, e := range resp.Events {
		l, ok := e["line"].(map[string]any)
		if !ok {
			t.Fatalf("row %v (%v) has no line", e["event_type"], e["description"])
		}
		byID[str(l["id"])] = e
	}
	if len(byID) != len(rows) {
		t.Fatalf("%d rows with a line keyed by its audit row, want %d", len(byID), len(rows))
	}

	type want struct {
		title, status, detail, detailTS, problem string
		actor                                    string // kind/name
	}
	cases := map[string]want{
		"aud_created":          {title: "Subscription created", status: "neutral", actor: "api_key/billing-sync"},
		"aud_retried":          {title: "Billing retried", status: "neutral", detail: "After 2 failed tries", actor: "person/alice@example.com"},
		"aud_cancel_sched":     {title: "Recorded in an earlier release", status: "neutral", actor: "person/alice@example.com"},
		"aud_proration_failed": {title: "Recorded in an earlier release", status: "neutral", actor: "person/alice@example.com"},
		"aud_below_zero": {title: "Usage below zero billed as zero", status: "warning", detail: "API calls -120",
			problem: "Usage corrections were larger than the usage they offset. If an earlier invoice billed that usage, grant the customer that amount as credit.",
			actor:   "automatic/"},
		"aud_canceled": {title: "Subscription canceled", status: "neutral", detail: "Scheduled cancellation", actor: "automatic/"},
		"aud_unknown":  {title: "Subscription changed", status: "neutral", actor: "automatic/"},
	}
	for id, w := range cases {
		e := byID[id]
		if e == nil {
			t.Errorf("%s: no row", id)
			continue
		}
		l := e["line"].(map[string]any)
		if got := str(l["title"]); got != w.title {
			t.Errorf("%s: line title %q, want %q", id, got, w.title)
		}
		if got := str(e["description"]); got != w.title {
			t.Errorf("%s: description %q, want the line's title %q", id, got, w.title)
		}
		if got := str(e["status"]); got != w.status {
			t.Errorf("%s: status %q, want %q", id, got, w.status)
		}
		if got := str(e["detail"]); got != w.detail {
			t.Errorf("%s: detail %q, want %q", id, got, w.detail)
		}
		if got := str(e["detail_timestamp"]); got != w.detailTS {
			t.Errorf("%s: detail_timestamp %q, want %q", id, got, w.detailTS)
		}
		if got := str(e["error"]); got != w.problem {
			t.Errorf("%s: error %q, want %q", id, got, w.problem)
		}
		if got := str(l["problem"]); got != w.problem {
			t.Errorf("%s: line problem %q, want %q", id, got, w.problem)
		}
		a, _ := l["actor"].(map[string]any)
		if got := str(a["kind"]) + "/" + str(a["name"]); got != w.actor {
			t.Errorf("%s: line actor %q, want %q", id, got, w.actor)
		}
	}

	// No raw Go error, amount in cents or event name reaches the timeline.
	body := rr.Body.String()
	for _, raw := range []string{"pq: deadlock", "¢", "api_calls"} {
		if strings.Contains(body, raw) {
			t.Errorf("the timeline response carries %q", raw)
		}
	}

	// A row is dated at its audit row's created_at.
	created := byID["aud_created"]["line"].(map[string]any)
	if got := str(created["occurred_at"]); got != base.Format(time.RFC3339) {
		t.Errorf("row occurred_at %q, want %s", got, base.Format(time.RFC3339))
	}
	for _, e := range resp.Events {
		l := e["line"].(map[string]any)
		if tone := str(l["tone"]); tone != "neutral" && tone != "success" && tone != "warning" && tone != "failure" {
			t.Errorf("row %v has tone %q", l["id"], tone)
		}
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}
