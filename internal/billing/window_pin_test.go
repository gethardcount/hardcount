package billing

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A plan's pin of a period is the later of the period start and the first
// instant in the period at which the subscription was on the plan (ADR-130
// §4 step 3, amended 2026-10-26): the start of the plan's first stretch, or
// the subscription's start when that is later. A plan an earlier release
// changed to in the middle of the period is pinned where its stretch starts;
// a split of a plan's own stretch does not move its pin; a plan left and
// joined again in the period keeps the first pin. A plan with no stretch in
// the read has no pin of its own and reads at the period start. A plan's
// prices are read up to the end of its last stretch in the period (until):
// a from_now version from then on is in none of its stretches.
//
// Mutation: take the latest join instead of the first, and pln_a's pin in
// "left and joined again" moves to the second stretch. Drop the
// subscription's start, and a subscription started mid-day reads its plan
// at midnight. Read up to the end of the first stretch, and pln_a in "left
// and joined again" misses a version written after it came back.
func TestPinsOf_EachPlanAtItsFirstStretchInThePeriod(t *testing.T) {
	ps := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	pe := ps.AddDate(0, 1, 0)
	at := func(t *testing.T, pins periodPins, plan string, want time.Time) {
		t.Helper()
		if got := pins.of(plan); !got.at.Equal(want) {
			t.Errorf("plan %s pinned %v, want %v", plan, got.at, want)
		}
	}
	until := func(t *testing.T, pins periodPins, plan string, want time.Time) {
		t.Helper()
		if got := pins.of(plan); !got.until.Equal(want) {
			t.Errorf("plan %s read until %v, want %v", plan, got.until, want)
		}
	}
	pinned := func(sub domain.Subscription, rows []domain.PlanInterval, start, end time.Time) periodPins {
		return pinsOf(sub, planStretches(rows, start, end), start)
	}

	// One row from before the period: the period start.
	t.Run("one row", func(t *testing.T) {
		created := ps.AddDate(0, -2, 0)
		sub := domain.Subscription{StartedAt: &created, PlanID: "pln_a"}
		rows := []domain.PlanInterval{{PlanID: "pln_a", StartsAt: created.Truncate(24 * time.Hour)}}
		at(t, pinned(sub, rows, ps, pe), "pln_a", ps)
	})

	// A new subscription's first period starts at midnight of its first
	// day, and its plan is read at its start, later that day.
	t.Run("new subscription started mid-day", func(t *testing.T) {
		started := ps.Add(15 * time.Hour)
		sub := domain.Subscription{StartedAt: &started, PlanID: "pln_a"}
		rows := []domain.PlanInterval{{PlanID: "pln_a", StartsAt: ps}}
		at(t, pinned(sub, rows, ps, pe), "pln_a", started)
		// The next period: the period start.
		next := pe.AddDate(0, 1, 0)
		at(t, pinned(sub, rows, pe, next), "pln_a", pe)
	})

	// A change at the period end, as an earlier release's scheduled change
	// left it: the period it ends is read on the outgoing plan, and the new
	// plan, with no stretch there, reads at the period start; the next
	// period reads the new plan at its start.
	t.Run("change at the period end", func(t *testing.T) {
		created := ps.AddDate(0, -2, 0)
		sub := domain.Subscription{StartedAt: &created, PlanID: "pln_b"}
		rows := []domain.PlanInterval{
			{PlanID: "pln_a", StartsAt: created, EndsAt: &pe},
			{PlanID: "pln_b", StartsAt: pe},
		}
		closing := pinned(sub, rows, ps, pe)
		at(t, closing, "pln_a", ps)
		at(t, closing, "pln_b", ps)
		next := pe.AddDate(0, 1, 0)
		at(t, pinned(sub, rows, pe, next), "pln_b", pe)
	})

	// An earlier release changed the plan in the middle of the period: the
	// outgoing plan at the period start, the incoming one at its stretch's
	// start. Two touching rows on one plan are one stretch and do not move
	// its pin.
	t.Run("sequential rows, a split on one plan", func(t *testing.T) {
		created := ps.AddDate(0, -2, 0)
		split, change := ps.AddDate(0, 0, 3), ps.AddDate(0, 0, 9)
		sub := domain.Subscription{StartedAt: &created, PlanID: "pln_b"}
		rows := []domain.PlanInterval{
			{PlanID: "pln_a", StartsAt: created, EndsAt: &split},
			{PlanID: "pln_a", StartsAt: split, EndsAt: &change},
			{PlanID: "pln_b", StartsAt: change},
		}
		pins := pinned(sub, rows, ps, pe)
		at(t, pins, "pln_a", ps)
		at(t, pins, "pln_b", change)
		// A read that ends before the change has no stretch on pln_b, which
		// then reads at the period start; no window of that read is on it.
		at(t, pinned(sub, rows, ps, split), "pln_b", ps)
		// The next period: every plan was joined before it.
		next := pe.AddDate(0, 1, 0)
		at(t, pinned(sub, rows, pe, next), "pln_b", pe)
	})

	t.Run("left and joined again", func(t *testing.T) {
		created := ps.AddDate(0, -2, 0)
		toD, backToA := ps.AddDate(0, 0, 5), ps.AddDate(0, 0, 8)
		sub := domain.Subscription{StartedAt: &created, PlanID: "pln_a"}
		rows := []domain.PlanInterval{
			{PlanID: "pln_a", StartsAt: created, EndsAt: &toD},
			{PlanID: "pln_d", StartsAt: toD, EndsAt: &backToA},
			{PlanID: "pln_a", StartsAt: backToA},
		}
		pins := pinned(sub, rows, ps, pe)
		at(t, pins, "pln_a", ps)
		at(t, pins, "pln_d", toD)
		until(t, pins, "pln_a", pe)
		until(t, pins, "pln_d", backToA)
	})

	// A subscription split off from an item an earlier release added in the
	// period keeps the period of the subscription it came from, starts when
	// the item was added, and holds the item's row: opened at the add, or
	// at the period start for an add on the period's first day (ADR-012).
	// Either way its plan reads at the add, as the item's did.
	t.Run("split subscription started after its period start", func(t *testing.T) {
		added := ps.AddDate(0, 0, 4).Add(10 * time.Hour)
		sub := domain.Subscription{StartedAt: &added, PlanID: "pln_c"}
		at(t, pinned(sub, []domain.PlanInterval{{PlanID: "pln_c", StartsAt: added}}, ps, pe), "pln_c", added)
		firstDay := ps.Add(10 * time.Hour)
		sub.StartedAt = &firstDay
		at(t, pinned(sub, []domain.PlanInterval{{PlanID: "pln_c", StartsAt: ps}}, ps, pe), "pln_c", firstDay)
	})
}

