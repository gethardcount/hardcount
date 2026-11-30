package invoice

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The longest invoice request that has a deadline ends before its
// Idempotency-Key is called unresolved. It is a tax retry: up to the route's
// 30 s before its write, two 30 s writes (billing's commitBudget), then one
// stepsBudget. The 30 s values live in packages this one does not import, so
// they are repeated here.
func TestBudgets_EndBeforeTheIdempotencyOrphanAge(t *testing.T) {
	const route, commit = 30 * time.Second, 30 * time.Second
	longest := route + 2*commit + stepsBudget
	if longest >= domain.IdempotencyOrphanAfter {
		t.Errorf("an invoice request can run %s, want under the orphan age %s", longest, domain.IdempotencyOrphanAfter)
	}
}
