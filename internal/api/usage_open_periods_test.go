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

// openPeriodsSubs answers one active subscription, sub_open, which started
// at 15:00 on pln_a and moved to pln_c on the 10th.
type openPeriodsSubs struct{ start, end time.Time }

func (s openPeriodsSubs) ActiveByCustomer(context.Context, string, string) (domain.Subscription, bool, error) {
	started := s.start.Add(15 * time.Hour)
	return domain.Subscription{
		ID: "sub_open", Status: domain.SubscriptionActive, PlanID: "pln_c",
		CurrentBillingPeriodStart: &s.start, CurrentBillingPeriodEnd: &s.end, StartedAt: &started,
	}, true, nil
}

// ListPlanIntervals answers pln_a from the period start, then pln_c from
// the 10th.
func (s openPeriodsSubs) ListPlanIntervals(context.Context, string, string) ([]domain.PlanInterval, error) {
	moved := s.start.AddDate(0, 0, 9)
	return []domain.PlanInterval{{PlanID: "pln_a", StartsAt: s.start, EndsAt: &moved}, {PlanID: "pln_c", StartsAt: moved}}, nil
}

// ListCustomerEndedCoverage answers no other subscription.
func (s openPeriodsSubs) ListCustomerEndedCoverage(context.Context, string, string, string, time.Time, time.Time) ([]domain.SubscriptionIntervals, error) {
	return nil, nil
}

// countingPricing counts the reads of plan prices. pln_a prices mtr_a from
// the period start on and mtr_a2 from its end; pln_c prices mtr_c. The read
// answers its clock at readAt, else at the period end.
type countingPricing struct {
	end    time.Time
	readAt time.Time
	reads  *int
	pins   *[]string
}

func (p countingPricing) GetMeterTx(context.Context, *sql.Tx, string) (domain.Meter, error) {
	panic("not read by OpenPeriod")
}

func (p countingPricing) priceAt(planID string, at time.Time) domain.PlanPrice {
	switch {
	case planID == "pln_a" && at.Before(p.end):
		return domain.PlanPrice{ID: "prc_a", MeterID: "mtr_a"}
	case planID == "pln_a":
		return domain.PlanPrice{ID: "prc_a2", MeterID: "mtr_a2"}
	default:
		return domain.PlanPrice{ID: "prc_c", MeterID: "mtr_c"}
	}
}

func (p countingPricing) PricesFromPins(_ context.Context, _ string, pins []pricing.PlanPin) (pricing.PinsRead, error) {
	*p.reads++
	readAt := p.end
	if !p.readAt.IsZero() {
		readAt = p.readAt
	}
	out := pricing.PinsRead{ReadAt: readAt, Prices: make([]domain.PricesFromPin, len(pins))}
	for i, pin := range pins {
		*p.pins = append(*p.pins, pin.PlanID+"@"+pin.At.Format("02 15:04"))
		out.Prices[i] = domain.PricesFromPin{AtPin: []domain.PlanPrice{p.priceAt(pin.PlanID, pin.At)}}
	}
	return out, nil
}

// Ingest reads a customer's open period on every event. The prices each plan
// has at its pin are one read, however many plans the period has. Only the
// period's plans are read, at their pins: not the plans from the period end
// on. And the floor is the first billing interval's start.
//
// Mutation: read each (plan, pin) on its own, and the two plans below cost
// two reads.
func TestUsageOpenPeriods_ReadsPlanPricesOnce(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	reads := 0
	var pins []string
	a := usageOpenPeriods{
		subs:    openPeriodsSubs{start: start, end: end},
		pricing: countingPricing{end: end, reads: &reads, pins: &pins},
	}
	p, err := a.OpenPeriod(context.Background(), "ten_open", "cus_open")
	if err != nil || p == nil {
		t.Fatalf("OpenPeriod = %v, %v", p, err)
	}
	if reads != 1 {
		t.Errorf("plan price reads = %d, want 1", reads)
	}
	atPin := map[string]string{}
	for planID, ps := range p.Plans {
		for m := range ps.ByMeter {
			atPin[planID] += m
		}
	}
	if want := map[string]string{"pln_a": "mtr_a", "pln_c": "mtr_c"}; fmt.Sprint(atPin) != fmt.Sprint(want) {
		t.Errorf("prices at the period start = %v, want %v", atPin, want)
	}
	slices.Sort(pins)
	if want := []string{"pln_a@01 15:00", "pln_c@10 00:00"}; fmt.Sprint(pins) != fmt.Sprint(want) {
		t.Errorf("pins read = %v, want %v", pins, want)
	}
	if p.Floor == nil || !p.Floor.Equal(start) {
		t.Errorf("floor = %v, want the first billing interval's start %v, not the start instant", p.Floor, start)
	}
}

