package customer

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// fakeSubChecker satisfies SubscriptionChecker with canned answers.
type fakeSubChecker struct {
	subs       []NonTerminalSubscription
	currencies []SubscriptionCurrency
	err        error
}

func (f *fakeSubChecker) NonTerminalForCustomer(_ context.Context, _ *sql.Tx, _ string) ([]NonTerminalSubscription, error) {
	return f.subs, f.err
}

func (f *fakeSubChecker) PlanCurrencies(_ context.Context, _ *sql.Tx, _ string) ([]SubscriptionCurrency, error) {
	return f.currencies, f.err
}

func newArchiveTestSvc(t *testing.T, checker SubscriptionChecker) (*Service, domain.Customer) {
	t.Helper()
	svc := NewService(newMemoryStore())
	if checker != nil {
		svc.SetSubscriptionChecker(checker)
	}
	cust, err := svc.Create(context.Background(), "t1", CreateInput{
		ExternalID: "cus_guard", DisplayName: "Guard", Email: "g@example.test",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return svc, cust
}

// TestArchive_BlockedWhileSubsBill locks ADR-067: archive is a 409-BLOCK
// while ANY subscription still bills (active / active-with-scheduled-cancel),
// never an auto-cancel. Mutation seam: remove the checker call in Update and
// every blocked case silently archives.
func TestArchive_BlockedWhileSubsBill(t *testing.T) {
	for _, status := range []string{"active", "active(scheduled-cancel)"} {
		t.Run(status, func(t *testing.T) {
			svc, cust := newArchiveTestSvc(t, &fakeSubChecker{subs: []NonTerminalSubscription{{ID: "sub_1", Status: status}}})
			_, err := svc.Update(context.Background(), "t1", cust.ID, UpdateInput{Status: "archived"})
			if !errors.Is(err, errs.ErrInvalidState) {
				t.Fatalf("archive with %s sub: err = %v, want InvalidState (409)", status, err)
			}
			if !strings.Contains(err.Error(), "sub_1") {
				t.Errorf("409 message must name the blocking subscription: %q", err.Error())
			}
			got, _ := svc.Get(context.Background(), "t1", cust.ID)
			if got.Status == domain.CustomerStatusArchived {
				t.Fatal("customer archived despite billing subscriptions")
			}
		})
	}
}

// TestArchiveBlockedMessage locks the refusal's wording: subscriptions by
// name (the id only when a subscription has no name), the count, and the
// pronoun that matches it. The dashboard shows this sentence as the toast
// body, so an id here is an id on screen.
func TestArchiveBlockedMessage(t *testing.T) {
	cases := []struct {
		name string
		subs []NonTerminalSubscription
		want string
	}{
		{"one named", []NonTerminalSubscription{{ID: "hc_sub_1", Name: "Pro monthly"}},
			"This customer has 1 subscription that still bills (Pro monthly). Cancel it first; archiving doesn't stop billing."},
		{"two, one unnamed", []NonTerminalSubscription{{ID: "hc_sub_1", Name: "Pro monthly"}, {ID: "hc_sub_2"}},
			"This customer has 2 subscriptions that still bill (Pro monthly, hc_sub_2). Cancel them first; archiving doesn't stop billing."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := archiveBlockedMessage(tc.subs); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// TestArchive_AllowedWhenOnlyTerminalSubs: canceled-only (checker reports
// nothing non-terminal) → archive succeeds; unarchive always succeeds.
func TestArchive_AllowedWhenOnlyTerminalSubs(t *testing.T) {
	svc, cust := newArchiveTestSvc(t, &fakeSubChecker{})
	upd, err := svc.Update(context.Background(), "t1", cust.ID, UpdateInput{Status: "archived"})
	if err != nil {
		t.Fatalf("archive with no billing subs: %v", err)
	}
	if upd.Status != domain.CustomerStatusArchived {
		t.Fatalf("status = %s, want archived", upd.Status)
	}
	// Unarchive is never guarded.
	upd, err = svc.Update(context.Background(), "t1", cust.ID, UpdateInput{Status: "active"})
	if err != nil || upd.Status != domain.CustomerStatusActive {
		t.Fatalf("unarchive: err=%v status=%s", err, upd.Status)
	}
}

// TestArchive_FailsClosedWithoutChecker: an unwired checker must refuse the
// archive rather than silently permit one that keeps billing.
func TestArchive_FailsClosedWithoutChecker(t *testing.T) {
	svc, cust := newArchiveTestSvc(t, nil)
	_, err := svc.Update(context.Background(), "t1", cust.ID, UpdateInput{Status: "archived"})
	if err == nil {
		t.Fatal("archive without a wired checker must fail closed")
	}
}

// TestBillingProfileCurrency_FailsClosedWithoutChecker: with no checker
// wired, a profile currency is refused, as an archive is. Saved unchecked, it
// could relabel a subscription's prices in another currency. A profile with
// no currency checks nothing, so it still saves.
func TestBillingProfileCurrency_FailsClosedWithoutChecker(t *testing.T) {
	svc, cust := newArchiveTestSvc(t, nil)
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
	svc, cust := newArchiveTestSvc(t, &fakeSubChecker{currencies: []SubscriptionCurrency{
		{Code: "sub-1", Currency: "USD"},
	}})
	_, err := svc.UpsertBillingProfile(context.Background(), "t1", domain.CustomerBillingProfile{
		CustomerID: cust.ID, Currency: "EUR",
	})
	if !errors.Is(err, errs.ErrInvalidState) {
		t.Fatalf("EUR profile over USD plan: err = %v, want InvalidState (silent re-denomination)", err)
	}
	if !strings.Contains(err.Error(), "sub-1") {
		t.Errorf("409 message must name the conflicting subscription: %q", err.Error())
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
