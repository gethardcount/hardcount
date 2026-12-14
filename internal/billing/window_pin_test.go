package billing

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A subscription's window in [from, to) is the part its coverage holds, on
// its plan; a coverage outside it gives an empty window.
func TestWindowOf_IsTheCoverageCutToTheWindow(t *testing.T) {
	ps := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	pe := ps.AddDate(0, 1, 0)
	started, canceled := ps.Add(15*time.Hour), ps.AddDate(0, 0, 9)
	sub := domain.Subscription{PlanID: "pln_a"}
	for _, c := range []struct {
		name     string
		cov      domain.Coverage
		from, to time.Time
	}{
		{"open, from before the period", domain.Coverage{Start: ps.AddDate(0, -2, 0)}, ps, pe},
		{"started in the period", domain.Coverage{Start: started}, started, pe},
		{"ended in the period", domain.Coverage{Start: ps.AddDate(0, -2, 0), End: &canceled}, ps, canceled},
		{"ended before the period", domain.Coverage{Start: ps.AddDate(0, -2, 0), End: &ps}, ps, ps},
	} {
		w := WindowOf(sub, c.cov, ps, pe)
		if w.PlanID != "pln_a" || !w.From.Equal(c.from) || !w.To.Equal(c.to) {
			t.Errorf("%s: window %+v, want pln_a [%v, %v)", c.name, w, c.from, c.to)
		}
	}
	if !WindowOf(sub, domain.Coverage{Start: pe}, ps, pe).empty() {
		t.Error("a coverage that starts at the window's end gives a window that is not empty")
	}
}

// A plan's pin of a period is the later of the period start and the
// subscription's start (ADR-130 §4 step 3, amended 2026-10-26), and its
// prices are read up to the end of the window: a from_now version from then
// on is in no window of the period. With no window, only the pin's prices
// are read.
//
// Mutation: drop the subscription's start, and a subscription started
// mid-day reads its plan at midnight. Read until the period end, and a
// canceled subscription reads a version written after its cancel.
func TestPinOf_TheLaterOfThePeriodStartAndTheStart(t *testing.T) {
	ps := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	pe := ps.AddDate(0, 1, 0)
	created, started, canceled := ps.AddDate(0, -2, 0), ps.Add(15*time.Hour), ps.AddDate(0, 0, 9)
	pin := func(sub domain.Subscription, cov domain.Coverage, start, end time.Time) Pin {
		return PinOf(sub, start, WindowOf(sub, cov, start, end))
	}
	for _, c := range []struct {
		name      string
		got       Pin
		at, until time.Time
	}{
		{"started before the period", pin(domain.Subscription{StartedAt: &created}, domain.Coverage{Start: created}, ps, pe), ps, pe},
		{"started mid-day on a row from midnight", pin(domain.Subscription{StartedAt: &started}, domain.Coverage{Start: ps}, ps, pe), started, pe},
		{"the period after", pin(domain.Subscription{StartedAt: &started}, domain.Coverage{Start: ps}, pe, pe.AddDate(0, 1, 0)), pe, pe.AddDate(0, 1, 0)},
		{"canceled in the period", pin(domain.Subscription{StartedAt: &created}, domain.Coverage{Start: created, End: &canceled}, ps, pe), ps, canceled},
		{"no window", pin(domain.Subscription{StartedAt: &created}, domain.Coverage{Start: created, End: &created}, ps, pe), ps, ps},
	} {
		if !c.got.At.Equal(c.at) || !c.got.Until.Equal(c.until) {
			t.Errorf("%s: pin %+v, want at %v until %v", c.name, c.got, c.at, c.until)
		}
	}
}
