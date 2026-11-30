package invoice

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// A finalize that waits for a tax write's row lock sees the tax that write
// committed. The tax write makes the draft's tax pending, so both store
// finalizes refuse, and the invoice stays a draft.
func TestFinalize_WaitingForATaxWrite_SeesItsPendingTax(t *testing.T) {
	for _, tc := range []struct {
		name     string
		finalize func(r *snapRig, id string, lines []string) error
	}{
		{"FinalizeDraft", func(r *snapRig, id string, _ []string) error {
			_, err := r.store.FinalizeDraft(r.ctx, r.tenantID, id, nil)
			return err
		}},
		{"FinalizeWithDates", func(r *snapRig, id string, lines []string) error {
			now := time.Now().UTC()
			_, err := r.store.FinalizeWithDates(r.ctx, r.tenantID, id, now, now, lines, nil)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRig(t, "Finalize Tax Lock "+tc.name)
			d := r.manualDraft(t, "TAX-LOCK-"+tc.name, raceLine("Setup", 5000))
			items, err := r.store.ListLineItems(r.ctx, r.tenantID, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			_, err = r.store.UpdateTaxAtomic(r.ctx, r.tenantID, d.ID, domain.InvoiceTaxRetryUpdate{
				SubtotalCents: 5000, TotalAmountCents: 5000, BasisSubtotalCents: 5000, InitialAttempt: true,
				TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxPending, TaxErrorCode: "provider_outage"},
			}, items, func(context.Context, *sql.Tx, domain.Invoice) error {
				go func() { done <- tc.finalize(r, d.ID, []string{items[0].ID}) }()
				return r.waitForLockWaiter()
			})
			if err != nil {
				t.Fatalf("tax write: %v", err)
			}
			if err := <-done; !errors.Is(err, errs.ErrInvalidState) {
				t.Errorf("finalize: %v, want it refused for the pending tax", err)
			}
			got, err := r.store.Get(r.ctx, r.tenantID, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != domain.InvoiceDraft || got.TaxStatus != domain.InvoiceTaxPending {
				t.Errorf("the invoice is %s with tax %s, want a draft with tax pending", got.Status, got.TaxStatus)
			}
		})
	}
}

// waitForLockWaiter returns once a statement on the test database waits for a
// lock, and fails after 10 seconds.
func (r *snapRig) waitForLockWaiter() error {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var n int
		if err := r.db.Pool.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
	}
	return errors.New("no statement waited for a lock")
}