// A plan's prices draw a flag only when its pin had passed at the read: a
// pin before the read's clock. At a pin still ahead, or at the clock
// itself, a price saved now can still be in force, so the set is Ahead.
//
// Mutation: compare with After, and pln_c, pinned at the read's clock, is
// not Ahead. Never set Ahead, and pln_c is not Ahead either.
func TestUsageOpenPeriods_APinNotPassedAtTheReadIsAhead(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	reads := 0
	var pins []string
	a := usageOpenPeriods{
		subs:    openPeriodsSubs{start: start, end: end},
		pricing: countingPricing{end: end, readAt: start.AddDate(0, 0, 9), reads: &reads, pins: &pins},
	}
	p, err := a.OpenPeriod(context.Background(), "ten_open", "cus_open")
	if err != nil || p == nil {
		t.Fatalf("OpenPeriod = %v, %v", p, err)
	}
	if p.Plans["pln_a"].Ahead || !p.Plans["pln_c"].Ahead {
		t.Errorf("ahead: pln_a %v, pln_c %v; want pln_a passed (pinned on the 1st) and pln_c ahead (pinned at the read)", p.Plans["pln_a"].Ahead, p.Plans["pln_c"].Ahead)
	}
}

// joinedSubs answers one active subscription, sub_new, in its first period,
// which started at midnight; the subscription started at 15:00, on
// pln_start. An earlier release moved it to pln_back at 16:00, to pln_prev
// at 18:00 and back to pln_back on the 10th.
type joinedSubs struct {
	start, end time.Time
	ended      []domain.SubscriptionIntervals
}

// ListCustomerEndedCoverage answers s.ended for sub_new.
func (s joinedSubs) ListCustomerEndedCoverage(_ context.Context, _, _, excludeSubID string, _, _ time.Time) ([]domain.SubscriptionIntervals, error) {
	if excludeSubID != "sub_new" {
		return nil, nil
	}
	return s.ended, nil
}

func (s joinedSubs) times() (started, toBack, toPrev, backAgain time.Time) {
	return s.start.Add(15 * time.Hour), s.start.Add(16 * time.Hour), s.start.Add(18 * time.Hour), s.start.AddDate(0, 0, 9).Add(12 * time.Hour)
}

func (s joinedSubs) ActiveByCustomer(context.Context, string, string) (domain.Subscription, bool, error) {
	started, _, _, _ := s.times()
	return domain.Subscription{
		ID: "sub_new", Status: domain.SubscriptionActive, CreatedAt: started, PlanID: "pln_back",
		CurrentBillingPeriodStart: &s.start, CurrentBillingPeriodEnd: &s.end, StartedAt: &started,
	}, true, nil
}

// ListPlanIntervals answers sub_new's billing intervals, one row per plan
// after another; its first opens at the period start (ADR-012).
func (s joinedSubs) ListPlanIntervals(context.Context, string, string) ([]domain.PlanInterval, error) {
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
	panic("not read by OpenPeriod")
}

func (p pinRecorder) PricesFromPins(_ context.Context, _ string, pins []pricing.PlanPin) (pricing.PinsRead, error) {
	out := pricing.PinsRead{ReadAt: p.end, Prices: make([]domain.PricesFromPin, len(pins))}
	for i, pin := range pins {
		if pin.At.Before(p.end) {
			p.pins[pin.PlanID] = pin.At
		}
		out.Prices[i] = domain.PricesFromPin{AtPin: []domain.PlanPrice{{ID: "prc_" + pin.PlanID, MeterID: "mtr_" + pin.PlanID}}}
	}
	return out, nil
}

