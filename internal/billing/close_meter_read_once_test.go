package billing

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// meterReadCounter counts the reads of each meter from the pricing store.
type meterReadCounter struct {
	*mockPricing
	mu    sync.Mutex
	reads map[string]int
}

func (p *meterReadCounter) GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error) {
	p.mu.Lock()
	p.reads[id]++
	p.mu.Unlock()
	return p.mockPricing.GetMeter(ctx, tenantID, id)
}

// A closer reads each meter from the pricing store once. A meter's
// aggregation can change until its first event (ADR-130 §2); with two reads,
// one invoice could total a meter's usage under one aggregation and price it
// under another.
//
// It fails if the closers' rater reads meters from the pricing store again
// instead of from the meters the close already read (closeMeters).
func TestCloser_ReadsEachMeterOnce(t *testing.T) {
	for name, run := range map[string]func(e *Engine, sub domain.Subscription, plans map[string]domain.Plan) error{
		"cancel": func(e *Engine, sub domain.Subscription, plans map[string]domain.Plan) error {
			canceledAt := time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)
			_, _, err := e.buildCancelLineItems(context.Background(), sub, plans, "USD", *sub.CurrentBillingPeriodStart, canceledAt, time.UTC, unpricedUsage{}, netNegativeUsage{})
			return err
		},
		"cycle close": func(e *Engine, sub domain.Subscription, plans map[string]domain.Plan) error {
			ps, pe := *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd
			_, _, err := e.buildLineItems(context.Background(), sub, pe, ps, pe, plans, "USD", time.UTC, unpricedUsage{}, netNegativeUsage{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			engine, subs, _, pricing, _ := setupEngine()
			counter := &meterReadCounter{mockPricing: pricing, reads: map[string]int{}}
			engine.pricing = counter
			sub := subs.subs["sub_1"]
			if err := run(engine, sub, clonePlans(pricing.plans)); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if len(counter.reads) == 0 {
				t.Fatal("no meter was read: the test bills no usage")
			}
			for id, n := range counter.reads {
				if n != 1 {
					t.Errorf("meter %s was read %d times, want 1", id, n)
				}
			}
		})
	}
}
