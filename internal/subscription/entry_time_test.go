package subscription

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// subDecidedAt is the instant a caller bound. The server's clock in these
// tests answers a month later, so a stamp read from it instead shows.
var subDecidedAt = time.Date(2027, 3, 4, 10, 0, 0, 0, time.UTC)

// subAtDecidedTime is a test-mode ctx carrying subDecidedAt.
func subAtDecidedTime() context.Context {
	return clock.WithEffectiveNow(postgres.WithLivemode(context.Background(), false), subDecidedAt)
}

// subSteppingClock is a server clock that moves a second each time it answers
// a read itself (no instant bound on ctx), and counts those reads.
type subSteppingClock struct {
	at    time.Time
	reads int
}

func (c *subSteppingClock) Now(ctx context.Context) time.Time {
	if at, ok := clock.EffectiveNow(ctx); ok {
		return at
	}
	c.reads++
	c.at = c.at.Add(time.Second)
	return c.at
}

// subEntry is a subscription entry point run on ctx against a fresh service
// and a subscription seeded around base. It returns the stamp
// the action wrote.
type subEntry struct {
	name string
	run  func(t *testing.T, ctx context.Context, svc *Service, sub domain.Subscription, base time.Time) time.Time
}

func subEntries() []subEntry {
	return []subEntry{
		// MovePlan gives a customer with none a new record (the seeded one is
		// unused): it starts on the decided instant, and its period starts on
		// that instant's day (the tenant's zone, UTC here).
		{"MovePlan", func(t *testing.T, ctx context.Context, svc *Service, _ domain.Subscription, base time.Time) time.Time {
			if _, err := svc.MovePlan(ctx, "t1", "cus_move", "pln_1"); err != nil {
				t.Fatalf("MovePlan: %v", err)
			}
			created, _, _ := svc.store.ActiveByCustomer(ctx, "t1", "cus_move")
			day := base.UTC().Truncate(24 * time.Hour)
			if created.StartedAt == nil || created.CurrentBillingPeriodStart == nil || !created.CurrentBillingPeriodStart.Equal(day) {
				t.Fatalf("started_at %v, period start %v; want the period from the day of %v", created.StartedAt, created.CurrentBillingPeriodStart, base)
			}
			return *created.StartedAt
		}},
		{"EndPlan", func(t *testing.T, ctx context.Context, svc *Service, sub domain.Subscription, _ time.Time) time.Time {
			if _, err := svc.EndPlan(ctx, "t1", "cus_time"); err != nil {
				t.Fatalf("EndPlan: %v", err)
			}
			out, err := svc.store.Get(ctx, "t1", sub.ID)
			if err != nil {
				t.Fatalf("read the ended record: %v", err)
			}
			return *out.CanceledAt
		}},
	}
}

func newSubTimeSvc(t *testing.T, base time.Time, server clock.Clock) (*Service, *memStore, domain.Subscription) {
	t.Helper()
	store := newMemStore()
	svc := newPlanSvc(store, server)
	ps, pe := base.Add(-3*24*time.Hour), base.Add(28*24*time.Hour)
	seed := domain.Subscription{
		Code: "sub-time", DisplayName: "Time", CustomerID: "cus_time", Status: domain.SubscriptionActive,
		CurrentBillingPeriodStart: &ps, CurrentBillingPeriodEnd: &pe,
		PlanID: "pln_1",
	}
	sub, err := store.create(clock.WithEffectiveNow(context.Background(), base.Add(-2*time.Hour)), "t1", seed)
	if err != nil {
		t.Fatalf("seed sub: %v", err)
	}
	return svc, store, sub
}

// Each subscription entry point runs on the time its caller bound and reads
// no clock of its own: the stamp it writes is the bound instant, and the
// server's clock is not read.
func TestSubscriptionEntryPoints_RunOnTheDecidedTime(t *testing.T) {
	for _, e := range subEntries() {
		t.Run(e.name, func(t *testing.T) {
			server := &subSteppingClock{at: subDecidedAt.Add(30 * 24 * time.Hour)}
			svc, _, sub := newSubTimeSvc(t, subDecidedAt, server)
			if at := e.run(t, subAtDecidedTime(), svc, sub, subDecidedAt); !at.Equal(subDecidedAt) || server.reads != 0 {
				t.Errorf("stamped %v; server clock reads %d; want %v, none", at, server.reads, subDecidedAt)
			}
		})
	}
}

// collectEntry is a subscription entry point whose final invoice is collected
// after its commit, through the biller's FinalizeCancelInvoice.
type collectEntry struct {
	name string
	run  func(t *testing.T, ctx context.Context, svc *Service, sub domain.Subscription)
}

func collectEntries() []collectEntry {
	return []collectEntry{
		{"EndPlan", func(t *testing.T, ctx context.Context, svc *Service, _ domain.Subscription) {
			if _, err := svc.EndPlan(ctx, "t1", "cus_time"); err != nil {
				t.Fatalf("EndPlan: %v", err)
			}
		}},
	}
}

// A plan end's final invoice is collected on the time its caller bound, the
// request. The
// collection applies credits and stamps the ledger entry and the invoice with
// that time (CollectInvoice). The server's clock is not read.
func TestSubscriptionEndPlan_FinalInvoiceIsCollectedOnTheDecidedTime(t *testing.T) {
	for _, e := range collectEntries() {
		t.Run(e.name, func(t *testing.T) {
			server := &subSteppingClock{at: subDecidedAt.Add(30 * 24 * time.Hour)}
			svc, _, sub := newSubTimeSvc(t, subDecidedAt, server)
			fb := &fakeBiller{finalCancelInv: domain.Invoice{ID: "inv_final", Currency: "USD"}}
			svc.SetBiller(fb)
			e.run(t, subAtDecidedTime(), svc, sub)
			if len(fb.finalizedAt) != 1 || !fb.finalizedAt[0].Equal(subDecidedAt) || server.reads != 0 {
				t.Errorf("final invoice collected at %v; server clock reads %d; want once at %v, none", fb.finalizedAt, server.reads, subDecidedAt)
			}
		})
	}
}
