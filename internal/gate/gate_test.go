package gate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// world is the customers' marks and the figure the gate reads. A read takes
// takes, its answer is from when it started, and after it onRead changes the
// world. Marks take lookup.
type world struct {
	mu        sync.Mutex
	customers map[string]Marks
	remaining int64
	takes     time.Duration
	lookup    time.Duration
	err       error
	marksErr  error
	onRead    func()
	lookups   int
	figures   int
	atOnce    int
	most      int
}

func (w *world) Marks(ctx context.Context, _, externalID string) (Marks, error) {
	w.mu.Lock()
	w.lookups++
	m, ok := w.customers[externalID]
	lookup, err := w.lookup, w.marksErr
	w.mu.Unlock()
	select {
	case <-time.After(lookup):
	case <-ctx.Done():
		return Marks{}, ctx.Err()
	}
	if err == nil && !ok {
		err = errs.ErrNotFound
	}
	return m, err
}

func (w *world) InvoicedCredit(ctx context.Context, _, _ string) (domain.CreditLiveCurrency, bool, error) {
	w.mu.Lock()
	w.figures++
	w.atOnce++
	w.most = max(w.most, w.atOnce)
	remaining, takes, err, onRead := w.remaining, w.takes, w.err, w.onRead
	w.mu.Unlock()
	select {
	case <-time.After(takes):
	case <-ctx.Done():
		err = ctx.Err()
	}
	w.mu.Lock()
	w.atOnce--
	if onRead != nil {
		onRead()
	}
	w.mu.Unlock()
	return domain.CreditLiveCurrency{Currency: "USD", EstimatedRemainingCents: max(remaining, 0), PastZeroCents: max(-remaining, 0)}, true, err
}

// set changes the world, and marks acme's ledger as changed.
func (w *world) set(fn func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fn()
	m := w.customers["acme"]
	m.Ledger += "."
	w.customers["acme"] = m
}

func gated(id string) Marks { return Marks{CustomerID: id, Gated: true, Subscriptions: "hc_sub_1"} }

// inGate runs fn in virtual time with one gated customer, "acme".
func inGate(t *testing.T, fn func(t *testing.T, w *world, s *Service)) {
	synctest.Test(t, func(t *testing.T) {
		w := &world{customers: map[string]Marks{"acme": gated("hc_cus_1")}, remaining: 100}
		fn(t, w, NewService(w, w))
		time.Sleep(readLimit) // a read still going on ends
		synctest.Wait()
	})
}

func ask(t *testing.T, s *Service, externalID string) Decision {
	t.Helper()
	d, err := s.Ask(t.Context(), "t1", externalID)
	if err != nil {
		t.Fatalf("ask %q: %v", externalID, err)
	}
	return d
}

func wantUnavailable(t *testing.T, s *Service, when string, after time.Duration) {
	t.Helper()
	start := time.Now()
	_, err := s.Ask(t.Context(), "t1", "acme")
	if !errors.Is(err, errs.ErrUnavailable) || errs.Code(err) != "gate_unavailable" || time.Since(start) != after {
		t.Errorf("%s: %v after %s, want gate_unavailable after %s", when, err, time.Since(start), after)
	}
}

