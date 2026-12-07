package subscription

import (
	"context"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// onePlanRig is the subscription service on real Postgres, with one customer.
type onePlanRig struct {
	t        *testing.T
	db       *postgres.DB
	ctx      context.Context
	tenantID string
	custID   string
	store    *PostgresStore
	svc      *Service
}

func newOnePlanRig(t *testing.T, name string) *onePlanRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	r := &onePlanRig{t: t, db: db, ctx: ctx, tenantID: tenantID, store: NewPostgresStore(db)}
	r.custID = r.customer("cus_one_plan")
	r.svc = NewService(r.store, nil)
	r.svc.SetPlanReader(pricing.NewPostgresStore(db))
	return r
}

func (r *onePlanRig) customer(externalID string) string {
	r.t.Helper()
	c, err := customer.NewPostgresStore(r.db).Create(r.ctx, r.tenantID, domain.Customer{ExternalID: externalID, DisplayName: externalID})
	if err != nil {
		r.t.Fatalf("create customer: %v", err)
	}
	return c.ID
}

func (r *onePlanRig) plan(code string) string {
	r.t.Helper()
	return createPlanPricing(r.t, r.db, r.ctx, r.tenantID, domain.Plan{
		Code: code, Name: code, Currency: "USD",
		Status: domain.PlanActive,
	}).ID
}

func (r *onePlanRig) create(custID, code, planID string) (domain.Subscription, error) {
	return r.svc.Create(r.ctx, r.tenantID, CreateInput{
		Code: code, DisplayName: code, CustomerID: custID, PlanID: planID,
	})
}

func (r *onePlanRig) mustCreate(custID, code, planID string) domain.Subscription {
	r.t.Helper()
	sub, err := r.create(custID, code, planID)
	if err != nil {
		r.t.Fatalf("create %s: %v", code, err)
	}
	return sub
}

// wantCustomerHasPlan checks err is the 409 customer_has_plan.
func wantCustomerHasPlan(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, errs.ErrAlreadyExists) || errs.Code(err) != "customer_has_plan" || errs.Field(err) != "customer_id" {
		t.Errorf("%s: %v, want customer_has_plan", what, err)
	}
}

// A customer has one active subscription at a time: a second create, on any
// plan, answers customer_has_plan. Only migration 00283's unique index
// decides it, inside the create's transaction; there is no check before.
// TestE2E_CustomerLock_TwoCreatesAtOnce holds two creates at the same moment.
//
// Mutation: drop the index's case from createInTx's error mapping, and the
// second create answers "subscription code already exists".
func TestOnePlanPerCustomer(t *testing.T) {
	r := newOnePlanRig(t, "One Plan Per Customer")
	fee, other := r.plan("fee"), r.plan("other")

	first := r.mustCreate(r.custID, "sub-first", fee)
	_, err := r.create(r.custID, "sub-second", other)
	wantCustomerHasPlan(t, "a second create on another plan", err)
	_, err = r.create(r.custID, "sub-second", fee)
	wantCustomerHasPlan(t, "a second create on the same plan", err)

	// Another customer may be on the plan.
	r.mustCreate(r.customer("cus_one_plan_other"), "sub-other-customer", fee)
	// A canceled subscription frees the customer.
	if _, err := r.svc.Cancel(r.ctx, r.tenantID, first.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	r.mustCreate(r.custID, "sub-after-cancel", other)
}
