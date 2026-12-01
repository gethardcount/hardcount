package gate

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// world is the customers and the figures the gate reads. A customer's lookup
// takes lookup, and a figure's read takes takes and fails with err. Both answers
// are from when the read started.
type world struct {
	mu        sync.Mutex
	customers map[string]domain.Customer
	remaining int64
	noSub     bool
	takes     time.Duration
	lookup    time.Duration
	err       error
	figures   int
	atOnce    int
	most      int
}

func (w *world) GetByExternalID(_ context.Context, _, externalID string) (domain.Customer, error) {
	w.mu.Lock()
	c, ok := w.customers[externalID]
	lookup := w.lookup
	w.mu.Unlock()
	time.Sleep(lookup)
	if ok {
		return c, nil
	}
	return domain.Customer{}, errs.ErrNotFound
}

func (w *world) InvoicedCredit(ctx context.Context, _, _ string) (domain.CreditLiveCurrency, bool, error) {
	w.mu.Lock()
	w.figures++
	w.atOnce++
	w.most = max(w.most, w.atOnce)
	remaining, noSub, err := w.remaining, w.noSub, w.err
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.atOnce--
		w.mu.Unlock()
	}()
	select {
	case <-time.After(w.takes):
	case <-ctx.Done():
		err = ctx.Err()
	}
	return domain.CreditLiveCurrency{Currency: "USD", EstimatedRemainingCents: remaining}, !noSub, err
}

func gated(id string) domain.Customer {
	return domain.Customer{ID: id, Status: domain.CustomerStatusActive, StopWhenCreditRunsOut: true}
}

// inGate runs fn in virtual time with one gated customer, "acme".
func inGate(t *testing.T, fn func(t *testing.T, w *world, s *Service, ctx context.Context)) {
	synctest.Test(t, func(t *testing.T) {
		w := &world{customers: map[string]domain.Customer{"acme": gated("hc_cus_1")}, remaining: 100}
		fn(t, w, NewService(w, w), postgres.WithLivemode(t.Context(), true))
		time.Sleep(readLimit) // a read still going on ends
		synctest.Wait()
	})
}

func ask(t *testing.T, s *Service, ctx context.Context, externalID string) Decision {
	t.Helper()
	d, err := s.Ask(ctx, "t1", externalID)
	if err != nil {
		t.Fatalf("ask %q: %v", externalID, err)
	}
	return d
}

func TestAsk_Reasons(t *testing.T) {
	invoiced, archived := gated("hc_cus_2"), gated("hc_cus_3")
	invoiced.StopWhenCreditRunsOut = false
	archived.Status = domain.CustomerStatusArchived
	for _, tc := range []struct {
		name, externalID string
		remaining        int64
		noSub, serve     bool
		reason           Reason
		figures          int
	}{
		{"credit left", "acme", 1, false, true, CreditLeft, 1},
		{"used up", "acme", 0, false, false, CreditUsedUp, 1},
		{"no subscription", "acme", 100, true, false, NoSubscription, 1},
		{"spaces around the ID", " acme ", 1, false, true, CreditLeft, 1},
		{"not gated, at zero", "invoiced", 0, false, true, NotGated, 0},
		{"archived", "archived", 100, false, false, ArchivedCustomer, 0},
		{"unknown", "nobody", 100, false, false, UnknownCustomer, 0},
		{"no customer", "  ", 100, false, false, NoCustomer, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inGate(t, func(t *testing.T, w *world, s *Service, ctx context.Context) {
				w.customers["invoiced"], w.customers["archived"] = invoiced, archived
				w.remaining, w.noSub = tc.remaining, tc.noSub
				d := ask(t, s, ctx, tc.externalID)
				if d.Serve != tc.serve || d.Reason != tc.reason || w.figures != tc.figures || d.AskAgainSeconds != 5 {
					t.Errorf("%+v after %d figure reads, want serve=%v %s after %d, again in 5 s", d, w.figures, tc.serve, tc.reason, tc.figures)
				}
				hasFigure := tc.reason == CreditLeft || tc.reason == CreditUsedUp
				if (d.Currency != nil) != hasFigure || (d.EstimatedRemainingCents != nil) != hasFigure || (d.AgeSeconds != nil) != hasFigure || (d.ComputedAt != nil) != hasFigure {
					t.Errorf("figure fields %+v, want them set: %v", d, hasFigure)
				}
			})
		})
	}
}

