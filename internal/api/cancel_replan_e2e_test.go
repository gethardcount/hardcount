package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/tax"
)

// changingTaxResolver serves the tenant's tax provider, wrapped so that each
// Calculate first runs change, while change is set.
type changingTaxResolver struct {
	inner *tax.Resolver
	mu    sync.Mutex
	// change runs inside each Calculate with the call's context; nil runs
	// nothing.
	change func(ctx context.Context)
}

func (c *changingTaxResolver) Resolve(ctx context.Context, ts domain.TenantSettings) (tax.Provider, error) {
	prov, err := c.inner.Resolve(ctx, ts)
	if err != nil {
		return nil, err
	}
	return changingProvider{Provider: prov, c: c}, nil
}

func (c *changingTaxResolver) set(change func(ctx context.Context)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.change = change
}

type changingProvider struct {
	tax.Provider
	c *changingTaxResolver
}

func (p changingProvider) Calculate(ctx context.Context, req tax.Request) (*tax.Result, error) {
	p.c.mu.Lock()
	change := p.c.change
	p.c.mu.Unlock()
	if change != nil {
		change(ctx)
	}
	return p.Provider.Calculate(ctx, req)
}

// TestCancel_PeriodClosedWhilePriced_Answers409: an immediate cancel through
// the API whose period the billing run closes while the cancel waits on its
// tax call (ADR-139). The cancel's compare-and-set finds the period moved and
// writes nothing; its second attempt finds a period that starts after the
// cancel instant and plans nothing. The cancel answers 409 concurrent_change:
// the subscription is not canceled, and the cancel wrote no invoice, credit
// note, subscription.canceled or cancel audit row. The idempotency layer does
// not store the 409, and the same request with the same Idempotency-Key,
// sent later, cancels.
//
// Mutation: drop the ErrPeriodMoved mapping in the cancel handler → a 500,
// which the idempotency layer stores and replays.
func TestCancel_PeriodClosedWhilePriced_Answers409(t *testing.T) {
	r := newLagRig(t)
	cancelAt := lagP0.Add(15 * 24 * time.Hour)
	runAt := lagB.Add(time.Hour)
	const key = "idem-e2e-cancel-period-closed"
	path := "/v1/subscriptions/" + r.subID + "/cancel"
	r.ingest(lagP0.AddDate(0, 0, 3), 150)

	resolver := &changingTaxResolver{inner: tax.NewResolver(nil)}
	r.srv.BillingEngine.SetTaxProviderResolver(resolver)
	var moveErrs []error
	priced, moving := 0, false
	resolver.set(func(ctx context.Context) {
		if moving {
			return // a tax call of the close itself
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

	first := r.doKey(http.MethodPost, path, key, cancelAt, nil)
	for _, err := range moveErrs {
		t.Error(err)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(first.Body.Bytes(), &env)
	if first.Code != http.StatusConflict || env.Error.Code != "concurrent_change" || first.Header().Get("Idempotent-Replayed") != "" {
		t.Fatalf("cancel whose period was closed while it was priced: %d %s, want 409 concurrent_change from the handler", first.Code, first.Body.String())
	}
	if priced != 1 {
		t.Errorf("cancel tax calculations = %d, want 1: the second attempt plans nothing", priced)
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

	resolver.set(nil)
	r.ingest(lagB.AddDate(0, 0, 3), 150) // the second period's usage, for the final invoice
	again := r.doKey(http.MethodPost, path, key, lagB.Add(15*24*time.Hour), nil)
	if again.Code != http.StatusOK || again.Header().Get("Idempotent-Replayed") != "" {
		t.Fatalf("resend with the same key: %d (replayed=%q) %s, want 200 from the handler",
			again.Code, again.Header().Get("Idempotent-Replayed"), again.Body.String())
	}
	if s := r.sub(); s.Status != domain.SubscriptionCanceled {
		t.Fatalf("after the resend: subscription %s, want canceled", s.Status)
	}
	if n := flowCount(t, r.db, `SELECT count(*) FROM invoices WHERE subscription_id = $1 AND billing_reason = $2`,
		r.subID, domain.BillingReasonSubscriptionCancel); n != 1 {
		t.Errorf("final invoices after the resend = %d, want 1", n)
	}
}
