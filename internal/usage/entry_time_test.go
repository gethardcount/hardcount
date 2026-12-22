package usage

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// usageSteppingClock is a server clock that moves a second each time it
// answers a read itself (no instant bound on ctx), and counts those reads.
type usageSteppingClock struct {
	at    time.Time
	reads int
}

func (c *usageSteppingClock) Now(ctx context.Context) time.Time {
	if at, ok := clock.EffectiveNow(ctx); ok {
		return at
	}
	c.reads++
	c.at = c.at.Add(time.Second)
	return c.at
}

// callSpy records the events a LiteLLM call hands the store.
type callSpy struct {
	*memStore
	events []domain.UsageEvent
}

func (c *callSpy) IngestCall(ctx context.Context, tenantID string, events []domain.UsageEvent) (bool, error) {
	c.events = append(c.events, events...)
	return c.memStore.IngestCall(ctx, tenantID, events)
}

// Every ingest entry runs on the instant bound above the service, as the API
// binds a request's: each event is stamped at it, and nothing reads the
// server's clock.
func TestUsageEntries_StampOneInstant(t *testing.T) {
	serverAt := time.Date(2025, 1, 10, 12, 0, 0, 0, time.UTC)
	realAt := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	setup := func(store Store) (*Service, *usageSteppingClock) {
		svc := NewService(store)
		server := &usageSteppingClock{at: serverAt.Add(-time.Second)}
		svc.SetClock(server)
		return svc, server
	}
	for _, base := range []struct {
		name string
		ctx  func() context.Context
		// want is when an event is stamped, and serverReads how many reads
		// of the server's clock that takes.
		want        time.Time
		serverReads int
	}{
		{"a real instant bound above", func() context.Context { return clock.WithEffectiveNow(testMode(), realAt) }, realAt, 0},
	} {
		t.Run("Ingest, from "+base.name, func(t *testing.T) {
			svc, server := setup(newMemStore())
			e, err := svc.Ingest(base.ctx(), "t1", IngestInput{CustomerID: "cus_n", MeterID: "mtr_1", Quantity: dec(1)})
			if err != nil {
				t.Fatalf("Ingest: %v", err)
			}
			if !e.Timestamp.Equal(base.want) || server.reads != base.serverReads {
				t.Errorf("stamped %v, %d server reads; want %v, %d", e.Timestamp, server.reads, base.want, base.serverReads)
			}
		})
		t.Run("IngestCall: one instant for the call's events, from "+base.name, func(t *testing.T) {
			store := &callSpy{memStore: newMemStore()}
			svc, server := setup(store)
			ev := func(key string) CallEvent { return CallEvent{Quantity: dec(1), IdempotencyKey: key} }
			if _, err := svc.IngestCall(base.ctx(), "t1", CallInput{
				CustomerID: "cus_n", MeterID: "mtr_1",
				Events: []CallEvent{ev("c:input"), ev("c:output"), ev("c:cache_write_5m")},
			}); err != nil {
				t.Fatalf("IngestCall: %v", err)
			}
			if len(store.events) != 3 {
				t.Fatalf("%d events; want 3", len(store.events))
			}
			for _, e := range store.events {
				if !e.Timestamp.Equal(base.want) {
					t.Errorf("stamped %v; want %v", e.Timestamp, base.want)
				}
			}
			if server.reads != base.serverReads {
				t.Errorf("%d server reads; want %d for the call", server.reads, base.serverReads)
			}
		})
	}
}

// Backfill's future check reads the bound instant, not the machine's time: at
// a past instant, a backfill at that instant is accepted and one a second
// later is refused.
func TestBackfill_TheFutureIsAfterTheBoundInstant(t *testing.T) {
	at := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	svc := NewService(newMemStore())
	ctx := clock.WithEffectiveNow(testMode(), at)
	if _, err := svc.Backfill(ctx, "t1", IngestInput{CustomerID: "cus_n", MeterID: "mtr_1", Quantity: dec(1), Timestamp: &at}); err != nil {
		t.Fatalf("a backfill at the bound instant: %v", err)
	}
	later := at.Add(time.Second)
	if _, err := svc.Backfill(ctx, "t1", IngestInput{CustomerID: "cus_n", MeterID: "mtr_1", Quantity: dec(1), Timestamp: &later}); err == nil {
		t.Error("a backfill a second after the bound instant was accepted; want it refused as in the future")
	}
}
