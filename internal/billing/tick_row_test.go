package billing

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/tax"
)

// These tests run in virtual time: a wait takes its real length at once.

// slowReads makes each read of the subscription take wait, or until its context
// ends, and keeps the saved failures.
type slowReads struct {
	*mockSubs
	wait  func(read int) time.Duration
	reads int
	saved []subscription.BillingFailureWrite
}

func (s *slowReads) Get(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	s.reads++
	select {
	case <-time.After(s.wait(s.reads)):
		return s.mockSubs.Get(ctx, tenantID, id)
	case <-ctx.Done():
		return domain.Subscription{}, ctx.Err()
	}
}

func (s *slowReads) RecordBillingFailure(ctx context.Context, _, _ string, w subscription.BillingFailureWrite) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	s.saved = append(s.saved, w)
	return true, nil
}

// threePeriodsDue is an engine with one subscription three periods behind,
// whose reads take wait.
func threePeriodsDue(wait func(read int) time.Duration) (*Engine, *slowReads, *mockInvoices) {
	e, subs, _, _, invoices := setupEngine()
	sub := subs.subs["sub_1"]
	start, end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	sub.CurrentBillingPeriodStart, sub.CurrentBillingPeriodEnd, sub.NextBillingAt = &start, &end, &end
	subs.subs["sub_1"] = sub
	slow := &slowReads{mockSubs: subs, wait: wait}
	e.subs, e.clock = slow, clock.NewFake(time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC))
	return e, slow, invoices
}

// Each period of a catch-up has the limit to itself: three periods of three
// minutes each all close, and nothing counts as failed.
func TestRunCycle_EachPeriodOfACatchUpHasItsOwnLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, subs, invoices := threePeriodsDue(func(int) time.Duration { return 3 * time.Minute })
		n, errs := e.RunCycle(postgres.WithLivemode(context.Background(), true), 50, nil)
		if n != 3 || len(errs) != 0 || len(invoices.invoices) != 3 || len(subs.saved) != 0 {
			t.Errorf("%d billed, errors %v, %d invoices, failures %+v; want three and none", n, errs, len(invoices.invoices), subs.saved)
		}
	})
}

// A period that runs out of its limit counts as a failure of that period, with
// a sentence for the operator. The one that closed before it stays closed.
func TestRunCycle_APeriodOutOfTime_CountsAgainstThatPeriod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, subs, invoices := threePeriodsDue(func(read int) time.Duration {
			if read == 2 {
				return time.Hour
			}
			return 0
		})
		n, errs := e.RunCycle(postgres.WithLivemode(context.Background(), true), 50, nil)
		if n != 1 || len(errs) != 1 || len(invoices.invoices) != 1 {
			t.Fatalf("%d billed, errors %v, %d invoices; want the first period and one error", n, errs, len(invoices.invoices))
		}
		if len(subs.saved) != 1 || subs.saved[0].Attempts != 1 || subs.saved[0].LastError != refusalOutOfTime {
			t.Errorf("saved failures %+v, want one, with the out-of-time sentence", subs.saved)
		}
	})
}

// A subscription whose period billOnePeriod skips, here a canceled one, is read
// again once and left alone.
func TestBillSubscription_ASkippedPeriodEndsTheLoop(t *testing.T) {
	e, subs, invoices := threePeriodsDue(func(int) time.Duration { return 0 })
	sub := subs.subs["sub_1"]
	sub.Status = domain.SubscriptionCanceled
	subs.subs["sub_1"] = sub
	n, err := e.billSubscription(postgres.WithLivemode(context.Background(), true), sub, 0, rowBudget, nil)
	if n != 0 || err != nil || subs.reads != 2 || len(invoices.invoices) != 0 {
		t.Errorf("%d billed, %v, %d reads, %d invoices; want none after two reads", n, err, subs.reads, len(invoices.invoices))
	}
}

// lateCommit answers a tax commit when the row's time is used up.
type lateCommit struct{ recordingProvider }

func (*lateCommit) Commit(ctx context.Context, _, _ string) (tax.CommitResult, error) {
	<-ctx.Done()
	return tax.CommitResult{TransactionID: "tx_late"}, nil
}

// liveTaxStore fails the save of a transaction id on an ended context, as the
// store does.
type liveTaxStore struct{ *mockInvoices }

func (s liveTaxStore) SetTaxTransaction(ctx context.Context, tenantID, id, txID string, lines []domain.TaxTransactionLine) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.mockInvoices.SetTaxTransaction(ctx, tenantID, id, txID, lines)
}

// A commit that Stripe makes as the row's time ends still has its id saved.
func TestCommitTax_AnsweredAtTheEnd_IsSaved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		invoices := &mockInvoices{invoices: []domain.Invoice{{ID: "inv_1", TenantID: "t1"}}}
		e := &Engine{
			settings: &taxSettings{provider: "stripe_tax"}, taxProviders: stubResolver(&lateCommit{}),
			invoices: liveTaxStore{invoices}, clock: clock.Real(),
		}
		ctx, cancel := run.Limit(context.Background(), time.Minute)
		defer cancel()
		if err := e.CommitTax(ctx, "t1", "inv_1", "taxcalc_1"); err != nil || invoices.invoices[0].TaxTransactionID != "tx_late" {
			t.Errorf("commit: %v, saved id %q; want it saved", err, invoices.invoices[0].TaxTransactionID)
		}
	})
}
