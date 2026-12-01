package payment

import (
	"testing"
	"time"
)

// ShortenSettleBudget sets settleBudget to d for one test, so a test can run past it
// without waiting 5 minutes.
func ShortenSettleBudget(t *testing.T, d time.Duration) {
	t.Helper()
	prev := settleBudget
	settleBudget = d
	t.Cleanup(func() { settleBudget = prev })
}
