package email

import (
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// The outbox dead-letter counter counts a row once, when it is marked
	// 'failed'. Every series starts at 0 (init below). One that started at 1
	// would hide its first dead letter from increase().
	emailOutboxDeadLettered = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "hardcount_email_outbox_dead_lettered_total",
			Help: "Emails given up on (email_outbox status='failed'), by cause and mode. permanent = the send can never succeed: the address bounced or is not a valid address, the row cannot be read, or the server has no SMTP_HOST; max_attempts = 15 tries over about 52 hours failed, often a relay that refuses the sender or credentials. The email is not sent unless an operator requeues it.",
		},
		[]string{"cause", "mode"},
	)
)

// Why an email was given up.
const (
	deadLetterPermanent   = "permanent"
	deadLetterMaxAttempts = "max_attempts"
)

func init() {
	for _, mode := range []string{"live", "test"} {
		emailOutboxDeadLettered.WithLabelValues(deadLetterPermanent, mode)
		emailOutboxDeadLettered.WithLabelValues(deadLetterMaxAttempts, mode)
	}
}

// recordOutboxDeadLettered counts an email that was given up. Call it only
// when the mark changed the row.
func recordOutboxDeadLettered(cause string, livemode bool) {
	emailOutboxDeadLettered.WithLabelValues(cause, domain.ModeName(livemode)).Inc()
}
