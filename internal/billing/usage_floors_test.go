package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// usageFloors.start: the window [s, e) opens at the latest of s and another
// subscription's coverage end strictly inside the window.
func TestUsageFloors_Start(t *testing.T) {
	d := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return d.Add(time.Duration(n) * time.Hour) }

	cases := []struct {
		name   string
		floors usageFloors
		s, e   time.Time
		want   time.Time
	}{
		{"no floors", usageFloors{}, d, h(24), d},
		{"coverage end inside", usageFloors{coverageEnds: map[string][]time.Time{"m": {h(10)}}}, d, h(24), h(10)},
		{"latest coverage end wins, any order", usageFloors{coverageEnds: map[string][]time.Time{"m": {h(12), h(10)}}}, d, h(24), h(12)},
		{"another meter's end does not count", usageFloors{coverageEnds: map[string][]time.Time{"other": {h(10)}}}, d, h(24), d},
		// A later subscription's coverage ends after an earlier one's window
		// does: it never moves the earlier window, at the window end
		// included (the predecessor keeps its whole window).
		{"coverage end at the window end", usageFloors{coverageEnds: map[string][]time.Time{"m": {h(10)}}}, d, h(10), d},
		{"coverage end after the window", usageFloors{coverageEnds: map[string][]time.Time{"m": {h(12)}}}, d, h(10), d},
		{"coverage end at the window start", usageFloors{coverageEnds: map[string][]time.Time{"m": {d}}}, d, h(24), d},
	}
	for _, c := range cases {
		if got := c.floors.start("m", c.s, c.e); !got.Equal(c.want) {
			t.Errorf("%s: start = %v, want %v", c.name, got, c.want)
		}
	}
}

// meterUsageIntervals opens each window at its meter's floor: another
// subscription's usage is nobody's here.
func TestMeterUsageIntervals_WindowOpensAtTheFloor(t *testing.T) {
	d := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	pe := d.AddDate(0, 1, 0)
	coverageEnd := d.Add(18 * time.Hour)
	floors := usageFloors{coverageEnds: map[string][]time.Time{"m": {coverageEnd}}}
	plans := map[string][]string{"p": {"m"}}
	m := planMeter{planID: "p", meterID: "m"}
	stretches := []planStretch{{planID: "p", start: d, end: pe}}

	windows := meterUsageIntervals(stretches, plans, floors)
	if got := windows[m]; len(got) != 1 || !got[0].start.Equal(coverageEnd) || !got[0].end.Equal(pe) {
		t.Errorf("windows = %v, want [[coverage end, period end)]: the window must not reach another subscription's usage", got)
	}
}

