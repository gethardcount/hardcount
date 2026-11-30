package subscription

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

var errPlanReadDown = errors.New("connection reset by peer")

// failingPlanReader answers every plan read with err.
type failingPlanReader struct{ err error }

func (f failingPlanReader) GetPlan(context.Context, string, string) (domain.Plan, error) {
	return domain.Plan{}, f.err
}

// TestCreate_PlanReadErrorOrNoIntervalStops: the plan's billing interval
// anchors the first period, so a plan that cannot be read, or has no
// interval, stops the create with nothing written (#1449). It never anchors
// the period as monthly: a yearly plan would get a one-month first period,
// billed as a month. A plan that cannot be read is refused on plan_id.
// Mutation-verify: anchor as monthly on an empty interval → the second
// subtest writes a subscription.
func TestCreate_PlanReadErrorOrNoIntervalStops(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2025, 11, 29, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		plans PlanReader
		field string
	}{
		{"plan read error", failingPlanReader{err: errPlanReadDown}, "plan_id"},
		{"plan with no interval", &fakePlanReader{plans: map[string]domain.Plan{"p": {ID: "p"}}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := newMemStore()
			svc := NewService(mem, clock.NewFake(now))
			svc.SetPlanReader(tc.plans)
			_, err := svc.Create(ctx, "t1", CreateInput{Code: "now", DisplayName: "n", CustomerID: "c", PlanID: "p"})
			if err == nil || errs.Field(err) != tc.field {
				t.Fatalf("err = %v (field %q), want an error on field %q", err, errs.Field(err), tc.field)
			}
			if len(mem.subs) != 0 {
				t.Fatalf("%d subscriptions written, want none", len(mem.subs))
			}
		})
	}
}
