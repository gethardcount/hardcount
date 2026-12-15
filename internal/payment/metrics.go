package payment

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	paymentCharges = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "hardcount_payment_charges_total",
			Help: "Total payment charges by result.",
		},
		[]string{"result"},
	)

	stripeKeyUnusable = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "hardcount_stripe_key_unusable_total",
			Help: "Charges not sent because Stripe refused the tenant's API key (reason=rejected) or no key is connected for the mode (reason=not_configured). Charges are paused, not failed, until the key is fixed.",
		},
		[]string{"reason"},
	)

	stripeBreakerState = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "hardcount_stripe_breaker_state",
			Help: "Global circuit breaker state for Stripe calls. 0=closed, 1=half_open, 2=open.",
		},
	)
)

// recordPaymentCharge records a payment charge result ("succeeded" or "failed").
func recordPaymentCharge(result string) {
	paymentCharges.WithLabelValues(result).Inc()
}

// recordStripeKeyUnusable counts a charge not sent because the tenant's
// Stripe key was refused ("rejected") or is not connected ("not_configured").
func recordStripeKeyUnusable(reason string) {
	stripeKeyUnusable.WithLabelValues(reason).Inc()
}

// RecordStripeBreakerState updates the global breaker state gauge. Called
// from the breaker's OnStateChange hook. Values mirror gobreaker's semantics:
// 0=closed (normal), 1=half_open (probing), 2=open (rejecting).
func RecordStripeBreakerState(state string) {
	var v float64
	switch state {
	case "half_open":
		v = 1
	case "open":
		v = 2
	}
	stripeBreakerState.Set(v)
}