// loadUsageFloors counts, at each end of another subscription's coverage,
// the meters that plan priced at its pin, and fails loud: a window built
// without its floor bills usage another subscription billed, so a read error
// stops the closer.
//
// Mutation: floor m at every end, whatever the ended plan priced → m's
// window starts at pln_none's end at 14:00. Swallow the read error → the
// first call returns no error.
func TestLoadUsageFloors_MetersTheEndedPlanPriced(t *testing.T) {
	d := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	boom := errors.New("db down")
	subs := &mockSubs{endedErr: boom}
	e := &Engine{pricing: &mockPricing{prices: map[string][]domain.PlanPrice{"pln_old": {perUnit("prc_m", "m", 1)}}}}
	e.SetIntervalReader(subs)
	sub := domain.Subscription{ID: "s", CustomerID: "c"}
	if _, err := e.loadUsageFloors(context.Background(), sub, d, d.AddDate(0, 1, 0)); !errors.Is(err, boom) {
		t.Fatalf("loadUsageFloors error = %v, want the read error", err)
	}

	start, end := d.AddDate(0, 0, -9), d.AddDate(0, 0, 21)
	ended := func(planID string, endsAt time.Time) domain.SubscriptionIntervals {
		started := start.Add(-24 * time.Hour)
		return domain.SubscriptionIntervals{
			Subscription: domain.Subscription{ID: "old_" + planID, StartedAt: &started, CurrentBillingPeriodStart: &start, CurrentBillingPeriodEnd: &end},
			Intervals:    []domain.PlanInterval{{PlanID: planID, StartsAt: started, EndsAt: &endsAt}},
		}
	}
	subs.endedErr = nil
	subs.ended = []domain.SubscriptionIntervals{ended("pln_old", d.Add(12*time.Hour)), ended("pln_none", d.Add(14*time.Hour))}
	f, err := e.loadUsageFloors(context.Background(), sub, d, d.AddDate(0, 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.start("m", d, d.AddDate(0, 1, 0)); !got.Equal(d.Add(12 * time.Hour)) {
		t.Errorf("m's window starts %v, want pln_old's end at 12:00: pln_none prices nothing", got)
	}
}

// CoverageEnds pins each ended plan where its subscription's last period read
// its prices (pinsOf), and keeps only the ends inside the window.
//
// Mutation: pin every end at its subscription's period start → the joined
// subscription's plan is read at Apr 10 00:00, before it started at 08:00.
func TestCoverageEnds_PinOfTheLastPeriod(t *testing.T) {
	d := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	at := func(h int) time.Time { return d.Add(time.Duration(h) * time.Hour) }
	ptr := func(t time.Time) *time.Time { return &t }
	apr1, may1, mar5 := d.AddDate(0, 0, -9), d.AddDate(0, 0, 21), d.AddDate(0, -1, -5)
	others := []domain.SubscriptionIntervals{
		// On its plan since March, then an earlier release moved it at 07:00,
		// and it was canceled at 10:00.
		{Subscription: domain.Subscription{ID: "legacy", StartedAt: &mar5, CurrentBillingPeriodStart: &apr1, CurrentBillingPeriodEnd: &may1},
			Intervals: []domain.PlanInterval{{PlanID: "pln_x", StartsAt: mar5, EndsAt: ptr(at(7))}, {PlanID: "pln_y", StartsAt: at(7), EndsAt: ptr(at(10))}}},
		// Started at 08:00 on the day, its period from midnight; canceled at 09:00.
		{Subscription: domain.Subscription{ID: "joined", StartedAt: ptr(at(8)), CurrentBillingPeriodStart: &d, CurrentBillingPeriodEnd: &may1},
			Intervals: []domain.PlanInterval{{PlanID: "pln_j", StartsAt: d, EndsAt: ptr(at(9))}}},
		// Canceled before it started: no period, so it billed nothing.
		{Subscription: domain.Subscription{ID: "draft"},
			Intervals: []domain.PlanInterval{{PlanID: "pln_d", StartsAt: d, EndsAt: ptr(at(5))}}},
		// A zero-width row, and ends on the window's bounds.
		{Subscription: domain.Subscription{ID: "edges", StartedAt: &mar5, CurrentBillingPeriodStart: &apr1, CurrentBillingPeriodEnd: &may1},
			Intervals: []domain.PlanInterval{{PlanID: "pln_zw", StartsAt: at(3), EndsAt: ptr(at(3))}, {PlanID: "pln_from", StartsAt: mar5, EndsAt: &d}, {PlanID: "pln_to", StartsAt: at(3), EndsAt: &may1}}},
	}
	got := map[string]string{}
	for _, c := range CoverageEnds(others, d, may1) {
		got[c.PlanID] = c.EndsAt.Format("02 15:04") + " pin " + c.Pin.Format("02 15:04")
	}
	want := map[string]string{
		"pln_x": "10 07:00 pin 01 00:00",
		"pln_y": "10 10:00 pin 10 07:00",
		"pln_j": "10 09:00 pin 10 08:00",
	}
	if len(got) != len(want) {
		t.Errorf("ends = %v, want %v", got, want)
	}
	for plan, w := range want {
		if got[plan] != w {
			t.Errorf("%s: %q, want %q", plan, got[plan], w)
		}
	}
}