func TestAsk_Reasons(t *testing.T) {
	for _, tc := range []struct {
		name, externalID string
		remaining        int64
		change           func(*Marks)
		serve            bool
		reason           Reason
	}{
		{"credit left", "acme", 1, nil, true, CreditLeft},
		{"used up", "acme", 0, nil, false, CreditUsedUp},
		{"past zero", "acme", -58, nil, false, CreditUsedUp},
		{"spaces around the ID", " acme ", 1, nil, true, CreditLeft},
		{"no subscription", "acme", 100, func(m *Marks) { m.Subscriptions = "" }, false, NoPlan},
		{"not gated, at zero", "acme", 0, func(m *Marks) { m.Gated = false }, true, NotGated},
		{"archived", "acme", 100, func(m *Marks) { m.Archived, m.Gated = true, false }, false, ArchivedCustomer},
		{"unknown", "nobody", 100, nil, false, UnknownCustomer},
		{"a NUL", "acme\x00", 100, nil, false, UnknownCustomer},
		{"not UTF-8", "acme\xff", 100, nil, false, UnknownCustomer},
		{"256 characters", strings.Repeat("é", 256), 100, nil, false, UnknownCustomer},
		{"255 characters", strings.Repeat("é", 255), 100, nil, true, CreditLeft},
		{"no customer", "  ", 100, nil, false, NoCustomer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inGate(t, func(t *testing.T, w *world, s *Service) {
				m := w.customers["acme"]
				if tc.change != nil {
					tc.change(&m)
				}
				w.customers["acme"], w.customers[strings.Repeat("é", 255)], w.remaining = m, m, tc.remaining
				d := ask(t, s, tc.externalID)
				hasFigure := tc.reason == CreditLeft || tc.reason == CreditUsedUp
				if d.Serve != tc.serve || d.Reason != tc.reason || (w.figures == 1) != hasFigure || d.AskAgainSeconds != 5 {
					t.Errorf("%+v after %d figure reads, want serve=%v %s, a figure read: %v, again in 5 s", d, w.figures, tc.serve, tc.reason, hasFigure)
				}
				if (d.Currency != nil) != hasFigure || (d.EstimatedRemainingCents != nil) != hasFigure || (d.PastZeroCents != nil) != hasFigure || (d.AgeSeconds != nil) != hasFigure || (d.ComputedAt != nil) != hasFigure {
					t.Errorf("figure fields %+v, want them set: %v", d, hasFigure)
				}
				if hasFigure && (*d.EstimatedRemainingCents != max(tc.remaining, 0) || *d.PastZeroCents != max(-tc.remaining, 0)) {
					t.Errorf("figure %d left, %d past zero, want %d", *d.EstimatedRemainingCents, *d.PastZeroCents, tc.remaining)
				}
				impossible := tc.reason == NoCustomer || tc.reason == UnknownCustomer && tc.externalID != "nobody"
				if (w.lookups == 0) != impossible {
					t.Errorf("%d marks reads, want none for an ID no customer can have: %v", w.lookups, impossible)
				}
				if !hasFigure && len(s.held) != 0 {
					t.Errorf("%d held, want none without a figure", len(s.held))
				}
			})
		})
	}
}

// A held figure is given at once and read again behind the ask, after ten times
// as long as its read took. A gateway is told to ask by then.
func TestAsk_HeldFigureIsReadAgainBehindTheAsk(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.takes = time.Second
		if d := ask(t, s, "acme"); d.AskAgainSeconds != 5 {
			t.Errorf("due in 10 s: ask again in %d s, want 5", d.AskAgainSeconds)
		}
		w.remaining = 0
		time.Sleep(8 * time.Second)
		if d := ask(t, s, "acme"); d.Reason != CreditLeft || *d.AgeSeconds != 9 || d.AskAgainSeconds != 2 || w.figures != 1 {
			t.Errorf("due in 2 s: %s, age %d, again in %d, %d reads; want credit_left, 9, 2, 1", d.Reason, *d.AgeSeconds, d.AskAgainSeconds, w.figures)
		}
		time.Sleep(2 * time.Second)
		start := time.Now()
		for range 3 {
			if d := ask(t, s, "acme"); d.Reason != CreditLeft || time.Since(start) != 0 || d.AskAgainSeconds != 1 {
				t.Errorf("due: %s after %s, again in %d; want the held figure at once, again in 1 s", d.Reason, time.Since(start), d.AskAgainSeconds)
			}
		}
		time.Sleep(2 * time.Second)
		if d := ask(t, s, "acme"); d.Reason != CreditUsedUp || w.figures != 2 {
			t.Errorf("after the refresh: %s, %d reads; want credit_used_up from one refresh", d.Reason, w.figures)
		}
	})
}

