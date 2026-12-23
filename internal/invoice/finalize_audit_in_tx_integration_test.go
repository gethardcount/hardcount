package invoice

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/testutil"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
)

// failingInTxAudit fails the in-transaction audit write.
type failingInTxAudit struct{}

func (failingInTxAudit) Log(context.Context, string, string, string, string, string, map[string]any) error {
	return nil
}

func (failingInTxAudit) LogInTx(context.Context, *sql.Tx, audit.Entry) error {
	return errors.New("audit insert failed")
}

// TestFinalize_AuditFailureRollsTheFinalizeBack: the finalize audit row is
// written on the finalize's transaction, so a finalize whose row cannot be
// written does not commit. Runs against real Postgres.
//
// Mutation: the row goes back to a Log after the commit, and the invoice is
// finalized with no row.
func TestFinalize_AuditFailureRollsTheFinalizeBack(t *testing.T) {
	r := newSnapRig(t, "P129 Audit Finalize Corp")
	p := r.protoInvoice("P129-AUD-1", domain.InvoiceDraft, domain.BillingReasonSubscriptionCycle)
	d, err := testutil.CreateInvoice(r.ctx, r.store, r.tenantID, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.svc.SetAuditLogger(failingInTxAudit{})
	if _, err := r.svc.Finalize(r.ctx, r.tenantID, d.ID); err == nil {
		t.Fatal("Finalize = nil with a failing audit write, want the error")
	}
	got, err := r.store.Get(r.ctx, r.tenantID, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != domain.InvoiceDraft || got.PublicToken != "" {
		t.Errorf("status = %s, token %q; want a draft with no token", got.Status, got.PublicToken)
	}
}
