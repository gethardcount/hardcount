package creditnote

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The longest credit note request ends before its Idempotency-Key is called
// unresolved. It is a create with auto_issue on an unpaid invoice: the route's
// 30 s before the handler takes its own budget, one stepsBudget, a fresh one
// for the Checkout expiry inside Issue, the two writes after a refund call,
// then the void of a note whose issue failed.
func TestBudgets_EndBeforeTheIdempotencyOrphanAge(t *testing.T) {
	const route = 30 * time.Second
	longest := route + 2*stepsBudget + 2*refundOutcomeWriteTimeout + commitBudget
	if longest >= domain.IdempotencyOrphanAfter {
		t.Errorf("a credit note request can run %s, want under the orphan age %s", longest, domain.IdempotencyOrphanAfter)
	}
}
