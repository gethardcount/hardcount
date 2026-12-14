package api

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pricing"
)

// openPeriodsSubs answers one active subscription, sub_open, on pln_c, which
// started at 15:00 on its period's first day, with cov as its coverage (nil:
// no billing interval).
type openPeriodsSubs struct {
	start, end time.Time
	cov        *domain.Coverage
}

func (s openPeriodsSubs) started() time.Time { return s.start.Add(15 * time.Hour) }

func (s openPeriodsSubs) ActiveByCustomer(context.Context, string, string) (domain.Subscription, bool, error) {
	started := s.started()
	return domain.Subscription{
		ID: "sub_open", Status: domain.SubscriptionActive, PlanID: "pln_c",
		CurrentBillingPeriodStart: &s.start, CurrentBillingPeriodEnd: &s.end, StartedAt: &started,
	}, true, nil
}

func (s openPeriodsSubs) Coverage(context.Context, string, string) (domain.Coverage, bool, error) {
	if s.cov == nil {
		return domain.Coverage{}, false, nil
	}
	return *s.cov, true, nil
}

// countingPricing counts the reads of plan prices and records each pin read.
// pln_c prices mtr_c. The read answers its clock at readAt, else at the
// period end.
type countingPricing struct {
	end    time.Time
	readAt time.Time
	reads  *int
	pins   *[]string
}

func (p countingPricing) GetMeterTx(context.Context, *sql.Tx, string) (domain.Meter, error) {
	panic("not read by OpenPeriod")
}

func (p countingPricing) PricesFromPins(_ context.Context, _ string, pins []pricing.PlanPin) (pricing.PinsRead, error) {
	*p.reads++
	readAt := p.end
	if !p.readAt.IsZero() {
		readAt = p.readAt
	}
	out := pricing.PinsRead{ReadAt: readAt, Prices: make([]domain.PricesFromPin, len(pins))}
	for i, pin := range pins {
		*p.pins = append(*p.pins, pin.PlanID+" "+pin.At.Format("Jan 2 15:04")+" to "+pin.Until.Format("Jan 2 15:04"))
		out.Prices[i] = domain.PricesFromPin{AtPin: []domain.PlanPrice{{ID: "prc_c", MeterID: "mtr_c"}}}
	}
	return out, nil
}

// Ingest reads a customer's open period on every event: its plan's prices in
// one read, at the plan's pin of the period (billing.PinOf) and up to the
// end of the subscription's window. The window is its coverage in the
// period, and BilledFrom is where its coverage starts.
//
// Mutation: pin the plan at the period start, and pln_c is read at 00:00.
// Cut the window at the period, not the coverage, and a plan that ended on
// the 10th is read, and bills, to the period end.
func TestUsageOpenPeriods_TheWindowIsTheCoverageInThePeriod(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	started, d10 := start.Add(15*time.Hour), start.AddDate(0, 0, 9)
	f := func(t time.Time) string { return t.Format("Jan 2 15:04") }
	for _, c := range []struct {
		name       string
		cov        *domain.Coverage
		window     string
		billedFrom *time.Time
		pin        string
	}{
		{"a row from midnight", &domain.Coverage{Start: start}, "Oct 1 00:00 to Nov 1 00:00", &start, "[pln_c Oct 1 15:00 to Nov 1 00:00]"},
		{"a row from the start", &domain.Coverage{Start: started}, "Oct 1 15:00 to Nov 1 00:00", &started, "[pln_c Oct 1 15:00 to Nov 1 00:00]"},
		{"a row that ended on the 10th", &domain.Coverage{Start: start, End: &d10}, "Oct 1 00:00 to Oct 10 00:00", &start, "[pln_c Oct 1 15:00 to Oct 10 00:00]"},
		{"an empty row", &domain.Coverage{Start: d10, End: &d10}, "empty", nil, "[pln_c Oct 1 15:00 to Oct 1 15:00]"},
		{"no row", nil, "empty", nil, "[]"},
	} {
		reads := 0
		var pins []string
		subs := openPeriodsSubs{start: start, end: end, cov: c.cov}
		a := usageOpenPeriods{subs: subs, pricing: countingPricing{end: end, reads: &reads, pins: &pins}}
		p, err := a.OpenPeriod(context.Background(), "ten_open", "cus_open")
		if err != nil || p == nil {
			t.Fatalf("%s: OpenPeriod = %v, %v", c.name, p, err)
		}
		window := "empty"
		if p.To.After(p.From) {
			window = f(p.From) + " to " + f(p.To)
		}
		if window != c.window {
			t.Errorf("%s: window %s, want %s", c.name, window, c.window)
		}
		if (p.BilledFrom == nil) != (c.billedFrom == nil) || (p.BilledFrom != nil && !p.BilledFrom.Equal(*c.billedFrom)) {
			t.Errorf("%s: BilledFrom %v, want %v", c.name, p.BilledFrom, c.billedFrom)
		}
		if got := fmt.Sprint(pins); got != c.pin {
			t.Errorf("%s: pins read %s, want %s", c.name, got, c.pin)
		}
		if c.cov != nil && (reads != 1 || p.PlanID != "pln_c" || p.Prices.ByMeter["mtr_c"] == nil) {
			t.Errorf("%s: %d reads, plan %q, prices %v; want one read of pln_c pricing mtr_c", c.name, reads, p.PlanID, p.Prices.ByMeter)
		}
	}
}

// A plan's prices draw a flag only when its pin had passed at the read: a
// pin before the read's clock. At a pin still ahead, or at the clock
// itself, a price saved now can still be in force, so the set is Ahead.
//
// Mutation: compare with After, and a pin at the read's clock is not Ahead.
// Never set Ahead, and it is not Ahead either.
func TestUsageOpenPeriods_APinNotPassedAtTheReadIsAhead(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	subs := openPeriodsSubs{start: start, end: end, cov: &domain.Coverage{Start: start}}
	for readAt, ahead := range map[time.Time]bool{subs.started(): true, subs.started().Add(time.Microsecond): false} {
		reads := 0
		var pins []string
		a := usageOpenPeriods{subs: subs, pricing: countingPricing{end: end, readAt: readAt, reads: &reads, pins: &pins}}
		p, err := a.OpenPeriod(context.Background(), "ten_open", "cus_open")
		if err != nil || p == nil {
			t.Fatalf("OpenPeriod = %v, %v", p, err)
		}
		if p.Prices.Ahead != ahead {
			t.Errorf("read at %v: ahead %v, want %v", readAt, p.Prices.Ahead, ahead)
		}
	}
}
