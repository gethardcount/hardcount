package billing

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
	"github.com/gethardcount/hardcount/internal/subscription"
)

// These tests run in virtual time: a row that hangs waits out its real limit
// at once, and one with no limit ends the test as a deadlock.

// hang waits until ctx ends, as a call stuck on a lock or on Stripe does.
func hang(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// hangingPlans hangs the first plan read.
type hangingPlans struct {
	*mockPricing
	reads int
}

func (p *hangingPlans) GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error) {
	if p.reads++; p.reads == 1 {
		return domain.Plan{}, hang(ctx)
	}
	return p.mockPricing.GetPlan(ctx, tenantID, id)
}

// failureLog keeps the saved failures; a write on an ended context fails, as
// the store's does.
type failureLog struct {
	*mockSubs
	saved map[string]subscription.BillingFailureWrite
}

func (f *failureLog) RecordBillingFailure(ctx context.Context, _, id string, w subscription.BillingFailureWrite) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	f.saved[id] = w
	return true, nil
}

// A subscription whose bill hangs ends at rowBudget. It counts as a failed
// attempt, as any timeout does, and the run bills the next one.
func TestRunCycle_HangingSubscription_IsCountedAndTheNextIsBilled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, subs, _, pricing, invoices := setupEngine()
		next := subs.subs["sub_1"]
		next.ID, next.CustomerID = "sub_2", "cus_2"
		subs.subs["sub_2"] = next
		failures := &failureLog{subs, map[string]subscription.BillingFailureWrite{}}
		e.subs, e.pricing = failures, &hangingPlans{mockPricing: pricing}

		start := time.Now()
		n, errs := e.RunCycle(postgres.WithLivemode(context.Background(), true), 50, nil)
		if n != 1 || len(errs) != 1 || len(invoices.invoices) != 1 || invoices.invoices[0].SubscriptionID != "sub_2" {
			t.Errorf("%d billed, errors %v, invoices %+v; want sub_2's and sub_1's error", n, errs, invoices.invoices)
		}
		if w, ok := failures.saved["sub_1"]; !ok || w.Attempts != 1 || len(failures.saved) != 1 {
			t.Errorf("saved failures %+v, want sub_1's first", failures.saved)
		}
		if took := time.Since(start); took != rowBudget {
			t.Errorf("the run took %s, want the row's %s", took, rowBudget)
		}
	})
}

// hangingClaims hangs the charge claim of one invoice.
type hangingClaims struct {
	*mockInvoices
	id string
}

func (h hangingClaims) ClaimAutoCharge(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	if id == h.id {
		return domain.ChargeHold{}, hang(ctx)
	}
	return h.mockInvoices.ClaimAutoCharge(ctx, tenantID, id)
}

// A queued invoice whose claim hangs ends at rowBudget, and the sweep charges
// the next one.
func TestRetryPendingCharges_HangingInvoice_TheNextIsCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, invoices, _, inv := collectFixture()
		next := inv
		next.ID = "inv_c2"
		invoices.invoices = append(invoices.invoices, next)
		charger := &recordingCharger{store: invoices}
		e.invoices, e.charger = hangingClaims{invoices, inv.ID}, charger
		e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}

		n, errs := e.RetryPendingCharges(postgres.WithLivemode(context.Background(), true), 50, nil)
		if n != 1 || len(errs) != 1 || len(charger.got) != 1 || charger.got[0].ID != "inv_c2" {
			t.Errorf("%d charged %+v, errors %v; want inv_c2 and the hanging one's error", n, charger.got, errs)
		}
	})
}

// hangingFirstStarter hangs the first start.
type hangingFirstStarter struct{ recordingDunningStarter }

func (d *hangingFirstStarter) StartDunning(ctx context.Context, tenantID, invoiceID, customerID string, cause domain.DunningStartCause) error {
	if len(d.causes) == 0 {
		d.causes = append(d.causes, cause)
		return hang(ctx)
	}
	return d.recordingDunningStarter.StartDunning(ctx, tenantID, invoiceID, customerID, cause)
}

// A start that hangs ends at rowBudget, and the next invoice is enrolled.
func TestEnrollStalledForDunning_HangingStart_TheNextIsEnrolled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := noPMEngine(t, &mockInvoices{})
		starter := &hangingFirstStarter{}
		e.SetDunningStarter(starter)
		n, errs := e.enrollStalledForDunning(context.Background(), []domain.Invoice{{ID: "inv_stuck"}, {ID: "inv_next"}}, domain.DunningCausePaymentFailed)
		if n != 1 || len(errs) != 1 || len(starter.started) != 1 || starter.started[0] != "inv_next" {
			t.Errorf("enrolled %d %v, errors %v; want the next invoice and one error", n, starter.started, errs)
		}
	})
}

type hangingStep struct{ calls int }

func (s *hangingStep) Cleanup(ctx context.Context) (int, error) {
	s.calls++
	return 0, hang(ctx)
}

// Each cleanup of a tick has rowBudget: one that hangs does not stop the next.
func TestCleanup_HangingStep_TheNextRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewScheduler(nil, time.Hour, 50, nil, nil, nil, nil)
		steps := []*hangingStep{{}, {}, {}}
		s.SetTokenCleaner(steps[0])
		s.SetIdempotencyCleaner(steps[1])
		s.SetLoginThrottleCleaner(steps[2])
		var panics scheduler.Panics
		s.runCrossModeCleanup(context.Background(), &panics)
		for i, step := range steps {
			if step.calls != 1 {
				t.Errorf("cleanup %d ran %d times, want once", i+1, step.calls)
			}
		}
	})
}
