package billing

import (
	"context"
	"reflect"
	"testing"

	"github.com/gethardcount/hardcount/internal/testutil"
)

// A panic on one unusual row (the real trigger: a nil dereference, as in
// flexprice #1615 and the nil Stripe client #1299 had to guard) used to end the
// whole tick. Every later step, the test-mode pass and the cleanup never ran,
// and the next tick panicked on the same row again, so no tenant was billed
// or charged until a hotfix. Now each step runs, and the first panic is raised
// again once the tick has run, so the tick still ends as panicked and pages.

func modeName(ctx context.Context) string {
	if testutil.MustLivemode(ctx) {
		return "live"
	}
	return "test"
}

// panickingPayments is a payment reconciler that panics on every run, naming
// the mode it panicked in.
type panickingPayments struct{}

func (panickingPayments) Run(ctx context.Context, _ int) (int, []error) {
	panic("payment reconciler: nil invoice (" + modeName(ctx) + ")")
}

// TestScheduler_ReconcilerPanic_LaterStepsStillRun: the first recovery sweep
// panics in both modes. The sweeps after it still run in both modes, and the
// panic raised at the end is the first one (live).
func TestScheduler_ReconcilerPanic_LaterStepsStillRun(t *testing.T) {
	order := []string{}
	s := &Scheduler{
		engine:            tenantRunEngine(subsMock()),
		batch:             50,
		paymentReconciler: panickingPayments{},
		taxRetrier:        &fakeTaxRetrier{order: &order},
		cnTaxReversals:    &fakeCNTaxReversals{order: &order},
	}

	recovered := func() (r any) {
		defer func() { r = recover() }()
		s.runBillingTick(context.Background())
		return nil
	}()

	if recovered != "payment reconciler: nil invoice (live)" {
		t.Fatalf("recovered %v, want the first panic (live) raised again at the end of the tick", recovered)
	}
	pass := []string{"tax_retry", "tax_commit", "tax_reversal", "cn_tax_reversal"}
	if want := append(append([]string{}, pass...), pass...); !reflect.DeepEqual(order, want) {
		t.Fatalf("sweeps run after the panic: %v, want every later sweep in both modes %v", order, want)
	}
}
