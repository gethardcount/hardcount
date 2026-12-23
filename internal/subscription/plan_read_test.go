package subscription

import (
	"context"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

var errPlanReadDown = errors.New("connection reset by peer")

// failingPlanReader answers every plan read with err.
type failingPlanReader struct{ err error }

func (f failingPlanReader) GetPlan(context.Context, string, string) (domain.Plan, error) {
	return domain.Plan{}, f.err
}

// A plan that does not exist is refused on plan_id, a 422, with nothing
// written (#1449).
func TestMovePlan_PlanNotFoundRefused(t *testing.T) {
	mem := newMemStore()
	svc := NewTestService(mem, nil)
	svc.SetPlanReader(failingPlanReader{err: errs.ErrNotFound})
	_, err := svc.MovePlan(context.Background(), "t1", "c", "p")
	if errs.Field(err) != "plan_id" {
		t.Fatalf("err = %v (field %q), want a 422 on plan_id", err, errs.Field(err))
	}
	if len(mem.subs) != 0 {
		t.Fatalf("%d subscriptions written, want none", len(mem.subs))
	}
}

// Any other plan read error stops the move with that error, which answers
// 500 and is logged, not a 422 that says the plan does not exist (#1560).
func TestMovePlan_PlanReadErrorStops(t *testing.T) {
	mem := newMemStore()
	svc := NewTestService(mem, nil)
	svc.SetPlanReader(failingPlanReader{err: errPlanReadDown})
	_, err := svc.MovePlan(context.Background(), "t1", "c", "p")
	if !errors.Is(err, errPlanReadDown) || errors.Is(err, errs.ErrValidation) {
		t.Fatalf("err = %v, want the read's error, not a 422", err)
	}
	if len(mem.subs) != 0 {
		t.Fatalf("%d subscriptions written, want none", len(mem.subs))
	}
}