// Ingest reads the prices of each plan of the period at its pin of the
// period, the one the close prices it at (ADR-130 §4 step 3, amended
// 2026-10-26): the first instant in the period the subscription was on the
// plan, the subscription's start, or a plan change an earlier release made.
// A plan left and joined again in the period keeps the first join, and a
// plan changed away from is read too.
//
// Mutation: read every plan at the period start, and the plans are read at
// midnight. Pin a plan at its last join, and pln_back is read at
// the 10th.
func TestUsageOpenPeriods_PinsEachPlanWhereItWasFirstJoined(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	rec := pinRecorder{end: end, pins: map[string]time.Time{}}
	subs := joinedSubs{start: start, end: end}
	a := usageOpenPeriods{subs: subs, pricing: rec}
	if _, err := a.OpenPeriod(context.Background(), "ten_open", "cus_open"); err != nil {
		t.Fatalf("OpenPeriod: %v", err)
	}
	started, toBack, toPrev, _ := subs.times()
	want := map[string]time.Time{
		"pln_start": started,
		"pln_back":  toBack,
		"pln_prev":  toPrev,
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
// period by, read from the subscription's billing intervals: a plan changed
// away from in the period keeps its stretch.
//
// Mutation: build stretches from the current plan → pln_start, pln_prev and
// the first pln_back stretch are missing.
func TestUsageOpenPeriods_StretchesAreTheClosesStretches(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	subs := joinedSubs{start: start, end: end}
	a := usageOpenPeriods{subs: subs, pricing: pinRecorder{end: end, pins: map[string]time.Time{}}}
	got, err := a.OpenPeriod(context.Background(), "ten_open", "cus_open")
	if err != nil || got == nil {
		t.Fatalf("OpenPeriod = %v, %v", got, err)
	}
	_, toBack, toPrev, backAgain := subs.times()
	spans := func(p *usage.OpenPeriod) []string {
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
	if g := spans(got); fmt.Sprint(g) != fmt.Sprint(wantNew) {
		t.Errorf("sub_new stretches =\n%v\nwant\n%v", g, wantNew)
	}
}

// Ingest classifies an event of a meter by the windows the close bills the
// meter's usage over (billing.PeriodPlan.UsageWindows): pln_back's two
// stretches give mtr_pln_back two windows, and an earlier subscription that
// stopped covering mtr_pln_start at 15:30 moves that meter's window start
// there.
//
// Mutation: build the windows without the coverage ends → pln_start's window
// starts at the period start.
func TestUsageOpenPeriods_WindowsAreTheClosesWindows(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	covered := start.Add(15*time.Hour + 30*time.Minute)
	// The earlier subscription was on pln_start, which prices mtr_pln_start
	// (pinRecorder), until 15:30.
	earlier := start.AddDate(0, -1, 0)
	subs := joinedSubs{start: start, end: end, ended: []domain.SubscriptionIntervals{{
		Subscription: domain.Subscription{ID: "sub_old", StartedAt: &earlier, CurrentBillingPeriodStart: &start, CurrentBillingPeriodEnd: &end},
		Intervals:    []domain.PlanInterval{{PlanID: "pln_start", StartsAt: earlier, EndsAt: &covered}},
	}}}
	a := usageOpenPeriods{subs: subs, pricing: pinRecorder{end: end, pins: map[string]time.Time{}}}
	got, err := a.OpenPeriod(context.Background(), "ten_open", "cus_open")
	if err != nil || got == nil {
		t.Fatalf("OpenPeriod = %v, %v", got, err)
	}
	_, toBack, toPrev, backAgain := subs.times()
	f := func(t time.Time) string { return t.Format("02 15:04") }
	windows := func(meterID string) string {
		var out []string
		for _, w := range got.Windows[meterID] {
			out = append(out, fmt.Sprintf("[%s, %s)", f(w.From), f(w.To)))
		}
		return fmt.Sprint(out)
	}
	if g, w := windows("mtr_pln_back"), fmt.Sprint([]string{fmt.Sprintf("[%s, %s)", f(toBack), f(toPrev)), fmt.Sprintf("[%s, %s)", f(backAgain), f(end))}); g != w {
		t.Errorf("mtr_pln_back windows = %s, want %s: one window per stretch", g, w)
	}
	if g, w := windows("mtr_pln_start"), fmt.Sprint([]string{fmt.Sprintf("[%s, %s)", f(covered), f(toBack))}); g != w {
		t.Errorf("mtr_pln_start windows = %s, want %s: from the earlier subscription's coverage end", g, w)
	}
}
