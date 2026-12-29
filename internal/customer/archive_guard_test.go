package customer

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// fakeSubChecker satisfies SubscriptionChecker with canned answers.
type fakeSubChecker struct {
	currency SubscriptionCurrency
	err      error
}

func (f *fakeSubChecker) PlanCurrency(_ context.Context, _ *sql.Tx, _ string) (SubscriptionCurrency, error) {
	return f.currency, f.err
}

// fakePlanEnder counts an archive's calls to PlanEnder. end answers
// ErrPlanChanged the first `changed` times.
type fakePlanEnder struct {
	changed                     int
	prepared, ended, afterCalls int
}

func (f *fakePlanEnder) PrepareEndPlan(context.Context, string, string) (func(*sql.Tx) error, func(), error) {
	f.prepared++
	return func(*sql.Tx) error {
		if f.changed > 0 {
			f.changed--
			return ErrPlanChanged
		}
		f.ended++
		return nil
	}, func() { f.afterCalls++ }, nil
}

func newArchiveTestSvc(t *testing.T, checker SubscriptionChecker, ender PlanEnder) (*Service, domain.Customer) {
	t.Helper()
	svc := testparts.Fill(NewService(newMemoryStore()))
	if checker != nil {
		svc.SetSubscriptionChecker(checker)
	}
	if ender != nil {
		svc.SetPlanEnder(ender)
	}
	cust, err := svc.Create(context.Background(), "t1", CreateInput{
		ExternalID: "cus_guard", DisplayName: "Guard", Email: "g@example.test",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return svc, cust
}

// An archive ends the plan on its transaction, then runs the end's
// after-commit step (ADR-067, amended 2026-12-08). A plan that changed while
// its end was priced is priced again once; a second change answers 409
// concurrent_change, and the customer stays active.
func TestArchive_EndsThePlan(t *testing.T) {
	for name, tc := range map[string]struct {
		changed, wantPrepared, wantEnded int
	}{
		"ends it":             {0, 1, 1},
		"priced again once":   {1, 2, 1},
		"changed on each try": {2, 2, 0},
	} {
		t.Run(name, func(t *testing.T) {
			ender := &fakePlanEnder{changed: tc.changed}
			svc, cust := newArchiveTestSvc(t, nil, ender)
			_, err := svc.Update(context.Background(), "t1", cust.ID, UpdateInput{Status: "archived"})
			got, _ := svc.Get(context.Background(), "t1", cust.ID)
			if tc.wantEnded == 0 {
				if errs.Code(err) != "concurrent_change" || got.Status == domain.CustomerStatusArchived {
					t.Fatalf("archive: %v, status %s; want concurrent_change and still active", err, got.Status)
				}
			} else if err != nil || got.Status != domain.CustomerStatusArchived {
				t.Fatalf("archive: %v, status %s; want archived", err, got.Status)
			}
			if ender.prepared != tc.wantPrepared || ender.ended != tc.wantEnded || ender.afterCalls != tc.wantEnded {
				t.Errorf("prepared %d, ended %d, after-commit %d; want %d, %d, %d",
					ender.prepared, ender.ended, ender.afterCalls, tc.wantPrepared, tc.wantEnded, tc.wantEnded)
			}
		})
	}
}

// Unarchiving ends nothing and gives no plan back.
func TestUnarchive_EndsNothing(t *testing.T) {
	ender := &fakePlanEnder{}
	svc, cust := newArchiveTestSvc(t, nil, ender)
	if _, err := svc.Update(context.Background(), "t1", cust.ID, UpdateInput{Status: "archived"}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	upd, err := svc.Update(context.Background(), "t1", cust.ID, UpdateInput{Status: "active"})
	if err != nil || upd.Status != domain.CustomerStatusActive || ender.prepared != 1 {
		t.Fatalf("unarchive: %v, status %s, ends prepared %d; want active and 1", err, upd.Status, ender.prepared)
	}
}

// TestArchive_FailsClosedWithoutPlanEnder: an archive that cannot end the
// plan is refused, not saved with the plan still billing.
func TestArchive_FailsClosedWithoutPlanEnder(t *testing.T) {
	svc, cust := newArchiveTestSvc(t, nil, nil)
	if _, err := svc.Update(context.Background(), "t1", cust.ID, UpdateInput{Status: "archived"}); err == nil {
		t.Fatal("archive without a wired plan ender must fail closed")
	}
}

// TestBillingProfileCurrency_FailsClosedWithoutChecker: with no checker
// wired, a profile currency is refused, as an archive is. Saved unchecked, it
// could relabel a subscription's prices in another currency. A profile with
// no currency checks nothing, so it still saves.
func TestBillingProfileCurrency_FailsClosedWithoutChecker(t *testing.T) {
	svc, cust := newArchiveTestSvc(t, nil, nil)
	if _, err := svc.UpsertBillingProfile(context.Background(), "t1", domain.CustomerBillingProfile{
		CustomerID: cust.ID, Currency: "USD",
	}); err == nil {
		t.Fatal("profile currency without a wired checker must fail closed")
	}
	if _, err := svc.GetBillingProfile(context.Background(), "t1", cust.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("the refused profile was saved: GetBillingProfile err = %v, want not found", err)
	}
	if _, err := svc.UpsertBillingProfile(context.Background(), "t1", domain.CustomerBillingProfile{
		CustomerID: cust.ID, LegalName: "Guard Co",
	}); err != nil {
		t.Fatalf("profile with no currency: %v", err)
	}
}

// TestBillingProfileCurrency_Guard locks the ADR-067 currency rules: format
// validation + normalization always; mismatch vs a billing subscription's
// plan currency → 409.
func TestBillingProfileCurrency_Guard(t *testing.T) {
	// Mismatch: a subscription priced in USD, profile wants EUR.
	svc, cust := newArchiveTestSvc(t, &fakeSubChecker{currency: SubscriptionCurrency{PlanName: "Acme Pro", Currency: "USD"}}, nil)
	_, err := svc.UpsertBillingProfile(context.Background(), "t1", domain.CustomerBillingProfile{
		CustomerID: cust.ID, Currency: "EUR",
	})
	if !errors.Is(err, errs.ErrInvalidState) {
		t.Fatalf("EUR profile over USD plan: err = %v, want InvalidState (silent re-denomination)", err)
	}
	if !strings.Contains(err.Error(), `plan "Acme Pro"`) {
		t.Errorf("409 message must name the conflicting plan: %q", err.Error())
	}

	// Match (case-normalized): "usd" → stored "USD", allowed.
	bp, err := svc.UpsertBillingProfile(context.Background(), "t1", domain.CustomerBillingProfile{
		CustomerID: cust.ID, Currency: "usd",
	})
	if err != nil {
		t.Fatalf("matching currency rejected: %v", err)
	}
	if bp.Currency != "USD" {
		t.Errorf("currency stored as %q, want canonical UPPERCASE USD", bp.Currency)
	}

	// Format: garbage code → 400 regardless of subs.
	_, err = svc.UpsertBillingProfile(context.Background(), "t1", domain.CustomerBillingProfile{
		CustomerID: cust.ID, Currency: "EURO",
	})
	if !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("invalid code EURO: err = %v, want validation error", err)
	}
}
