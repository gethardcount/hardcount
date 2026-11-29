package subscription

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// Each plan change the checks refuse leaves the item as it was: nothing is
// scheduled. The error names the field the API answers on.
func TestSchedulePlanChange_RefusedChangesScheduleNothing(t *testing.T) {
	now := time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC)
	ctx := context.Background()
	plans := &fakePlanReader{plans: map[string]domain.Plan{
		"p_a":    {ID: "p_a", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInAdvance, BaseAmountCents: 1000},
		"p_b":    {ID: "p_b", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInAdvance, BaseAmountCents: 2000},
		"p_arr":  {ID: "p_arr", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears, BaseAmountCents: 1000},
		"p_year": {ID: "p_year", BillingInterval: domain.BillingYearly, BaseBillTiming: domain.BillInAdvance, BaseAmountCents: 10000},
		"p_arch": {ID: "p_arch", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInAdvance, BaseAmountCents: 1000, Status: domain.PlanArchived},
	}}

	cases := []struct {
		name      string
		item      string // "" = the subscription's first item
		newPlanID string
		want      error
		wantField string
	}{
		{"no new plan", "", "", errs.ErrValidation, "new_plan_id"},
		{"unknown item", "hc_si_missing", "p_b", errs.ErrNotFound, ""},
		{"same plan", "", "p_a", errs.ErrValidation, "new_plan_id"},
		{"unknown plan", "", "p_missing", errs.ErrValidation, "new_plan_id"},
		{"archived plan", "", "p_arch", errs.ErrInvalidState, ""},
		{"other bill timing", "", "p_arr", errs.ErrValidation, "items"},
		{"mixed intervals", "", "p_year", errs.ErrValidation, "items"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			svc := NewService(store, clock.NewFake(now))
			svc.SetPlanReader(plans)
			sub, err := svc.Create(ctx, "t1", CreateInput{
				Code: "s", DisplayName: "n", CustomerID: "c",
				Items:       []CreateItemInput{{PlanID: "p_a"}, {PlanID: "p_b"}},
				BillingTime: domain.BillingTimeAnniversary,
			})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			itemID := sub.Items[0].ID
			if tc.item != "" {
				itemID = tc.item
			}

			_, err = svc.SchedulePlanChange(ctx, "t1", sub.ID, itemID, PlanChangeInput{NewPlanID: tc.newPlanID})
			if !errors.Is(err, tc.want) || errs.Field(err) != tc.wantField {
				t.Fatalf("SchedulePlanChange = %v (field %q), want %v on field %q", err, errs.Field(err), tc.want, tc.wantField)
			}
			after, err := store.Get(ctx, "t1", sub.ID)
			if err != nil {
				t.Fatalf("reload: %v", err)
			}
			for _, it := range after.Items {
				if it.PendingPlanID != "" {
					t.Errorf("item %s has plan %s scheduled after a refused change", it.ID, it.PendingPlanID)
				}
			}
		})
	}
}

// A plan change on a canceled subscription is refused, though its last
// period has days left: only an active subscription's items change.
func TestUpdateItem_CanceledSubscription_Refused(t *testing.T) {
	now := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC)
	canceledAt := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	ctx := clock.WithEffectiveNow(context.Background(), now)
	store := newMemStore()
	sub, err := store.CreateWithBill(context.Background(), "t1", domain.Subscription{
		Code: "canceled", DisplayName: "Canceled", CustomerID: "cus_1",
		Status: domain.SubscriptionCanceled, BillingTime: domain.BillingTimeAnniversary, BillingAnchorDay: 20,
		CanceledAt: &canceledAt, CurrentBillingPeriodStart: &start, CurrentBillingPeriodEnd: &end,
		Items: []domain.SubscriptionItem{{PlanID: "plan_seats", Quantity: 1}},
	}, nil)
	if err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	h := NewHandler(NewService(store, nil))

	body, _ := json.Marshal(PlanChangeInput{NewPlanID: "plan_other"})
	rr := httptest.NewRecorder()
	h.updateItem(rr, updateItemURL(auth.WithTenantID(ctx, "t1"), sub.ID, sub.Items[0].ID, body))
	if rr.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409: only an active subscription's items change. body=%s", rr.Code, rr.Body.String())
	}
	if got, _ := store.Get(context.Background(), "t1", sub.ID); got.Items[0].PendingPlanID != "" {
		t.Errorf("plan %s scheduled after the refused change, want none", got.Items[0].PendingPlanID)
	}
}

// The API refuses an unknown new_plan_id with a 422 whose param is
// new_plan_id. The subscription here has two items: the mixed-interval check
// reads the new plan too and would name param items, so the plan read has to
// run before it.
func TestUpdateItem_UnknownNewPlanAnswersOnNewPlanID(t *testing.T) {
	now := time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC)
	ctx := auth.WithTenantID(context.Background(), "t1")
	plans := &fakePlanReader{plans: map[string]domain.Plan{
		"p_a": {ID: "p_a", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInAdvance, BaseAmountCents: 1000, Currency: "USD"},
		"p_b": {ID: "p_b", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInAdvance, BaseAmountCents: 2000, Currency: "USD"},
	}}
	store := newMemStore()
	svc := NewService(store, clock.NewFake(now))
	svc.SetPlanReader(plans)
	sub, err := svc.Create(ctx, "t1", CreateInput{
		Code: "s", DisplayName: "n", CustomerID: "c",
		Items:       []CreateItemInput{{PlanID: "p_a"}, {PlanID: "p_b"}},
		BillingTime: domain.BillingTimeAnniversary,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	h := NewHandler(svc)

	itemID := sub.Items[0].ID
	rr := httptest.NewRecorder()
	h.updateItem(rr, updateItemURL(ctx, sub.ID, itemID, []byte(`{"new_plan_id":"p_missing"}`)))

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422; body %s", rr.Code, rr.Body.String())
	}
	var body respond.ErrorBody
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode the error body: %v; body %s", err, rr.Body.String())
	}
	if got := body.Error; got.Param != "new_plan_id" || got.Code != "validation_error" || got.Message != `plan "p_missing" not found` {
		t.Errorf("error param %q code %q message %q, want param new_plan_id, code validation_error, message %q",
			got.Param, got.Code, got.Message, `plan "p_missing" not found`)
	}
	item, err := store.GetItem(ctx, "t1", itemID)
	if err != nil {
		t.Fatalf("reload the item: %v", err)
	}
	if item.PlanID != "p_a" || item.PendingPlanID != "" {
		t.Errorf("item plan %q pending %q, want p_a and no pending plan", item.PlanID, item.PendingPlanID)
	}
}
