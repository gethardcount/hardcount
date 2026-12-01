package dunning

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// hangingRetry declines every retry but hang's, which waits until its context
// ends and has no answer then.
type hangingRetry struct {
	hang  string
	calls map[string]int
}

func (r *hangingRetry) RetryPayment(ctx context.Context, _, invoiceID, _ string) error {
	r.calls[invoiceID]++
	if invoiceID == r.hang {
		<-ctx.Done()
		return fmt.Errorf("%w: %v", ErrTransientSkip, ctx.Err())
	}
	return errors.New("card_declined: your card was declined")
}

// liveWrites fails a run write on an ended context, as the store does.
type liveWrites struct{ *memStore }

func (s liveWrites) UpdateRunIfActive(ctx context.Context, tenantID string, run domain.InvoiceDunningRun, expectedAttempts int, then func(tx *sql.Tx) error) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return s.memStore.UpdateRunIfActive(ctx, tenantID, run, expectedAttempts, then)
}

// A run whose retry hangs ends at runBudget. Its attempt is rewound after that,
// so the run looks as it was listed, and the pass takes the other run. In
// virtual time: with no limit the test ends as a deadlock.
func TestProcessDueRuns_HangingRetry_RewindsAndTheOtherRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newMemStore()
		due := time.Now().UTC().Add(-time.Hour)
		for _, id := range []string{"hang", "next"} {
			store.runs["drun_"+id] = domain.InvoiceDunningRun{
				ID: "drun_" + id, TenantID: "t1", InvoiceID: "inv_" + id, CustomerID: "cus_1",
				State: domain.DunningActive, NextActionAt: &due,
			}
		}
		retry := &hangingRetry{hang: "inv_hang", calls: map[string]int{}}
		svc := NewService(liveWrites{store}, retry, nil)

		start := time.Now()
		svc.ProcessDueRuns(context.Background(), "t1", 20)
		if a, b := retry.calls["inv_hang"], retry.calls["inv_next"]; a != 1 || b != 1 {
			t.Fatalf("retries: hanging %d, other %d; want 1 and 1", a, b)
		}
		if got := store.runs["drun_hang"]; got.AttemptCount != 0 || got.NextActionAt == nil || !got.NextActionAt.Equal(due) {
			t.Errorf("the hanging run: %d attempts, next %v; want it rewound to 0, %v", got.AttemptCount, got.NextActionAt, due)
		}
		if got := store.runs["drun_next"]; got.AttemptCount != 1 {
			t.Errorf("the other run: %d attempts, want 1", got.AttemptCount)
		}
		if took := time.Since(start); took != runBudget {
			t.Errorf("the pass took %s, want the run's %s", took, runBudget)
		}
	})
}
