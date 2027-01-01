package billing

import (
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	billingCyclesTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "hardcount_billing_cycles_total",
			Help: "Billing passes run. A cycle runs one pass per mode, live then test.",
		},
	)

	invoicesGenerated = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "hardcount_invoices_generated_total",
			Help: "Invoices built by the scheduled billing run's period closes, both modes. Not counted: a period closed at once (a plan moved or ended, an archive), POST /v1/billing/run and invoices created through the API.",
		},
	)

	billingCycleDuration = promauto.NewHistogram(
		prometheus.HistogramOpts{
			Name: "hardcount_billing_cycle_duration_seconds",
			Help: "Duration of billing cycle runs in seconds.",
			// Go up to 4 hours: a busy billing day runs for hours, because a
			// run bills everything that is due (ADR-006). A longer time than
			// the last bucket is reported as that bucket.
			Buckets: []float64{0.1, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600, 7200, 14400},
		},
	)

	billingCycleErrors = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "hardcount_billing_cycle_errors_total",
			Help: "Total billing cycle errors.",
		},
	)

	autoChargeRetries = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "hardcount_auto_charge_retries_total",
			Help: "Total auto-charge retries by result.",
		},
		[]string{"result"},
	)

	reconcilerSweeps = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "hardcount_reconciler_sweeps_total",
			Help: "Recovery reconciler sweeps by reconciler, mode, and outcome (run|advanced|error). 'run' increments every tick (liveness); 'advanced'/'error' carry the per-tick counts.",
		},
		[]string{"reconciler", "mode", "outcome"},
	)

	scheduledCleanupRows = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "hardcount_scheduled_cleanup_rows_total",
			Help: "Rows purged by scheduled cleanup tasks, labeled by target table.",
		},
		[]string{"table"},
	)

	// usageUnpricedQuantity counts usage left off an invoice because no price
	// took it, by mode. It is a signal for the operator, not a record. GET
	// /v1/customers/{id}/usage shows it for one customer, and the log names
	// the meter.
	//
	// It has no meter label, which would add a series for every meter of every
	// account. Both modes start at 0, so each series exists before its first
	// increment.
	usageUnpricedQuantity = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "hardcount_usage_unpriced_quantity_total",
			Help: "Usage quantity that matched no price of its subscription's plan, and so was left off an invoice (period close or cancel final invoice), by mode. The WARN \"usage matched no price of its plan\" names the meter's id and event name. Bill it with a one-off invoice; add a price to the plan so later invoices include it.",
		},
		[]string{"mode"},
	)
)

func init() {
	for _, mode := range []string{"live", "test"} {
		usageUnpricedQuantity.WithLabelValues(mode)
	}
}

// recordBillingCycle counts one pass of the billing run, and its invoices. A
// run makes two passes, live and test.
func recordBillingCycle(generated int) {
	billingCyclesTotal.Inc()
	invoicesGenerated.Add(float64(generated))
}

// recordBillingCycleDuration records how long a run took.
func recordBillingCycleDuration(seconds float64) {
	billingCycleDuration.Observe(seconds)
}

// recordBillingCycleError counts one error of a run.
func recordBillingCycleError() {
	billingCycleErrors.Inc()
}

// recordAutoChargeRetry counts one invoice CollectQueuedInvoices tried:
// "succeeded" when it is paid, "failed" when an error stopped it. Nothing is
// counted for one still owed, or whose charge has no result yet.
func recordAutoChargeRetry(result string) {
	autoChargeRetries.WithLabelValues(result).Inc()
}

// recordScheduledCleanup counts the rows a cleanup deleted, by table, so an
// operator can be alerted to a sudden rise.
func recordScheduledCleanup(table string, rows int) {
	if rows <= 0 {
		return
	}
	scheduledCleanupRows.WithLabelValues(table).Add(float64(rows))
}

// recordUsageUnpriced adds to usageUnpricedQuantity. livemode is the mode of
// the invoice.
func recordUsageUnpriced(livemode bool, quantity float64) {
	if quantity <= 0 {
		return
	}
	usageUnpricedQuantity.WithLabelValues(domain.ModeName(livemode)).Add(quantity)
}

// recordReconcilerSweep counts one run of a Reconciler in one mode, "live" or
// "test": the run itself, the rows it finished and its errors. The run is
// always counted, so an alert can notice one that stopped running. It is a
// variable so that tests can replace it.
var recordReconcilerSweep = func(reconciler, mode string, advanced, errs int) {
	reconcilerSweeps.WithLabelValues(reconciler, mode, "run").Inc()
	if advanced > 0 {
		reconcilerSweeps.WithLabelValues(reconciler, mode, "advanced").Add(float64(advanced))
	}
	if errs > 0 {
		reconcilerSweeps.WithLabelValues(reconciler, mode, "error").Add(float64(errs))
	}
}
