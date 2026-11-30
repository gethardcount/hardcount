package subscription

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// A read error fails the step; only "not found" (genuinely not set) skips.
// Each test's old-code behaviour carried on with the read silently skipped.

var errReadBlip = errors.New("connection reset")

// blipOnceStore fails the FIRST Get it is asked for, then serves normally —
// the shape of a transient DB blip on the handler's snapshot read. A store
// that always failed would also fail the mutation itself and could not tell
// the old code from the new.
type blipOnceStore struct {
	*memStore
	failGet bool
}

func (b *blipOnceStore) Get(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	if b.failGet {
		b.failGet = false
		return domain.Subscription{}, errReadBlip
	}
	return b.memStore.Get(ctx, tenantID, id)
}

type errProfileReader struct{ err error }

func (e errProfileReader) GetBillingProfile(context.Context, string, string) (domain.CustomerBillingProfile, error) {
	return domain.CustomerBillingProfile{}, e.err
}

func (e errProfileReader) GetBillingProfileTx(context.Context, *sql.Tx, string) (domain.CustomerBillingProfile, error) {
	return domain.CustomerBillingProfile{}, e.err
}

type errCustomerReader struct{ err error }

func (e errCustomerReader) Get(context.Context, string, string) (domain.Customer, error) {
	return domain.Customer{}, e.err
}

// The outgoing plan of a plan change pins the currency; a read error used to
// drop it, so a change to another currency passed.
func TestCurrencyPin_OutgoingPlanReadErrorFails(t *testing.T) {
	svc := NewService(newMemStore(), nil)
	svc.SetPlanReader(&fakePlanReader{plans: map[string]domain.Plan{
		"pln_eur": {ID: "pln_eur", Code: "eur", Currency: "EUR"},
	}}) // "pln_out" is unreadable
	if err := svc.rejectCurrencyMismatch(context.Background(), "t1", "cus_1", "", "pln_eur", "pln_out"); err == nil {
		t.Fatal("outgoing plan unreadable: err = nil, want an error")
	}
}

// A billing-profile read error fails the pin; a missing profile does not.
func TestCurrencyPin_ProfileReadErrorFails(t *testing.T) {
	svc := NewService(newMemStore(), nil)
	svc.SetPlanReader(&fakePlanReader{plans: map[string]domain.Plan{
		"pln_usd": {ID: "pln_usd", Code: "usd", Currency: "USD"},
	}})
	svc.SetProfileReader(errProfileReader{err: errReadBlip})
	if err := svc.rejectCurrencyMismatch(context.Background(), "t1", "cus_1", "", "pln_usd", ""); !errors.Is(err, errReadBlip) {
		t.Fatalf("profile read error: err = %v, want the read error", err)
	}
	svc.SetProfileReader(errProfileReader{err: errs.ErrNotFound})
	if err := svc.rejectCurrencyMismatch(context.Background(), "t1", "cus_1", "", "pln_usd", ""); err != nil {
		t.Fatalf("no profile: err = %v, want nil", err)
	}
}

// A customer read error fails Create with nothing written, never skipping
// the archived guard.
func TestCreate_CustomerReadErrorFails(t *testing.T) {
	store := newMemStore()
	svc := NewService(store, nil)
	svc.SetCustomerReader(errCustomerReader{err: errReadBlip})
	_, err := svc.Create(context.Background(), "t1", CreateInput{
		Code: "s-cust-blip", DisplayName: "S", CustomerID: "cus_1",
		PlanID: "pln_1",
	})
	if !errors.Is(err, errReadBlip) {
		t.Fatalf("err = %v, want the customer read error", err)
	}
	if n := len(store.subs); n != 0 {
		t.Fatalf("subscriptions written: %d, want 0", n)
	}
}

func withTenantRoute(req *http.Request, tenantID string, params map[string]string) *http.Request {
	rctx := chi.NewRouteContext()
	for k, v := range params {
		rctx.URLParams.Add(k, v)
	}
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
	return req.WithContext(auth.WithTenantID(ctx, tenantID))
}

func blipHandler(t *testing.T) (*Handler, *blipOnceStore, string) {
	t.Helper()
	mem := newMemStore()
	subID := seedSubAt(t, mem, "t1", "cus_1", "plan_existing", proPeriodStart, proPeriodEnd)
	store := &blipOnceStore{memStore: mem}
	svc := NewService(store, nil)
	svc.SetPlanReader(&plansMock{plans: map[string]domain.Plan{
		"plan_existing": {ID: "plan_existing", Name: "Basic", BaseAmountCents: 1000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
		"plan_new":      {ID: "plan_new", Name: "Pro", BaseAmountCents: 2000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
	}})
	return NewHandler(svc), store, subID
}

func proCtx() context.Context { return clock.WithEffectiveNow(context.Background(), proNow) }

// Plan change: a subscription read error fails the change with nothing
// scheduled.
func TestSchedulePlanChange_SubReadErrorFailsWithNothingChanged(t *testing.T) {
	h, store, subID := blipHandler(t)
	store.failGet = true
	body, _ := json.Marshal(PlanChangeInput{PlanID: "plan_new"})
	req := withTenantRoute(httptest.NewRequestWithContext(proCtx(), http.MethodPost, "/subscriptions/"+subID+"/schedule-plan-change", bytes.NewReader(body)), "t1", map[string]string{"id": subID})
	rr := httptest.NewRecorder()
	h.schedulePlanChange(rr, req)
	if rr.Code < 500 {
		t.Fatalf("status = %d, want 5xx. body=%s", rr.Code, rr.Body.String())
	}
	if sub := store.subs[subID]; sub.PendingPlanID != "" {
		t.Fatalf("plan %s scheduled, want none", sub.PendingPlanID)
	}
}
