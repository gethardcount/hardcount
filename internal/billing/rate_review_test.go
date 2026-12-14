package billing

import (
	"context"
	"strings"
	"testing"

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
		_, _, err := engine.buildLineItems(context.Background(), sub, ps, pe, "USD", unpricedUsage{}, netNegativeUsage{})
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