// With nothing held an ask waits up to 2 s. The read goes on, also past a client
// that hung up, and the next ask finds its figure.
func TestAsk_SlowFirstRead(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.takes = 2500 * time.Millisecond
		client, hangUp := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, hangUp)
		if _, err := s.Ask(client, "t1", "acme"); !errors.Is(err, errs.ErrUnavailable) {
			t.Fatalf("a client that hung up: %v, want unavailable", err)
		}
		start := time.Now()
		if ask(t, s, "acme"); time.Since(start) != 1500*time.Millisecond || w.figures != 1 {
			t.Errorf("the read ends in 1.5 s: %s, %d reads, want the one the first ask started", time.Since(start), w.figures)
		}
	})
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.takes = time.Minute
		wantUnavailable(t, s, "a read over its limit", 2*time.Second)
	})
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.lookup = time.Minute
		wantUnavailable(t, s, "slow marks", 2*time.Second)
		w.lookup, w.marksErr = 0, errors.New("no database")
		wantUnavailable(t, s, "marks that fail", 0)
		if len(s.held) != 0 {
			t.Errorf("%d held after failed marks, want none", len(s.held))
		}
	})
}

// A change of the marks makes the next ask read again, and it waits for the new
// figure up to 2 s. Then it gets the old one, and a gateway is told to ask again
// in a second.
func TestAsk_ChangedMarks(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.remaining = 0
		ask(t, s, "acme")
		w.takes = time.Second
		w.set(func() { w.remaining = 500 })
		if d := ask(t, s, "acme"); d.Reason != CreditLeft || w.figures != 2 {
			t.Errorf("after a grant: %s, %d reads", d.Reason, w.figures)
		}
		w.takes = 5 * time.Second
		w.set(func() { w.remaining = 0 })
		for range 2 {
			start := time.Now()
			if d := ask(t, s, "acme"); d.Reason != CreditLeft || d.AskAgainSeconds != 1 || time.Since(start) != 2*time.Second {
				t.Errorf("a slow read: %s, again in %d, after %s; want the old answer after 2 s, again in 1", d.Reason, d.AskAgainSeconds, time.Since(start))
			}
		}
		if d := ask(t, s, "acme"); d.Reason != CreditUsedUp || w.figures != 3 {
			t.Errorf("once it ended: %s, %d reads, want one read in flight", d.Reason, w.figures)
		}
	})
}

// A read that was in flight when the customer changed answers no ask from after
// the change: its own second look at the marks sees the change and it starts
// over, or else the ask waits for another. One read is in flight at a time.
func TestAsk_ChangedDuringARead(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.takes, w.remaining = time.Second, 0
		go func() { _, _ = s.Ask(t.Context(), "t1", "acme") }()
		time.Sleep(500 * time.Millisecond)
		w.set(func() { w.remaining = 500 })
		if d := ask(t, s, "acme"); d.Reason != CreditLeft || w.figures != 2 || w.most != 1 {
			t.Errorf("%s after %d reads, %d at once; want credit_left after the first started over", d.Reason, w.figures, w.most)
		}
	})
	// The change lands after the read's second look and before it is kept.
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.takes, w.lookup, w.remaining = 200*time.Millisecond, 200*time.Millisecond, 0
		go func() { _, _ = s.Ask(t.Context(), "t1", "acme") }()
		time.Sleep(450 * time.Millisecond) // the second look has begun, and ends at 600
		w.set(func() { w.remaining, w.lookup = 500, 0 })
		if d := ask(t, s, "acme"); d.Reason != CreditLeft {
			t.Errorf("asked after the change: %s", d.Reason)
		}
	})
	// It changes under every read: no torn figure is held.
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.onRead = func() {
			m := w.customers["acme"]
			m.Ledger += "."
			w.customers["acme"] = m
		}
		wantUnavailable(t, s, "changed under every read", 0)
		if w.figures != maxReads {
			t.Errorf("%d reads, want %d", w.figures, maxReads)
		}
	})
	// It needs no figure any more.
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.onRead = func() {
			m := w.customers["acme"]
			m.Subscriptions = ""
			w.customers["acme"] = m
		}
		wantUnavailable(t, s, "the subscription ended under the read", 0)
		if d := ask(t, s, "acme"); d.Reason != NoPlan || w.figures != 1 {
			t.Errorf("then: %s after %d reads", d.Reason, w.figures)
		}
	})
}

