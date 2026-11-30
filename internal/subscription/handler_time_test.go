package subscription

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// The plan-change route runs on its request's instant: the change is stamped
// at that instant, its audit row is written, and the server's clock is never
// read.
func TestPlanChangeRoute_RunsOnTheDecidedTime(t *testing.T) {
	const tenantID = "t1"
	server := &subSteppingClock{at: proNow.Add(30 * 24 * time.Hour)}
	ctx := clock.WithEffectiveNow(auth.WithTenantID(postgres.WithLivemode(context.Background(), false), tenantID), proNow)

	store := newMemStore()
	subID := seedSubAt(t, store, tenantID, "cus_1", "plan_a", proPeriodStart, proPeriodEnd)
	svc := NewService(store, server)
	svc.SetPlanReader(&plansMock{plans: map[string]domain.Plan{
		"plan_a": {ID: "plan_a", Name: "Base A", BaseAmountCents: 2000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
		"plan_b": {ID: "plan_b", Name: "Base B", BaseAmountCents: 1000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
	}})
	h := NewHandler(svc)
	audits := &capturingAudit{}
	h.SetAuditLogger(audits)

	body, _ := json.Marshal(PlanChangeInput{PlanID: "plan_b"})
	rr := httptest.NewRecorder()
	h.schedulePlanChange(rr, planChangeRequest(ctx, http.MethodPost, subID, body))
	if rr.Code != http.StatusOK {
		t.Fatalf("plan change: %d %s", rr.Code, rr.Body.String())
	}
	if got := store.subs[subID].UpdatedAt; !got.Equal(proNow) || server.reads != 0 {
		t.Errorf("subscription stamped at %v, server clock reads %d; want %v, none", got, server.reads, proNow)
	}
	if len(audits.entries) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(audits.entries))
	}
}
