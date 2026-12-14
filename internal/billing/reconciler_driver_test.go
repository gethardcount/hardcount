package billing

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

// fakeSweep returns canned (advanced, errs) and records call count.
type fakeSweep struct {
	advanced int
	errs     []error
	calls    int
}

func (f *fakeSweep) run(_ context.Context, _ int) (int, []error) {
	f.calls++
	return f.advanced, f.errs
}

// The three fakes implement the scheduler's retrier interfaces; each method
// appends its name to a shared order slice so reconcilers()'s ordering is
// observable.
type fakeTaxRetrier struct {
	commit, reversal fakeSweep
	order            *[]string
}

func (f *fakeTaxRetrier) RetryPendingTaxCommit(ctx context.Context, b int) (int, []error) {
	*f.order = append(*f.order, "tax_commit")
	return f.commit.run(ctx, b)
}
func (f *fakeTaxRetrier) RetryPendingTaxReversal(ctx context.Context, b int) (int, []error) {
	*f.order = append(*f.order, "tax_reversal")
	return f.reversal.run(ctx, b)
}

type fakeCNTaxReversals struct {
	cnRev fakeSweep
	order *[]string
}

func (f *fakeCNTaxReversals) RetryPendingCreditNoteTaxReversal(ctx context.Context, b int) (int, []error) {
	*f.order = append(*f.order, "cn_tax_reversal")
	return f.cnRev.run(ctx, b)
}

type fakePaymentReconciler struct {
	sweep fakeSweep
	order *[]string
}

func (f *fakePaymentReconciler) Run(ctx context.Context, b int) (int, []error) {
	*f.order = append(*f.order, "payment_unknown")
	return f.sweep.run(ctx, b)
}

// TestScheduler_ReconcilerOrder is the load-bearing guard: the recovery sweeps
// the server wires MUST run in this exact order (payment_unknown + tax before
// auto-charge), or a freshly-finalized invoice's finalize-time auto-charge can
// slip a tick. A silent slice reorder is a money-timing bug, so this asserts
// exact order, not membership. It replays the scheduler.Set... calls of serve
// (cmd/hardcount/main.go), so a sweep main stops wiring fails it too: without
// SetTaxTransactionRetrier, no tax commit or reversal is ever retried.
func TestScheduler_ReconcilerOrder(t *testing.T) {
	order := []string{}
	s := &Scheduler{}
	for _, setter := range serveSchedulerSetters(t) {
		switch setter {
		case "SetPaymentReconciler":
			s.SetPaymentReconciler(&fakePaymentReconciler{order: &order})
		case "SetTaxTransactionRetrier":
			s.SetTaxTransactionRetrier(&fakeTaxRetrier{order: &order})
		case "SetCreditNoteTaxReversalRetrier":
			s.SetCreditNoteTaxReversalRetrier(&fakeCNTaxReversals{order: &order})
		}
	}

	var got []string
	for _, r := range s.reconcilers() {
		got = append(got, r.Name())
	}
	want := []string{"payment_unknown", "tax_commit", "tax_reversal", "cn_tax_reversal"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("reconciler order:\n got %v\nwant %v", got, want)
	}
}

// serveSchedulerSetters lists the scheduler.Set... methods that serve
// (cmd/hardcount/main.go) calls, in order.
func serveSchedulerSetters(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "../../cmd/hardcount/main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range f.Decls {
		fn, isFunc := d.(*ast.FuncDecl)
		if !isFunc || fn.Name.Name != "serve" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, isCall := n.(*ast.CallExpr)
			if !isCall {
				return true
			}
			sel, isSel := call.Fun.(*ast.SelectorExpr)
			if !isSel {
				return true
			}
			if x, isIdent := sel.X.(*ast.Ident); isIdent && x.Name == "scheduler" && strings.HasPrefix(sel.Sel.Name, "Set") {
				names = append(names, sel.Sel.Name)
			}
			return true
		})
	}
	if len(names) == 0 {
		t.Fatal("found no scheduler.Set... call in serve: the scan is broken")
	}
	return names
}

// TestScheduler_Reconcilers_NilDepsSkipped: an unwired retrier contributes no
// reconcilers (the driver's nil-skip is at the assembly layer).
func TestScheduler_Reconcilers_NilDepsSkipped(t *testing.T) {
	if rs := (&Scheduler{}).reconcilers(); len(rs) != 0 {
		t.Fatalf("all deps nil → no reconcilers, got %d", len(rs))
	}
	order := []string{}
	only := &Scheduler{taxTransactions: &fakeTaxRetrier{order: &order}}
	var names []string
	for _, r := range only.reconcilers() {
		names = append(names, r.Name())
	}
	if want := []string{"tax_commit", "tax_reversal"}; !reflect.DeepEqual(names, want) {
		t.Errorf("only-tax-wired: got %v want %v", names, want)
	}
}

// TestRunReconcilers_OrderSkipErrorsMeterAlways: nil entries are skipped, a
// per-row error never aborts the batch, and the sweep metric fires once per
// reconciler — INCLUDING a 0-advanced/0-error run (liveness), so an operator can
// alert on a reconciler that stops running.
func TestRunReconcilers_OrderSkipErrorsMeterAlways(t *testing.T) {
	var metered []string
	orig := recordReconcilerSweep
	recordReconcilerSweep = func(name, _ string, _, _ int) { metered = append(metered, name) }
	defer func() { recordReconcilerSweep = orig }()

	var runOrder []string
	mk := func(name string, adv int, errs []error) Reconciler {
		return reconcilerFunc{name, func(_ context.Context, _ int) (int, []error) {
			runOrder = append(runOrder, name)
			return adv, errs
		}}
	}
	rs := []Reconciler{
		mk("a", 1, nil),
		nil,                                     // must be skipped, not panic
		mk("b", 0, []error{errors.New("boom")}), // error must not abort the rest
		mk("c", 0, nil),                         // zero/zero must STILL be metered
	}
	runReconcilers(context.Background(), "live", rs, 50, &scheduler.Panics{})

	want := []string{"a", "b", "c"}
	if !reflect.DeepEqual(runOrder, want) {
		t.Errorf("run order/skip/no-abort: got %v want %v", runOrder, want)
	}
	if !reflect.DeepEqual(metered, want) {
		t.Errorf("metric must fire once per reconciler incl. the 0/0 one: got %v want %v", metered, want)
	}
}
