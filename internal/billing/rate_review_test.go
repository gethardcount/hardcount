package billing

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// Review round 1 of the one rater (ADR-130 PR-1). These tests guard what the
// differential alone guarded, or did not guard at all, so they still hold
// once PR-4 deletes the old loops.

// A closer walks its meters in a fixed order, so a failure names the same
// meter on every run (and on every retry of the same subscription). It used
// to walk them in map order: a close failing on every meter named a random
// one.
func TestCloser_FailureNamesTheSameMeterEveryRun(t *testing.T) {
	engine, subs, _, pricing, _ := setupEngine()
	// A negative rate fails ComputeAmountCents on every meter.
	pricing.prices["pln_1"] = []domain.PlanPrice{perUnit("prc_api", "mtr_api", -1), perUnit("prc_storage", "mtr_storage", -1)}
	sub := subs.subs["sub_1"]
	ps, pe := *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd
	for i := 0; i < 16; i++ {
		_, _, err := engine.buildLineItems(context.Background(), sub, ps, pe, clonePlans(pricing.plans), "USD", unpricedUsage{}, netNegativeUsage{})
		if err == nil || !strings.Contains(err.Error(), "for meter mtr_api price prc_api:") {
			t.Fatalf("run %d: close err = %v, want the first meter by id (mtr_api) named", i, err)
		}
		_, _, err = engine.unbilledUsageCents(context.Background(), sub)
		if err == nil || !strings.Contains(err.Error(), "rate meter mtr_api ") {
			t.Fatalf("run %d: live balance err = %v, want the first meter by id (mtr_api) named", i, err)
		}
	}
}

// Review round 2 of the one rater (ADR-130 PR-1).

// A preview lists its usage lines by meter id, then plan id, the order the
// closers walk their windows in, so the order is the same on every call.
// With a plan the subscription left this period carrying another meter, the
// order once followed map iteration.
func TestPreview_UsageLinesInMeterIDOrder(t *testing.T) {
	engine, subs, usage, pricing, _ := setupEngine()
	for planID, meterID := range map[string]string{"pln_a": "mtr_a", "pln_b": "mtr_b"} {
		pricing.plans[planID] = domain.Plan{ID: planID, Name: planID, Currency: "USD"}
		pricing.meters[meterID] = domain.Meter{ID: meterID, Name: meterID, Unit: "calls"}
		pricing.prices[planID] = []domain.PlanPrice{perUnit("prc_"+meterID, meterID, 2500)}
		usage.totals[meterID] = 10
	}
	day := func(d int) time.Time { return time.Date(2026, 3, d, 0, 0, 0, 0, time.UTC) }
	mar5, mar10 := day(5), day(10)
	subs.intervals = []domain.PlanInterval{
		{PlanID: "pln_b", StartsAt: day(1), EndsAt: &mar5},
		{PlanID: "pln_a", StartsAt: mar5, EndsAt: &mar10},
		{PlanID: "pln_1", StartsAt: mar10},
	}
	sub := subs.subs["sub_1"]
	ctx := context.Background()
	usageMeters := func(res PreviewResult) string {
		var ids []string
		for _, l := range res.Lines {
			if l.LineType == "usage" {
				ids = append(ids, l.MeterID)
			}
		}
		return strings.Join(ids, ",")
	}
	for i := 0; i < 20; i++ {
		closeMirror, err := engine.previewCycle(ctx, sub)
		if err != nil {
			t.Fatalf("close-mirror preview: %v", err)
		}
		if got := usageMeters(closeMirror); got != "mtr_a,mtr_api,mtr_b,mtr_storage" {
			t.Fatalf("call %d: close-mirror usage lines = %s, want mtr_a,mtr_api,mtr_b,mtr_storage", i, got)
		}
		flat, err := engine.previewWithWindow(ctx, sub, *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd)
		if err != nil {
			t.Fatalf("flat preview: %v", err)
		}
		if got := usageMeters(flat); got != "mtr_a,mtr_api,mtr_b,mtr_storage" {
			t.Fatalf("call %d: flat-window usage lines = %s, want mtr_a,mtr_api,mtr_b,mtr_storage", i, got)
		}
	}
}
