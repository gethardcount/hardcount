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

// A plan that cannot be read stops the create, refused on plan_id, with
// nothing written (#1449).
func TestCreate_PlanReadErrorStops(t *testing.T) {
	mem := newMemStore()
	svc := NewService(mem, clock.NewFake(time.Date(2025, 11, 29, 10, 0, 0, 0, time.UTC)))
	svc.SetPlanReader(failingPlanReader{err: errPlanReadDown})
	_, err := svc.Create(context.Background(), "t1", CreateInput{Code: "now", DisplayName: "n", CustomerID: "c", PlanID: "p"})
	if err == nil || errs.Field(err) != "plan_id" {
		t.Fatalf("err = %v (field %q), want an error on plan_id", err, errs.Field(err))
	}
	if len(mem.subs) != 0 {
		t.Fatalf("%d subscriptions written, want none", len(mem.subs))
	}
}