// A held answer is given at once and read again behind the ask, after ten times
// as long as its read took.
func TestAsk_HeldAnswerIsReadAgainBehindTheAsk(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service, ctx context.Context) {
		w.takes = time.Second
		if d := ask(t, s, ctx, "acme"); d.AskAgainSeconds != 10 {
			t.Fatalf("a read of 1 s: ask again in %d s, want 10", d.AskAgainSeconds)
		}
		w.remaining = 0
		time.Sleep(9 * time.Second)
		if d := ask(t, s, ctx, "acme"); d.Reason != CreditLeft || *d.AgeSeconds != 10 || w.figures != 1 {
			t.Fatalf("before it is due: %s, age %d, %d reads; want credit_left, 10, 1", d.Reason, *d.AgeSeconds, w.figures)
		}
		time.Sleep(time.Second)
		start := time.Now()
		for range 3 {
			if d := ask(t, s, ctx, "acme"); d.Reason != CreditLeft || time.Since(start) != 0 {
				t.Fatalf("due: %s after %s, want the held answer at once", d.Reason, time.Since(start))
			}
		}
		time.Sleep(2 * time.Second)
		if d := ask(t, s, ctx, "acme"); d.Reason != CreditUsedUp || w.figures != 2 {
			t.Errorf("after the refresh: %s, %d reads; want credit_used_up from one refresh", d.Reason, w.figures)
		}
	})
}

// With no held answer an ask waits up to 2 s. The read goes on, also past a
// client that hung up, and the next ask finds its answer.
func TestAsk_SlowFirstRead(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service, ctx context.Context) {
		w.takes = 2500 * time.Millisecond
		client, hangUp := context.WithCancel(ctx)
		time.AfterFunc(time.Second, hangUp)
		if _, err := s.Ask(client, "t1", "acme"); !errors.Is(err, errs.ErrUnavailable) {
			t.Fatalf("a client that hung up: %v, want unavailable", err)
		}
		start := time.Now()
		if _, err := s.Ask(ctx, "t1", "acme"); err != nil || time.Since(start) != 1500*time.Millisecond {
			t.Fatalf("the read ends in 1.5 s: %v after %s", err, time.Since(start))
		}
		if w.figures != 1 {
			t.Errorf("%d reads, want the one the first ask started", w.figures)
		}
	})
	inGate(t, func(t *testing.T, w *world, s *Service, ctx context.Context) {
		w.takes = time.Minute
		start := time.Now()
		_, err := s.Ask(ctx, "t1", "acme")
		if !errors.Is(err, errs.ErrUnavailable) || errs.Code(err) != "gate_unavailable" || time.Since(start) != 2*time.Second {
			t.Errorf("%v after %s, want gate_unavailable after 2 s", err, time.Since(start))
		}
	})
}

// A failed refresh keeps the held answer until it is 5 minutes old, and is
// tried again every 5 s at most.
func TestAsk_FailedRefresh(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service, ctx context.Context) {
		ask(t, s, ctx, "acme")
		w.err = errors.New("no database")
		for range 298 {
			time.Sleep(time.Second)
			ask(t, s, ctx, "acme")
		}
		if w.figures > 61 {
			t.Errorf("%d reads in 298 s, want one every 5 s", w.figures)
		}
		time.Sleep(2 * time.Second)
		if _, err := s.Ask(ctx, "t1", "acme"); !errors.Is(err, errs.ErrUnavailable) {
			t.Errorf("at 5 minutes: %v, want unavailable", err)
		}
		w.err = nil
		if d := ask(t, s, ctx, "acme"); d.Reason != CreditLeft {
			t.Errorf("once the database is back: %s", d.Reason)
		}
	})
}

