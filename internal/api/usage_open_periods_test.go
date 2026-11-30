package api

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/usage"
)

// openPeriodsSubs answers two active subscriptions: sub_open on pln_a, with
// a plan change to pln_b pending at the period end, which ingest does not
// read (an event after the period end is not checked), and sub_c on pln_c.
type openPeriodsSubs struct{ start, end time.Time }

func (s openPeriodsSubs) ListLiveByCustomer(context.Context, string, string) ([]domain.Subscription, error) {
	started := s.start.Add(15 * time.Hour)
	return []domain.Subscription{{
		ID: "sub_open", Status: domain.SubscriptionActive, PlanID: "pln_a", PendingPlanID: "pln_b", PendingPlanEffectiveAt: &s.end,
		CurrentBillingPeriodStart: &s.start, CurrentBillingPeriodEnd: &s.end, StartedAt: &started,
	}, {
		ID: "sub_c", Status: domain.SubscriptionActive, PlanID: "pln_c",
		CurrentBillingPeriodStart: &s.start, CurrentBillingPeriodEnd: &s.end, StartedAt: &started,
	}}, nil
}

// ListPlanIntervals answers each subscription on its plan since the period
// start.
func (s openPeriodsSubs) ListPlanIntervals(_ context.Context, _, subID string) ([]domain.PlanInterval, error) {
	plan := "pln_a"
	if subID == "sub_c" {
		plan = "pln_c"
	}
	return []domain.PlanInterval{{PlanID: plan, StartsAt: s.start}}, nil
}

// ListCustomerMeterCoverageEnds answers no other subscription.
func (s openPeriodsSubs) ListCustomerMeterCoverageEnds(context.Context, string, string, string, time.Time, time.Time) ([]domain.MeterCoverageEnd, error) {
	return nil, nil
}

// countingPricing counts the reads of plan prices. pln_a prices mtr_a from
// the period start on and mtr_a2 from its end; pln_b prices mtr_b for model
// x only; pln_c prices mtr_c.
type countingPricing struct {
	end   time.Time
	reads *int
	pins  *[]string
}

func (p countingPricing) GetMeterTx(context.Context, *sql.Tx, string) (domain.Meter, error) {
	panic("not read by OpenPeriods")
}

func (p countingPricing) priceAt(planID string, at time.Time) pricing.PriceMatch {
	switch {
	case planID == "pln_a" && at.Before(p.end):
		return pricing.PriceMatch{MeterID: "mtr_a", Match: map[string]string{}}
	case planID == "pln_a":
		return pricing.PriceMatch{MeterID: "mtr_a2", Match: map[string]string{}}
	case planID == "pln_b":
		return pricing.PriceMatch{MeterID: "mtr_b", Match: map[string]string{"model": "x"}}
	default:
		return pricing.PriceMatch{MeterID: "mtr_c", Match: map[string]string{}}
	}
}

func (p countingPricing) PriceMatchesAt(_ context.Context, _ string, pins []pricing.PlanPin) ([]pricing.PinPrices, error) {
	*p.reads++
	out := make([]pricing.PinPrices, len(pins))
	for i, pin := range pins {
		*p.pins = append(*p.pins, pin.PlanID+"@"+pin.At.Format("02 15:04"))
		out[i] = pricing.PinPrices{Passed: true, Matches: []pricing.PriceMatch{p.priceAt(pin.PlanID, pin.At)}}
	}
	return out, nil
}

// Ingest reads a customer's open periods on every event. The prices each
// plan has at each pin are one read, however many subscriptions and pins the
// customer has. Only the period's plans are read, at their pins: not
// the plans from the period end on, or a pending change's plan. And the
// floor is the first billing interval's start.
//
// Mutation: read each (plan, pin) on its own, and the subscriptions below
// cost two reads.
func TestUsageOpenPeriods_ReadsPlanPricesOnce(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	reads := 0
	var pins []string
	a := usageOpenPeriods{
		subs:    openPeriodsSubs{start: start, end: end},
		pricing: countingPricing{end: end, reads: &reads, pins: &pins},
	}
	got, err := a.OpenPeriods(context.Background(), "ten_open", "cus_open")
	if err != nil {
		t.Fatalf("OpenPeriods: %v", err)
	}
	if reads != 1 {
		t.Errorf("plan price reads = %d, want 1", reads)
	}
	if len(got) != 2 {
		t.Fatalf("open periods = %d, want 2", len(got))
	}
	p := got[0]
	atPin := map[string]string{}
	for _, op := range got {
		for planID, ps := range op.Plans {
			for m := range ps.ByMeter {
				atPin[planID] += m
			}
		}
	}
	if want := map[string]string{"pln_a": "mtr_a", "pln_c": "mtr_c"}; fmt.Sprint(atPin) != fmt.Sprint(want) {
		t.Errorf("prices at the period start = %v, want %v", atPin, want)
	}
	slices.Sort(pins)
	if want := []string{"pln_a@01 15:00", "pln_c@01 15:00"}; fmt.Sprint(pins) != fmt.Sprint(want) {
		t.Errorf("pins read = %v, want %v", pins, want)
	}
	if p.Floor == nil || !p.Floor.Equal(start) {
		t.Errorf("floor = %v, want the first billing interval's start %v, not the start instant", p.Floor, start)
	}
}

