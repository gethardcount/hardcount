package webhook

import (
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	webhookDeliveries = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "hardcount_webhook_deliveries_total",
			Help: "Total outbound webhook deliveries by status.",
		},
		[]string{"status"},
	)

	// The outbox dead-letter counter counts a row once, when it is marked
	// 'failed'. Every series starts at 0 (init below). One that started at 1
	// would hide its first dead letter from increase().
	webhookOutboxDeadLettered = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "hardcount_webhook_outbox_dead_lettered_total",
			Help: "Webhook outbox rows given up on (webhook_outbox status='failed') after 15 tries over about 52 hours, by cause (always max_attempts) and mode: the event and its deliveries were never written, so no endpoint gets it. Endpoint failures are hardcount_webhook_deliveries_total{status=\"failed\"}.",
		},
		[]string{"cause", "mode"},
	)
)

// deadLetterMaxAttempts is the outbox dead-letter cause: every try failed.
const deadLetterMaxAttempts = "max_attempts"

func init() {
	for _, mode := range []string{"live", "test"} {
		webhookOutboxDeadLettered.WithLabelValues(deadLetterMaxAttempts, mode)
	}
}

// recordWebhookDelivery counts how a delivery ended: "succeeded", when a 2xx
// answer was recorded, or "failed", when its last retry failed or it was given
// up.
func recordWebhookDelivery(status string) {
	webhookDeliveries.WithLabelValues(status).Inc()
}

// recordOutboxDeadLettered counts one webhook outbox row moved to
// 'failed' after its last attempt. Call it only when the mark applied.
func recordOutboxDeadLettered(livemode bool) {
	webhookOutboxDeadLettered.WithLabelValues(deadLetterMaxAttempts, domain.ModeName(livemode)).Inc()
}
