package subscription

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
)

// capturingAudit records audit Log calls so a test can assert what a handler
// wrote, without a real DB. Satisfies auditRecorder. It keeps no instant: the
// real writer stores created_at from the wall clock, not from ctx.
type capturingAudit struct {
	entries []capturedAudit
}

type capturedAudit struct {
	action string
	meta   map[string]any
}

func (c *capturingAudit) Log(_ context.Context, _, action, _, _, _ string, metadata map[string]any) error {
	c.entries = append(c.entries, capturedAudit{action: action, meta: metadata})
	return nil
}

func (c *capturingAudit) Query(_ context.Context, _ string, _ audit.QueryFilter) ([]domain.AuditEntry, int, error) {
	return nil, 0, nil
}

func (c *capturingAudit) firstOf(action string) (capturedAudit, bool) {
	for _, e := range c.entries {
		if e.action == action {
			return e, true
		}
	}
	return capturedAudit{}, false
}

func (c *capturingAudit) actions() []string {
	out := make([]string, 0, len(c.entries))
	for _, e := range c.entries {
		out = append(out, e.action)
	}
	return out
}

// A plan change scheduled for renewal names the plan it changes from: its
// line reads "Basic → Pro at renewal on <date>" (S-17), not "at renewal on
// <date>" with no plans. The item keeps its plan until the boundary, so the
// old plan is the plan the item still has after the change.
func TestHandler_UpdateItem_ScheduledPlanChangeAuditNamesBothPlans(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"

	store := newMemStore()
	subID, itemID := seedSubWithItem(t, store, tenantID, "cus_1", "plan_old")

	svc := NewService(store, nil)
	svc.SetPlanReader(&plansMock{plans: map[string]domain.Plan{
		"plan_old": {ID: "plan_old", Name: "Basic", BaseAmountCents: 1000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
		"plan_new": {ID: "plan_new", Name: "Pro", BaseAmountCents: 3000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
	}})
	h := NewHandler(svc)
	rec := &capturingAudit{}
	h.SetAuditLogger(rec)

	body, _ := json.Marshal(PlanChangeInput{NewPlanID: "plan_new"})
	req := updateItemURL(auth.WithTenantID(ctx, tenantID), subID, itemID, body)
	rr := httptest.NewRecorder()
	h.updateItem(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200. body=%s", rr.Code, rr.Body.String())
	}

	entry, ok := rec.firstOf(domain.AuditActionSubscriptionItemUpdated)
	if !ok {
		t.Fatalf("expected a subscription.item_updated audit row; got actions=%v", rec.actions())
	}
	if entry.meta["old_plan_id"] != "plan_old" || entry.meta["new_plan_id"] != "plan_new" {
		t.Errorf("old_plan_id, new_plan_id: got %v, %v; want plan_old, plan_new", entry.meta["old_plan_id"], entry.meta["new_plan_id"])
	}
	effectiveAt, ok := entry.meta["effective_at"].(time.Time)
	if !ok {
		t.Fatalf("effective_at: got %T %v, want the boundary the change lands on", entry.meta["effective_at"], entry.meta["effective_at"])
	}

	l := describeSubscriptionAction(entry.action, entry.meta, lineLabels{plans: map[string]string{"plan_old": "Basic", "plan_new": "Pro"}})
	if l.Title != "Plan change scheduled" {
		t.Errorf("title: got %q, want Plan change scheduled", l.Title)
	}
	if got, ts := legacyDetail(l); got != "Basic → Pro at renewal on" || ts != effectiveAt.UTC().Format(time.RFC3339) {
		t.Errorf("detail: got %q, %q; want %q, %q", got, ts, "Basic → Pro at renewal on", effectiveAt.UTC().Format(time.RFC3339))
	}
}