// joinedSubs answers two active subscriptions. sub_new is in its first
// period, which started at midnight; the subscription started at 15:00, on
// pln_start. An earlier release moved it to pln_back at 16:00, to pln_prev
// at 18:00 and back to pln_back on the 10th. sub_old is in a later period,
// on pln_old since before that period started.
type joinedSubs struct {
	start, end time.Time
	reads      map[string]int // billing-interval reads, by subscription
	coverage   []domain.MeterCoverageEnd
}

// ListCustomerMeterCoverageEnds answers s.coverage for sub_new.
func (s joinedSubs) ListCustomerMeterCoverageEnds(_ context.Context, _, _, excludeSubID string, _, _ time.Time) ([]domain.MeterCoverageEnd, error) {
	if excludeSubID != "sub_new" {
		return nil, nil
	}
	return s.coverage, nil
}

func (s joinedSubs) times() (started, toBack, toPrev, backAgain time.Time) {
	return s.start.Add(15 * time.Hour), s.start.Add(16 * time.Hour), s.start.Add(18 * time.Hour), s.start.AddDate(0, 0, 9).Add(12 * time.Hour)
}

func (s joinedSubs) ListLiveByCustomer(context.Context, string, string) ([]domain.Subscription, error) {
	started, _, _, _ := s.times()
	earlier := s.start.AddDate(0, -2, 0)
	return []domain.Subscription{{
		ID: "sub_new", Status: domain.SubscriptionActive, CreatedAt: started, PlanID: "pln_back",
		CurrentBillingPeriodStart: &s.start, CurrentBillingPeriodEnd: &s.end, StartedAt: &started,
	}, {
		ID: "sub_old", Status: domain.SubscriptionActive, CreatedAt: earlier, PlanID: "pln_old",
		CurrentBillingPeriodStart: &s.start, CurrentBillingPeriodEnd: &s.end, StartedAt: &earlier,
	}}, nil
}

// ListPlanIntervals answers sub_new's billing intervals, one row per plan
// after another; its first opens at the period start (ADR-012).
func (s joinedSubs) ListPlanIntervals(_ context.Context, _, subID string) ([]domain.PlanInterval, error) {
	s.reads[subID]++
	if subID != "sub_new" {
		return []domain.PlanInterval{{PlanID: "pln_old", StartsAt: s.start.AddDate(0, -2, 0)}}, nil
	}
	_, toBack, toPrev, backAgain := s.times()
	return []domain.PlanInterval{
		{PlanID: "pln_start", StartsAt: s.start, EndsAt: &toBack},
		{PlanID: "pln_back", StartsAt: toBack, EndsAt: &toPrev},
		{PlanID: "pln_prev", StartsAt: toPrev, EndsAt: &backAgain},
		{PlanID: "pln_back", StartsAt: backAgain},
	}, nil
}

// pinRecorder records each pin read before the period end, by plan.
type pinRecorder struct {
	end  time.Time
	pins map[string]time.Time
}

func (p pinRecorder) GetMeterTx(context.Context, *sql.Tx, string) (domain.Meter, error) {
	panic("not read by OpenPeriods")
}

func (p pinRecorder) PriceMatchesAt(_ context.Context, _ string, pins []pricing.PlanPin) ([]pricing.PinPrices, error) {
	out := make([]pricing.PinPrices, len(pins))
	for i, pin := range pins {
		if pin.At.Before(p.end) {
			p.pins[pin.PlanID] = pin.At
		}
		out[i] = pricing.PinPrices{Passed: true, Matches: []pricing.PriceMatch{{MeterID: "mtr_" + pin.PlanID, Match: map[string]string{}}}}
	}
	return out, nil
}

// Ingest reads the prices of each plan of the period at its pin of the
// period, the one the close prices it at (ADR-130 §4 step 3, amended
// 2026-10-26): the first instant in the period the subscription was on the
// plan, the subscription's start, or a plan change an earlier release made.
// A plan left and joined again in the period keeps the first join, and a
// plan changed away from is read too. A plan joined before the period is
// read at the period start.
//
// Mutation: read every plan at the period start, and the plans of sub_new
// are read at midnight. Pin a plan at its last join, and pln_back is read at
// the 10th.
func TestUsageOpenPeriods_PinsEachPlanWhereItWasFirstJoined(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	rec := pinRecorder{end: end, pins: map[string]time.Time{}}
	subs := joinedSubs{start: start, end: end, reads: map[string]int{}}
	a := usageOpenPeriods{subs: subs, pricing: rec}
	if _, err := a.OpenPeriods(context.Background(), "ten_open", "cus_open"); err != nil {
		t.Fatalf("OpenPeriods: %v", err)
	}
	started, toBack, toPrev, _ := subs.times()
	want := map[string]time.Time{
		"pln_start": started,
		"pln_back":  toBack,
		"pln_prev":  toPrev,
		"pln_old":   start,
	}
	for plan, at := range want {
		if got, ok := rec.pins[plan]; !ok || !got.Equal(at) {
			t.Errorf("plan %s read at %v, want %v", plan, got, at)
		}
	}
	if len(rec.pins) != len(want) {
		t.Errorf("plans read = %v, want %v", rec.pins, want)
	}
}

