package billing

import (
	"context"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A closer prices its meters in order of ID, so a failure names the same meter
// on every run.
func TestCloser_FailureNamesTheSameMeterEveryRun(t *testing.T) {
	engine, subs, _, pricing, _ := setupEngine()
	// A negative rate fails ComputeAmountCents on every meter.
	pricing.prices["pln_1"] = []domain.PlanPrice{perUnit("prc_api", "mtr_api", -1), perUnit("prc_storage", "mtr_storage", -1)}
	sub := subs.subs["sub_1"]
	ps, pe := *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd
	for i := 0; i < 16; i++ {
		_, _, err := engine.buildLineItems(context.Background(), sub, ps, pe, "USD", false, unpricedUsage{})
		if err == nil || !strings.Contains(err.Error(), "for meter mtr_api price prc_api:") {
			t.Fatalf("run %d: close err = %v, want the first meter by id (mtr_api) named", i, err)
		}
		_, _, err = engine.unbilledUsageCents(context.Background(), sub)
		if err == nil || !strings.Contains(err.Error(), "for meter mtr_api price prc_api:") {
			t.Fatalf("run %d: live balance err = %v, want the first meter by id (mtr_api) named", i, err)
		}
	}
}
