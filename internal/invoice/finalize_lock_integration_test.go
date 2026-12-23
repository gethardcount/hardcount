package invoice

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// A void commits while a finalize waits for the invoice's row lock. The
// finalize read a draft before, and is still refused: the invoice stays void.
func TestFinalize_VoidedWhileItWaits_Refused(t *testing.T) {
	r := newSnapRig(t, "Finalize Void Race")
	d, err := r.svc.Create(r.ctx, r.tenantID, CreateInput{CustomerID: r.custID, LineItems: oneLine})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	if err := r.db.WithTenantTx(r.ctx, r.tenantID, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(r.ctx, `UPDATE invoices SET status = 'voided', voided_at = now() WHERE id = $1`, d.ID); err != nil {
			return err
		}
		go func() {
			_, err := r.svc.Finalize(r.ctx, r.tenantID, d.ID)
			done <- err
		}()
		return r.waitForLockWaiter("%UPDATE invoices SET status = 'finalized'%")
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, errs.ErrInvalidState) {
		t.Errorf("finalize: %v, want it refused: the invoice is void", err)
	}
	if got, err := r.store.Get(r.ctx, r.tenantID, d.ID); err != nil || got.Status != domain.InvoiceVoided || got.BillToSnapshot != nil {
		t.Errorf("the invoice is %s, buyer copied %v (%v); want voided and never issued", got.Status, got.BillToSnapshot != nil, err)
	}
}

// waitForLockWaiter returns once a statement like query waits for a lock, and
// fails after 10 seconds.
func (r *snapRig) waitForLockWaiter(query string) error {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var n int
		if err := r.db.Pool.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1`, query).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
	}
	return fmt.Errorf("no statement like %q waited for a lock", query)
}