// Ingest classifies an event by the plan stretches the close bills the
// period by, read from the billing intervals of every active subscription:
// a plan changed away from in the period keeps its stretch.
//
// Mutation: read billing intervals only when the subscription joined its
// plan in the period → sub_old's stretch is missing; build stretches from
// the current plan → pln_start, pln_prev and the first pln_back stretch are
// missing.
func TestUsageOpenPeriods_StretchesAreTheClosesStretches(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	subs := joinedSubs{start: start, end: end, reads: map[string]int{}}
	a := usageOpenPeriods{subs: subs, pricing: pinRecorder{end: end, pins: map[string]time.Time{}}}
	got, err := a.OpenPeriods(context.Background(), "ten_open", "cus_open")
	if err != nil {
		t.Fatalf("OpenPeriods: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("open periods = %d, want 2", len(got))
	}
	_, toBack, toPrev, backAgain := subs.times()
	spans := func(p usage.OpenPeriod) []string {
		var out []string
		for _, sp := range p.Stretches {
			var meters []string
			for m := range p.Plans[sp.PlanID].ByMeter {
				meters = append(meters, m)
			}
			slices.Sort(meters)
			out = append(out, fmt.Sprintf("%s [%s, %s) %v", sp.PlanID, sp.From.Format("02 15:04"), sp.To.Format("02 15:04"), meters))
		}
		return out
	}
	f := func(t time.Time) string { return t.Format("02 15:04") }
	wantNew := []string{
		fmt.Sprintf("pln_start [%s, %s) [mtr_pln_start]", f(start), f(toBack)),
		fmt.Sprintf("pln_back [%s, %s) [mtr_pln_back]", f(toBack), f(toPrev)),
		fmt.Sprintf("pln_prev [%s, %s) [mtr_pln_prev]", f(toPrev), f(backAgain)),
		fmt.Sprintf("pln_back [%s, %s) [mtr_pln_back]", f(backAgain), f(end)),
	}
	if g := spans(got[0]); fmt.Sprint(g) != fmt.Sprint(wantNew) {
		t.Errorf("sub_new stretches =\n%v\nwant\n%v", g, wantNew)
	}
	wantOld := []string{fmt.Sprintf("pln_old [%s, %s) [mtr_pln_old]", f(start), f(end))}
	if g := spans(got[1]); fmt.Sprint(g) != fmt.Sprint(wantOld) {
		t.Errorf("sub_old stretches = %v, want %v", g, wantOld)
	}
	if subs.reads["sub_new"] != 1 || subs.reads["sub_old"] != 1 {
		t.Errorf("billing-interval reads = %v, want each subscription once", subs.reads)
	}
}

// Ingest classifies an event of a meter by the windows the close bills the
// meter's usage over (billing.PeriodPlan.UsageWindows): pln_back's two
// stretches give mtr_pln_back two windows, and another subscription that
// stopped covering mtr_pln_start at 15:30 moves that meter's window start
// there.
//
// Mutation: build the windows without the coverage ends → pln_start's window
// starts at the period start.
func TestUsageOpenPeriods_WindowsAreTheClosesWindows(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	covered := start.Add(15*time.Hour + 30*time.Minute)
	subs := joinedSubs{start: start, end: end, reads: map[string]int{}, coverage: []domain.MeterCoverageEnd{{MeterID: "mtr_pln_start", EndsAt: covered}}}
	a := usageOpenPeriods{subs: subs, pricing: pinRecorder{end: end, pins: map[string]time.Time{}}}
	got, err := a.OpenPeriods(context.Background(), "ten_open", "cus_open")
	if err != nil {
		t.Fatalf("OpenPeriods: %v", err)
	}
	_, toBack, toPrev, backAgain := subs.times()
	f := func(t time.Time) string { return t.Format("02 15:04") }
	windows := func(meterID string) string {
		var out []string
		for _, w := range got[0].Windows[meterID] {
			out = append(out, fmt.Sprintf("[%s, %s)", f(w.From), f(w.To)))
		}
		return fmt.Sprint(out)
	}
	if g, w := windows("mtr_pln_back"), fmt.Sprint([]string{fmt.Sprintf("[%s, %s)", f(toBack), f(toPrev)), fmt.Sprintf("[%s, %s)", f(backAgain), f(end))}); g != w {
		t.Errorf("mtr_pln_back windows = %s, want %s: one window per stretch", g, w)
	}
	if g, w := windows("mtr_pln_start"), fmt.Sprint([]string{fmt.Sprintf("[%s, %s)", f(covered), f(toBack))}); g != w {
		t.Errorf("mtr_pln_start windows = %s, want %s: from the other subscription's coverage end", g, w)
	}
}
