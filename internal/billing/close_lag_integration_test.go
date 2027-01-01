package billing_test

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/usage"
)

// A period ends at a boundary B, and the billing run closes it on a later
// tick: up to an hour later today, longer after downtime or a failed attempt.
// These tests pin what the close bills when it runs late.
//
// They use cancelRig (cancel_after_period_end_integration_test.go): a monthly
// plan with a 1c/call sum meter, a one-month
// period [P0, P1) and 100 events × qty 10 in its first hours. Time is bound per
// call with clock.WithEffectiveNow, as the billing run binds each row's
// instant.

func (r *cancelRig) ingestOne(t *testing.T, at time.Time, qty int64) {
	t.Helper()
	ts := at
	if _, err := r.f.usageSvc.Ingest(r.at(at.Add(time.Minute)), r.f.tenantID, usage.IngestInput{
		CustomerID: r.f.customerID, MeterID: r.f.meterID, Quantity: decimal.NewFromInt(qty), Timestamp: &ts,
	}); err != nil {
		t.Fatalf("ingest at %v: %v", at, err)
	}
}

// TestLateClose_BillsOnlyThePeriodsUsage (D2): 100 more is used five hours
// after the boundary, and the billing run closes the period an hour after
// that. The ended period's invoice bills its own 1000, not 1100.
//
// Mutation seam: drop the `e.timestamp < $5` bound in usage/postgres.go
// (aggregateClaims) → the invoice bills 1100.
func TestLateClose_BillsOnlyThePeriodsUsage(t *testing.T) {
	r := newCancelRig(t, "close lag")
	p0, p1 := r.f.cycleStart, r.f.cycleEnd
	r.ingestOne(t, p1.Add(5*time.Hour), 100)

	if gen, failures := r.f.engine.RunCycleForTenant(r.at(p1.Add(6*time.Hour)), r.f.tenantID, 50); gen != 1 || len(failures) != 0 {
		t.Fatalf("billing run: generated=%d failures=%v, want 1 and none", gen, failures)
	}
	invs, lines := r.liveInvoices(t)
	inv := invoiceFor(t, invs, p0, p1)
	requireUsageOnly(t, "ended period [P0, P1), not what was used 5h after it", inv, lines[inv.ID], 1000)
}

// TestLateClose_CatchUp_EachPeriodBillsItsOwnUsage (D2, catch-up): the billing
// run is two periods behind. Each period's invoice bills its own usage: 1000
// for [P0, P1) and 40 for [P1, P2), and not the 70 used after P2.
func TestLateClose_CatchUp_EachPeriodBillsItsOwnUsage(t *testing.T) {
	r := newCancelRig(t, "close lag catch-up")
	p0, p1 := r.f.cycleStart, r.f.cycleEnd
	p2 := time.Date(p1.Year(), p1.Month()+1, 1, 0, 0, 0, 0, time.UTC) // the period after p1 ends with its month
	r.ingestOne(t, p1.Add(p2.Sub(p1)/2), 40)
	r.ingestOne(t, p2.Add(2*time.Hour), 70)

	gen, failures := r.f.engine.RunCycleForTenant(r.at(p2.Add(3*time.Hour)), r.f.tenantID, 50)
	if gen != 2 || len(failures) != 0 {
		t.Fatalf("billing run: generated=%d failures=%v, want 2 and none", gen, failures)
	}
	invs, lines := r.liveInvoices(t)
	first := invoiceFor(t, invs, p0, p1)
	sub := r.sub(t)
	second := invoiceFor(t, invs, p1, *sub.CurrentBillingPeriodStart)
	requireUsageOnly(t, "[P0, P1)", first, lines[first.ID], 1000)
	requireUsageOnly(t, "[P1, P2)", second, lines[second.ID], 40)
}
