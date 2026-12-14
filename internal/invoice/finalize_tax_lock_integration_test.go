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

// A finalize that waits for a tax write's row lock sees the tax that write
// committed. The tax write makes the draft's tax pending, so Finalize
// refuses, with op or without, and the invoice stays a draft.
func TestFinalize_WaitingForATaxWrite_SeesItsPendingTax(t *testing.T) {
	for _, tc := range []struct {
		name     string
		waitsOn  string // the finalize's statement that waits, as a LIKE pattern
		finalize func(r *snapRig, id string, lines []string) error
	}{
		{"OpNil", "SELECT status, COALESCE(billing_reason, '') FROM invoices WHERE id = $1 FOR UPDATE", func(r *snapRig, id string, _ []string) error {
			_, err := r.store.Finalize(r.ctx, r.tenantID, id, nil, nil)
			return err
		}},
		{"WithOp", "SELECT status, COALESCE(billing_reason, '') FROM invoices WHERE id = $1 FOR UPDATE", func(r *snapRig, id string, lines []string) error {
			now := time.Now().UTC()
			_, err := r.store.Finalize(r.ctx, r.tenantID, id, &OperatorFinalize{IssuedAt: now, DueAt: now, TaxedLineIDs: lines}, nil)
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
			// The tax write: it makes the tax pending and holds the row until
			// the finalize waits for it.
			done := make(chan error, 1)
			err = r.db.WithTenantTx(r.ctx, r.tenantID, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(r.ctx, `UPDATE invoices SET tax_status = 'pending', tax_error_code = 'provider_outage' WHERE id = $1`, d.ID); err != nil {
					return err
				}
				go func() { done <- tc.finalize(r, d.ID, []string{items[0].ID}) }()
				return r.waitForLockWaiter(tc.waitsOn)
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

// An invoice inserted past draft needs tax ok. A draft or a voided invoice may
// have its tax pending.
func TestCreateInvoice_PastDraft_NeedsTaxOK(t *testing.T) {
	r := newSnapRig(t, "Insert Tax Corp")
	for _, tc := range []struct {
		status  domain.InvoiceStatus
		refused bool
	}{
		{domain.InvoiceFinalized, true},
		{domain.InvoicePaid, true},
		{domain.InvoiceUncollectible, true},
		{domain.InvoiceDraft, false},
		{domain.InvoiceVoided, false},
	} {
		p := r.protoInvoice("INS-TAX-"+string(tc.status), tc.status, domain.BillingReasonSubscriptionCycle)
		p.TaxStatus = domain.InvoiceTaxPending
		_, err := r.store.CreateWithLineItems(r.ctx, r.tenantID, p, nil)
		if refused := errors.Is(err, errs.ErrInvalidState); refused != tc.refused || (err != nil && !refused) {
			t.Errorf("insert %s with tax pending: %v, want refused %v", tc.status, err, tc.refused)
		}
	}
}
