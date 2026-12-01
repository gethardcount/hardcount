package invoice_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	detached "github.com/gethardcount/hardcount/internal/platform/run" // run is a test helper here
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// lockedStopper waits for the customer's row, which the test holds, before it
// would call Stripe. It stands for a step stuck on the database.
type lockedStopper struct {
	db  *postgres.DB
	err error
}

func (s *lockedStopper) StopCollection(ctx context.Context, tenantID string, inv domain.Invoice) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err == nil {
		defer postgres.Rollback(tx)
		_, err = tx.ExecContext(ctx, `SELECT 1 FROM customers WHERE id = $1 FOR UPDATE`, inv.CustomerID)
	}
	s.err = err
}

func (s *lockedStopper) ExpireCheckoutSessions(ctx context.Context, tenantID string, inv domain.Invoice) {
	s.StopCollection(ctx, tenantID, inv)
}

// A step after a committed void or write-off that gets stuck ends with its run.
// The call answers with the row it committed, and the audit row of the
// write-off is written.
func TestVoidAndWriteOff_StuckStep_EndsAtItsDeadline(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Stuck Step")

	for _, tc := range []struct {
		name  string
		act   func(*invoice.Service, context.Context, string) (domain.Invoice, error)
		want  domain.InvoiceStatus
		audit int
	}{
		{"void", func(s *invoice.Service, ctx context.Context, id string) (domain.Invoice, error) {
			return s.Void(ctx, tenantID, id)
		}, domain.InvoiceVoided, 0},
		{"write-off", func(s *invoice.Service, ctx context.Context, id string) (domain.Invoice, error) {
			return s.MarkUncollectible(ctx, tenantID, id)
		}, domain.InvoiceUncollectible, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-STUCK-"+tc.name)
			stopper := &lockedStopper{db: db}
			svc := invoice.NewService(invoice.NewPostgresStore(db), nil, tenant.NewSettingsStore(db))
			svc.SetCollectionStopper(stopper)
			svc.SetAuditLogger(audit.NewLogger(db))
			testutil.HoldLock(t, testutil.AdminPool(t), `SELECT 1 FROM customers WHERE id = $1 FOR NO KEY UPDATE`, inv.CustomerID)
			short, cancel := detached.Detach(ctx, time.Second)
			defer cancel()

			type result struct {
				inv domain.Invoice
				err error
			}
			done := make(chan result, 1)
			go func() {
				got, err := tc.act(svc, short, inv.ID)
				done <- result{got, err}
			}()
			var got result
			select {
			case got = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the step still waits after 10s, want it ended at its deadline")
			}
			if got.err != nil || got.inv.Status != tc.want {
				t.Fatalf("answer: %s, %v; want %s and no error, it committed", got.inv.Status, got.err, tc.want)
			}
			if !errors.Is(stopper.err, context.DeadlineExceeded) {
				t.Errorf("the stuck step ended with %v, want its deadline", stopper.err)
			}
			if n := countRows(t, db, ctx, tenantID, `SELECT count(*) FROM audit_log
				WHERE resource_id = $1 AND metadata->>'action' = 'marked_uncollectible'`, inv.ID); n != tc.audit {
				t.Errorf("%d marked_uncollectible audit rows, want %d", n, tc.audit)
			}
		})
	}
}