// A failed refresh keeps the held figure until it is 5 minutes old. Failed reads
// wait 5 s, 10, 20, 40, then a minute, with nothing held as well. A change of the
// marks is read at once.
func TestAsk_FailedReads(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service) {
		ask(t, s, "acme")
		w.err = errors.New("a price is missing")
		for range 299 {
			time.Sleep(time.Second)
			ask(t, s, "acme")
		}
		if w.figures != 1+8 { // at 5, 10, 20, 40, 80, 140, 200 and 260 s
			t.Errorf("%d reads in 299 s, want the first and 8 that failed", w.figures)
		}
		time.Sleep(time.Second)
		wantUnavailable(t, s, "at 5 minutes", 0)
		w.set(func() { w.err = nil })
		if d := ask(t, s, "acme"); d.Reason != CreditLeft {
			t.Errorf("a change, in the wait after a failure: %s", d.Reason)
		}
	})
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.err = errors.New("a price is missing")
		for range 100 {
			wantUnavailable(t, s, "nothing held", 0)
			time.Sleep(time.Second)
		}
		if w.figures != 5 { // at 0, 5, 15, 35 and 75 s
			t.Errorf("%d reads in 100 s, want 5", w.figures)
		}
	})
}

// A read just under its limit never leaves an ask with no answer.
func TestAsk_SlowReadsLeaveNoGap(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.takes = 29 * time.Second
		for range 30 {
			if _, err := s.Ask(t.Context(), "t1", "acme"); err == nil {
				break
			}
		}
		for i := range 1000 {
			time.Sleep(time.Second)
			d, err := s.Ask(t.Context(), "t1", "acme")
			if err != nil || *d.AgeSeconds >= 300 || d.AskAgainSeconds+*d.AgeSeconds > 300 {
				t.Fatalf("after %d s: %+v, %v; want an answer, kept until 5 minutes at most", i+1, d, err)
			}
		}
	})
}

// Five figures are read at once. A customer with no figure to read does not
// wait for them.
func TestAsk_FiguresAtOnce(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service) {
		w.takes = time.Second
		for i := range 10 {
			w.customers[fmt.Sprintf("c%d", i)] = gated(fmt.Sprintf("hc_cus_c%d", i))
		}
		for i := range 10 {
			go func() { _, _ = s.Ask(t.Context(), "t1", fmt.Sprintf("c%d", i)) }()
		}
		synctest.Wait()
		start := time.Now()
		if d := ask(t, s, "nobody"); d.Reason != UnknownCustomer || time.Since(start) != 0 {
			t.Errorf("unknown: %s after %s", d.Reason, time.Since(start))
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if w.most != 5 || w.figures != 10 {
			t.Errorf("%d figures, %d at once; want 10, 5 at once", w.figures, w.most)
		}
	})
}

// One entry is held for each customer asked about in the last 5 minutes, and one
// customer of two accounts is two.
func TestHeld_DoesNotGrow(t *testing.T) {
	inGate(t, func(t *testing.T, w *world, s *Service) {
		for i := range 1000 {
			_, _ = s.Ask(t.Context(), "t1", fmt.Sprintf("made up %d", i))
			_, _ = s.Ask(t.Context(), "t1", fmt.Sprintf("bytes %d\xff", i))
		}
		ask(t, s, "acme")
		ask(t, s, "acme")
		if _, err := s.Ask(t.Context(), "t2", "acme"); err != nil || len(s.held) != 2 || w.figures != 2 {
			t.Errorf("%v, %d held, %d reads; want one entry for each account", err, len(s.held), w.figures)
		}
		w.customers["failing"], w.customers["later"] = gated("hc_cus_2"), gated("hc_cus_3")
		w.err = errors.New("a price is missing")
		_, _ = s.Ask(t.Context(), "t1", "failing")
		w.err = nil
		time.Sleep(6 * time.Minute)
		ask(t, s, "later")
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
	w := &panicking{world{customers: map[string]Marks{"acme": gated("hc_cus_1")}}}
	if _, err := NewService(w, w).Ask(t.Context(), "t1", "acme"); !errors.Is(err, errs.ErrUnavailable) {
		t.Errorf("%v, want unavailable", err)
	}
}