// After a Drop the next ask reads anew, also when a read from before the change
// is still in flight, and that read's answer is not held.
func TestDrop(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service, ctx context.Context) {
		w.customers["other"] = gated("hc_cus_2")
		w.remaining = 0
		ask(t, s, ctx, "acme")
		ask(t, s, ctx, "other")
		w.remaining = 500
		s.Drop(postgres.WithLivemode(ctx, false), "t1", "hc_cus_1")
		s.Drop(ctx, "t2", "hc_cus_1")
		if d := ask(t, s, ctx, "acme"); d.Reason != CreditUsedUp {
			t.Errorf("another mode's and another account's drop: %s", d.Reason)
		}
		s.Drop(ctx, "t1", "hc_cus_1")
		if d := ask(t, s, ctx, "acme"); d.Reason != CreditLeft {
			t.Errorf("after the drop: %s", d.Reason)
		}
		if d := ask(t, s, ctx, "other"); d.Reason != CreditUsedUp {
			t.Errorf("the other customer: %s, want its held answer", d.Reason)
		}
	})
	for name, age := range map[string]time.Duration{"first read": 0, "refresh": 6 * time.Second} {
		t.Run(name, func(t *testing.T) {
			inGate(t, func(t *testing.T, w *world, s *Service, ctx context.Context) {
				w.remaining = 0
				if age > 0 {
					ask(t, s, ctx, "acme")
					time.Sleep(age)
				}
				w.takes = time.Second
				go func() { _, _ = s.Ask(ctx, "t1", "acme") }()
				synctest.Wait() // the read before the grant is in flight
				w.remaining = 500
				s.Drop(ctx, "t1", "hc_cus_1")
				if d := ask(t, s, ctx, "acme"); d.Reason != CreditLeft {
					t.Errorf("asked after the grant: %s", d.Reason)
				}
				time.Sleep(time.Second)
				if d := ask(t, s, ctx, "acme"); d.Reason != CreditLeft {
					t.Errorf("held once both reads ended: %s", d.Reason)
				}
			})
		})
	}
}

// The switch is turned on while a first read is still looking the customer up:
// what that lookup saw is not held.
func TestDrop_DuringTheFirstLookup(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service, ctx context.Context) {
		c := gated("hc_cus_1")
		c.StopWhenCreditRunsOut = false
		w.customers["acme"], w.remaining, w.lookup = c, 0, time.Second
		go func() { _, _ = s.Ask(ctx, "t1", "acme") }()
		synctest.Wait()
		w.mu.Lock()
		w.customers["acme"], w.lookup = gated("hc_cus_1"), 0
		w.mu.Unlock()
		s.Drop(ctx, "t1", "hc_cus_1")
		if d := ask(t, s, ctx, "acme"); d.Reason != CreditUsedUp {
			t.Errorf("asked after the switch: %s", d.Reason)
		}
		time.Sleep(2 * time.Second)
		if d := ask(t, s, ctx, "acme"); d.Reason != CreditUsedUp {
			t.Errorf("held once both reads ended: %s", d.Reason)
		}
	})
}

// Five figures are read at once. A customer with no figure to read does not
// wait for them.
func TestAsk_FiguresAtOnce(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service, ctx context.Context) {
		w.takes = time.Second
		for i := range 10 {
			id := fmt.Sprintf("c%d", i)
			w.customers[id] = gated(id)
		}
		for i := range 10 {
			go func() { _, _ = s.Ask(ctx, "t1", fmt.Sprintf("c%d", i)) }()
		}
		synctest.Wait()
		start := time.Now()
		if d := ask(t, s, ctx, "nobody"); d.Reason != UnknownCustomer || time.Since(start) != 0 {
			t.Errorf("unknown: %s after %s", d.Reason, time.Since(start))
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if w.most != 5 || w.figures != 10 {
			t.Errorf("%d figures, %d at once; want 10, 5 at once", w.figures, w.most)
		}
	})
}

// Made-up IDs and customers nobody asks about any more are not held.
func TestHeld_DoesNotGrow(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service, ctx context.Context) {
		ask(t, s, ctx, "nobody")
		ask(t, s, ctx, "acme")
		w.customers["nobody"] = gated("hc_cus_2")
		if d := ask(t, s, ctx, "nobody"); d.Reason != CreditLeft {
			t.Errorf("just created: %s", d.Reason)
		}
		w.customers["later"] = gated("hc_cus_3")
		time.Sleep(6 * time.Minute)
		ask(t, s, ctx, "later")
		if len(s.held) != 1 {
			t.Errorf("%d held, want only the one just asked about", len(s.held))
		}
	})
}

type panicking struct{ world }

func (*panicking) InvoicedCredit(context.Context, string, string) (domain.CreditLiveCurrency, bool, error) {
	panic("boom")
}

func TestAsk_APanicIsUnavailable(t *testing.T) {
	w := &panicking{world{customers: map[string]domain.Customer{"acme": gated("hc_cus_1")}}}
	if _, err := NewService(w, w).Ask(postgres.WithLivemode(t.Context(), true), "t1", "acme"); !errors.Is(err, errs.ErrUnavailable) {
		t.Errorf("%v, want unavailable", err)
	}
}
