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

// A plan that cannot be read stops the move, refused on plan_id, with
// nothing written (#1449).
func TestMovePlan_PlanReadErrorStops(t *testing.T) {
	mem := newMemStore()
	svc := NewService(mem, nil)
	svc.SetPlanReader(failingPlanReader{err: errPlanReadDown})
	_, err := svc.MovePlan(context.Background(), "t1", "c", "p")
	if err == nil || errs.Field(err) != "plan_id" {
		t.Fatalf("err = %v (field %q), want an error on plan_id", err, errs.Field(err))
	}
	if len(mem.subs) != 0 {
		t.Fatalf("%d subscriptions written, want none", len(mem.subs))
	}
}
