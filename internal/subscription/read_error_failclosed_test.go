package subscription

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// A read error fails the step; only "not found" (genuinely not set) skips.
// Each test's old-code behaviour carried on with the read silently skipped.

var errReadBlip = errors.New("connection reset")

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

// A billing-profile read error fails a create with nothing written; a
// missing profile does not.
func TestCreate_ProfileReadErrorFails(t *testing.T) {
	store := newMemStore()
	svc := NewService(store, nil)
	svc.SetPlanReader(&fakePlanReader{plans: map[string]domain.Plan{
		"pln_usd": {ID: "pln_usd", Code: "usd", Currency: "USD", BillingInterval: domain.BillingMonthly},
	}})
	create := func(code string) error {
		_, err := svc.Create(context.Background(), "t1", CreateInput{
			Code: code, DisplayName: "S", CustomerID: "cus_1", PlanID: "pln_usd",
		})
		return err
	}
	svc.SetProfileReader(errProfileReader{err: errReadBlip})
	if err := create("s-profile-blip"); !errors.Is(err, errReadBlip) {
		t.Fatalf("profile read error: err = %v, want the read error", err)
	}
	if n := len(store.subs); n != 0 {
		t.Fatalf("subscriptions written: %d, want 0", n)
	}
	svc.SetProfileReader(errProfileReader{err: errs.ErrNotFound})
	if err := create("s-no-profile"); err != nil {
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
