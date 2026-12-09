package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/domain"
)

// changingIntervals reads billing intervals from the store, and first runs
// change, while change is set. A cancel reads them when it is planned.
type changingIntervals struct {
	billing.IntervalSnapshotter
	mu sync.Mutex
	// change runs inside each read with the call's context; nil runs
	// nothing.
	change func(ctx context.Context)
}

func (c *changingIntervals) ListPlanIntervals(ctx context.Context, tenantID, subscriptionID string) ([]domain.PlanInterval, error) {
	c.mu.Lock()
	change := c.change
	c.mu.Unlock()
	if change != nil {
		change(ctx)
	}
	return c.IntervalSnapshotter.ListPlanIntervals(ctx, tenantID, subscriptionID)
}

func (c *changingIntervals) set(change func(ctx context.Context)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.change = change
}

// TestCancel_PeriodClosedWhilePriced_Answers409: an immediate cancel through
// the API (DELETE /v1/customers/{id}/plan) whose period the billing run
// closes while the cancel is planned (ADR-139). The cancel's
// compare-and-set finds the period moved and writes nothing; its second
// attempt finds a period that starts after the cancel instant and plans
// nothing. The cancel answers 409 concurrent_change: the subscription is not
// canceled, and the cancel wrote no invoice, credit note,
// subscription.canceled or cancel audit row. The same request, sent later,
// cancels.
//
// Mutation: drop the ErrPeriodMoved mapping in the plan handler → a 500.
func TestCancel_PeriodClosedWhilePriced_Answers409(t *testing.T) {
	r := newLagRig(t)
	cancelAt := lagP0.Add(15 * 24 * time.Hour)
	runAt := lagB.Add(time.Hour)
	path := "/v1/customers/" + r.custID + "/plan"
	r.ingest(lagP0.AddDate(0, 0, 3), 150)

	reads := &changingIntervals{IntervalSnapshotter: r.srv.subStore}
	r.srv.BillingEngine.SetIntervalReader(reads)
	var moveErrs []error
	priced, moving := 0, false
	reads.set(func(ctx context.Context) {
		if moving {
			return // a read of the close itself
		}
		priced++
		moving = true
		defer func() { moving = false }()
		if priced == 1 {
			if code, raw := r.do(http.MethodPost, "/v1/billing/run", runAt, nil); code != http.StatusOK {
				moveErrs = append(moveErrs, fmt.Errorf("billing run while the cancel was priced: %d %s", code, raw))
			}
		}
	})

	code, raw := r.do(http.MethodDelete, path, cancelAt, nil)
	for _, err := range moveErrs {
		t.Error(err)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	if code != http.StatusConflict || env.Error.Code != "concurrent_change" {
		t.Fatalf("cancel whose period was closed while it was priced: %d %s, want 409 concurrent_change from the handler", code, raw)
	}
	if priced == 0 {
		t.Fatal("the cancel read no billing intervals, so the billing run never ran while it was planned")
	}
	if s := r.sub(); s.CurrentBillingPeriodStart == nil || !s.CurrentBillingPeriodStart.Equal(lagB) {
		t.Fatalf("after the run: period start %v, want %v", s.CurrentBillingPeriodStart, lagB)
	}
	if s := r.sub(); s.Status != domain.SubscriptionActive {
		t.Fatalf("after the 409: subscription %s, want active", s.Status)
	}
	wrote := map[string]int{
		"final invoices": flowCount(t, r.db, `SELECT count(*) FROM invoices
			WHERE subscription_id = $1 AND billing_reason = $2`, r.subID, domain.BillingReasonSubscriptionCancel),
		"credit notes": flowCount(t, r.db, `SELECT count(*) FROM credit_notes WHERE tenant_id = $1`, r.tenantID),
		"subscription.canceled events": flowCount(t, r.db, `SELECT count(*) FROM webhook_outbox
			WHERE event_type = $1 AND payload->'subscription'->>'id' = $2`, domain.EventSubscriptionCanceled, r.subID),
		"cancel audit rows": flowCount(t, r.db, `SELECT count(*) FROM audit_log
			WHERE action = $1 AND resource_id = $2`, domain.AuditActionCancel, r.subID),
	}
	for what, n := range wrote {
		if n != 0 {
			t.Errorf("after the 409: %d %s, want 0", n, what)
		}
	}

	reads.set(nil)
	r.ingest(lagB.AddDate(0, 0, 3), 150) // the second period's usage, for the final invoice
	if code, raw := r.do(http.MethodDelete, path, lagB.Add(15*24*time.Hour), nil); code != http.StatusOK {
		t.Fatalf("resend: %d %s, want 200", code, raw)
	}
	if s := r.sub(); s.Status != domain.SubscriptionCanceled {
		t.Fatalf("after the resend: subscription %s, want canceled", s.Status)
	}
	if n := flowCount(t, r.db, `SELECT count(*) FROM invoices WHERE subscription_id = $1 AND billing_reason = $2`,
		r.subID, domain.BillingReasonSubscriptionCancel); n != 1 {
		t.Errorf("final invoices after the resend = %d, want 1", n)
	}
}
