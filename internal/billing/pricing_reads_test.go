package billing

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// readCounter counts the reads from the pricing store: of each meter, by its
// ID, and of a plan's prices, as "prices of" its ID.
type readCounter struct {
	*mockPricing
	reads map[string]int
}

func (p *readCounter) GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error) {
	p.reads[id]++
	return p.mockPricing.GetMeter(ctx, tenantID, id)
}

func (p *readCounter) PlanPricesFrom(ctx context.Context, tenantID, planID string, pin, until time.Time) (domain.PricesFromPin, error) {
	p.reads["prices of "+planID]++
	return p.mockPricing.PlanPricesFrom(ctx, tenantID, planID, pin, until)
}

// Everything that prices a subscription's usage reads the plan's prices once,
// and each meter once. With a second read of the prices, two lines of one
// invoice could use different prices.
//
// It fails if the prices or a meter are read again while the usage is priced.
func TestPricing_ReadsPricesAndMetersOnce(t *testing.T) {
	ctx := context.Background()
	for name, run := range map[string]func(e *Engine, sub domain.Subscription, start, end time.Time) error{
		"cancel": func(e *Engine, sub domain.Subscription, start, _ time.Time) error {
			canceledAt := time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)
			_, _, err := e.buildLineItems(ctx, sub, start, canceledAt, "USD", true, unpricedUsage{})
			return err
		},
		"cycle close": func(e *Engine, sub domain.Subscription, start, end time.Time) error {
			_, _, err := e.buildLineItems(ctx, sub, start, end, "USD", false, unpricedUsage{})
			return err
		},
		"preview": func(e *Engine, sub domain.Subscription, _, _ time.Time) error {
			_, err := e.previewCycle(ctx, sub)
			return err
		},
		"live balance": func(e *Engine, sub domain.Subscription, _, _ time.Time) error {
			_, _, err := e.unbilledUsageCents(ctx, sub)
			return err
		},
		"customer usage over a window": func(e *Engine, sub domain.Subscription, start, end time.Time) error {
			_, err := e.RateWindow(ctx, sub, start, end)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			engine, subs, _, pricing, _ := setupEngine()
			counter := &readCounter{mockPricing: pricing, reads: map[string]int{}}
			engine.pricing = counter
			sub := subs.subs["sub_1"]
			if err := run(engine, sub, *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd); err != nil {
				t.Fatal(err)
			}
			want := map[string]int{"prices of pln_1": 1, "mtr_api": 1, "mtr_storage": 1}
			if !maps.Equal(counter.reads, want) {
				t.Errorf("reads = %v, want %v", counter.reads, want)
			}
		})
	}
}

// A meter that cannot be read is an error everywhere usage is priced, never a
// figure without that meter's usage. For the period close, see
// TestRunCycle_MeterReadBlipFailsTheClose.
func TestPricing_MeterReadBlipFails(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), true)
	for name, run := range map[string]func(e *Engine, sub domain.Subscription, start, end time.Time) error{
		"cancel": func(e *Engine, sub domain.Subscription, _, _ time.Time) error {
			_, err := e.PriceCancelBill(ctx, sub, time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC))
			return err
		},
		"preview": func(e *Engine, sub domain.Subscription, _, _ time.Time) error {
			_, err := e.previewCycle(ctx, sub)
			return err
		},
		"live balance": func(e *Engine, sub domain.Subscription, _, _ time.Time) error {
			_, _, err := e.unbilledUsageCents(ctx, sub)
			return err
		},
		"customer usage over a window": func(e *Engine, sub domain.Subscription, start, end time.Time) error {
			_, err := e.RateWindow(ctx, sub, start, end)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			engine, subs, _, pricing, _ := setupEngine()
			engine.pricing = &blipOncePricing{mockPricing: pricing, meterID: "mtr_api"}
			sub := subs.subs["sub_1"]
			err := run(engine, sub, *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd)
			if !errors.Is(err, errBlip) {
				t.Errorf("err = %v, want the read error", err)
			}
		})
	}
}