// A meter's usage is billed over each stretch by the stretch's own plan
// (ADR-130 §9): after an earlier release's change in the middle of the
// period between two plans that price one meter, each plan has a window,
// touching at the change. A plan left and joined again keeps two windows,
// with the other plan's time between them.
//
// Mutation: key the windows by meter alone, and the two plans' windows
// become one.
func TestMeterUsageIntervals_EachStretchByItsOwnPlan(t *testing.T) {
	d := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	pe := d.AddDate(0, 1, 0)
	toQ, backToP := d.AddDate(0, 0, 5), d.AddDate(0, 0, 9)
	stretches := []planStretch{
		{planID: "p", start: d, end: toQ},
		{planID: "q", start: toQ, end: backToP},
		{planID: "p", start: backToP, end: pe},
	}
	plans := map[string][]string{"p": {"m"}, "q": {"m"}}
	want := windowsText(map[planMeter][]usageInterval{
		{planID: "p", meterID: "m"}: {{d, toQ}, {backToP, pe}},
		{planID: "q", meterID: "m"}: {{toQ, backToP}},
	})
	if got := windowsText(meterUsageIntervals(stretches, plans)); got != want {
		t.Errorf("windows = %s, want %s", got, want)
	}
}

// windowsText is windows merged, one key per line in key order, each instant
// as an RFC 3339 time.
func windowsText(windows map[planMeter][]usageInterval) string {
	var lines []string
	for k, ivs := range windows {
		line := fmt.Sprintf("%s/%s:", k.planID, k.meterID)
		for _, iv := range mergeUsageIntervals(ivs) {
			line += fmt.Sprintf(" [%s, %s)", iv.start.Format(time.RFC3339), iv.end.Format(time.RFC3339))
		}
		lines = append(lines, line)
	}
	sort.Strings(lines)
	return strings.Join(lines, "; ")
}

// TestPeriodPlans_BilledFromSkipsAnEmptyRow: migration 00311 can leave a
// row empty, at its end, before the subscription's start. The close bills
// nothing there, so where it began to bill is the next row's start.
//
// Mutation: take the first row's start, and BilledFrom is 15:00.
func TestPeriodPlans_BilledFromSkipsAnEmptyRow(t *testing.T) {
	day := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	ended, started := day.Add(15*time.Hour), day.Add(16*time.Hour+4*time.Minute)
	rows := []domain.PlanInterval{{PlanID: "pln_a", StartsAt: ended, EndsAt: &ended}, {PlanID: "pln_b", StartsAt: started}}
	p := PeriodPlans(domain.Subscription{StartedAt: &started}, day, day.AddDate(0, 0, 21), rows)
	if p.BilledFrom == nil || !p.BilledFrom.Equal(started) {
		t.Errorf("BilledFrom = %v, want the first row that is not empty, %v", p.BilledFrom, started)
	}
}
