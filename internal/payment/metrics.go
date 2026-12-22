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
