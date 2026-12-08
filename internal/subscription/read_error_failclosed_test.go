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

// A billing-profile read error fails a move with nothing written; a missing
// profile does not.
func TestMovePlan_ProfileReadErrorFails(t *testing.T) {
	store := newMemStore()
	svc := newPlanSvc(store, nil)
	svc.SetProfileReader(errProfileReader{err: errReadBlip})
	if _, err := svc.MovePlan(context.Background(), "t1", "cus_1", "pln_1"); !errors.Is(err, errReadBlip) {
		t.Fatalf("profile read error: err = %v, want the read error", err)
	}
	if n := len(store.subs); n != 0 {
		t.Fatalf("subscriptions written: %d, want 0", n)
	}
	svc.SetProfileReader(errProfileReader{err: errs.ErrNotFound})
	if _, err := svc.MovePlan(context.Background(), "t1", "cus_1", "pln_1"); err != nil {
		t.Fatalf("no profile: err = %v, want nil", err)
	}
}
