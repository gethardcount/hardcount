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

// loadUsageFloors fails loud: a window built without its floor bills usage
// another subscription billed, so a read error stops the closer.
func TestLoadUsageFloors_ReadErrorFailsLoud(t *testing.T) {
	boom := errors.New("db down")
	subs := &mockSubs{coverageEndsErr: boom}
	e := &Engine{}
	e.SetIntervalReader(subs)
	d := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	if _, err := e.loadUsageFloors(context.Background(), domain.Subscription{ID: "s", CustomerID: "c"}, d, d.AddDate(0, 1, 0)); !errors.Is(err, boom) {
		t.Fatalf("loadUsageFloors error = %v, want the read error", err)
	}

	subs.coverageEndsErr = nil
	subs.coverageEnds = []domain.MeterCoverageEnd{{MeterID: "m", EndsAt: d.Add(10 * time.Hour)}, {MeterID: "m", EndsAt: d.Add(12 * time.Hour)}}
	f, err := e.loadUsageFloors(context.Background(), domain.Subscription{ID: "s", CustomerID: "c"}, d, d.AddDate(0, 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.start("m", d, d.AddDate(0, 1, 0)); !got.Equal(d.Add(12 * time.Hour)) {
		t.Errorf("start = %v, want the latest coverage end", got)
	}
}
