package billing_test

import (
	"context"
	"database/sql"
	"slices"
	"sync"
	"testing"

	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A cancel against a credit note, on real Postgres. Both number a document on
// the tenant's number row (tenant_settings), held to commit. A credit-note
// writer takes its invoice's credit-note lock, an advisory lock, and the
// invoice's row FOR KEY SHARE before the number row. A cancel takes no
// credit-note lock and changes no existing invoice: it takes the number row
// once, for its final invoice. The two meet only on the number row, so the
// one that arrives second waits for the other's commit.
//
// The pair test holds the number row in a gate transaction, starts both
// writers so that each one waits, then releases the gate. Were the order
// broken, Postgres would abort one of them with 40P01 (deadlock detected).

const lockOrderNoteCents = 100

// discardOutbox stands in for the webhook outbox of a recorded Stripe refund.
type discardOutbox struct{}

func (discardOutbox) Enqueue(context.Context, *sql.Tx, string, string, map[string]any) (string, error) {
	return "evt_test", nil
}

// holdNumberRow locks the tenant's number row FOR UPDATE in a transaction it
// returns open. Rolling it back lets the writers waiting behind it go, one at
// a time, in the order they arrived: each one queues for the row's tuple lock.
// The gate must not update the row. Writers would then wait for the gate's
// transaction instead, and race for the row once it ends.
func holdNumberRow(t *testing.T, ctx context.Context, db *postgres.DB, tenantID string) *sql.Tx {
	t.Helper()
	gate, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin gate: %v", err)
	}
	t.Cleanup(func() { postgres.Rollback(gate) })
	var one int
	if err := gate.QueryRowContext(ctx, `SELECT 1 FROM tenant_settings WHERE tenant_id = $1 FOR UPDATE`, tenantID).Scan(&one); err != nil {
		t.Fatalf("gate: lock the number row: %v", err)
	}
	return gate
}

// requireBothCommitted fails the test unless every writer returned nil, and
// says which one Postgres aborted as a deadlock victim.
func requireBothCommitted(t *testing.T, results map[string]error) {
	t.Helper()
	for name, err := range results {
		switch {
		case postgres.IsDeadlock(err):
			t.Errorf("%s was aborted as a deadlock victim (40P01): %v", name, err)
		case err != nil:
			t.Errorf("%s: %v", name, err)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

// creditNotesOn lists the credit notes on an invoice.
func creditNotesOn(t *testing.T, ctx context.Context, db *postgres.DB, tenantID, invoiceID string) []domain.CreditNote {
	t.Helper()
	notes, err := creditnote.NewPostgresStore(db).List(ctx, creditnote.ListFilter{TenantID: tenantID, InvoiceID: invoiceID})
	if err != nil {
		t.Fatalf("list credit notes on %s: %v", invoiceID, err)
	}
	return notes
}

// stripeRefund is what Stripe answers for the refund an operator links.
type stripeRefund struct{ facts domain.StripeRefundFacts }

func (r stripeRefund) ReadRefund(context.Context, string) (domain.StripeRefundFacts, error) {
	return r.facts, nil
}

// linkRefund wires r's credit-note service to record refunds made in Stripe
// and to read refundID from Stripe: a refund of cents of the last period's
// payment, pi_last_paid.
func linkRefund(r *usageCancelRig, refundID string, cents int64) {
	r.cn.SetStripeRefundRecording(creditnote.NewPostgresStore(r.db), r.invStore, discardOutbox{})
	r.cn.SetRefundReader(stripeRefund{domain.StripeRefundFacts{
		ID: refundID, PaymentIntentID: "pi_last_paid", AmountCents: cents, Currency: "usd", Status: domain.StripeRefundSucceeded,
	}})
}

// linkedCreditNote is the operator's credit note of cents on invoiceID that
// records refundID, a refund made in Stripe (linkRefund wires it).
func linkedCreditNote(ctx context.Context, cn *creditnote.Service, tenantID, invoiceID, refundID string, cents int64) (string, error) {
	note, err := cn.Create(ctx, tenantID, creditnote.CreateInput{
		InvoiceID: invoiceID, Reason: "goodwill", AutoIssue: true, RefundAmountCents: cents, StripeRefundID: refundID,
		Lines: []creditnote.CreditLineInput{{Description: "goodwill", Quantity: 1, UnitAmountCents: cents}},
	})
	return note.ID, err
}

// A cancel that bills a final invoice, against a credit note on the last
// period's paid invoice at the same moment, recording a refund made in
// Stripe: one the operator links, or one Hardcount records from Stripe's
// event. The cancel bills 3000c of usage (it numbers an
// invoice); the note takes the paid invoice's credit-note lock and numbers a
// note. Both commit, and the cancel leaves the paid invoice with only that
// note.
func TestCancel_ConcurrentCreditNoteOnThePeriodsInvoice_BothCommit(t *testing.T) {
	db := testutil.SetupTestDB(t)
	admin := testutil.AdminPool(t)

	cancels := []struct {
		name string
		// prepare does what comes before the cancel and returns the cancel.
		prepare func(*usageCancelRig, *testing.T) func() error
	}{
		{"immediate cancel", func(r *usageCancelRig, _ *testing.T) func() error {
			return func() error { _, err := r.cancel(); return err }
		}},
	}
	writers := []struct {
		name string
		// prepare wires what the writer needs and returns it. The writer
		// returns the id of the credit note it made.
		prepare func(*usageCancelRig) func() (string, error)
	}{
		{"refund made in Stripe linked by the operator", func(r *usageCancelRig) func() (string, error) {
			linkRefund(r, "re_linked_lock_order", lockOrderNoteCents)
			return func() (string, error) {
				return linkedCreditNote(r.ctx, r.cn, r.tenantID, r.lastPaidID, "re_linked_lock_order", lockOrderNoteCents)
			}
		}},
		{"Stripe refund recorded", func(r *usageCancelRig) func() (string, error) {
			r.cn.SetStripeRefundRecording(creditnote.NewPostgresStore(r.db), r.invStore, discardOutbox{})
			return func() (string, error) {
				res, err := r.cn.RecordStripeRefund(r.ctx, r.tenantID, domain.StripeRefundSnapshot{
					StripeEventID: "evt_lock_order", EventAt: r.cancelAt, StripeRefundID: "re_lock_order",
					StripePaymentIntentID: "pi_last_paid", AmountCents: lockOrderNoteCents, Currency: "usd",
					Status: domain.StripeRefundSucceeded, CreatedAt: r.cancelAt,
				})
				return res.CreditNoteID, err
			}
		}},
	}

	for _, c := range cancels {
		for _, w := range writers {
			t.Run(c.name+"/"+w.name, func(t *testing.T) {
				const usageCents = 3000
				r := newUsageCancelRig(t, db, "P1-08 "+c.name+" "+w.name, cancelRigOpts{usageUnits: usageCents})
				cancel, write := c.prepare(r, t), w.prepare(r)

				gate := holdNumberRow(t, r.ctx, r.db, r.tenantID)
				cancelErr := make(chan error, 1)
				go func() { cancelErr <- cancel() }()
				testutil.WaitForLockWaiter(t, r.ctx, admin, "tenant_settings")

				var noteID string
				writeErr := make(chan error, 1)
				go func() {
					id, err := write()
					noteID = id
					writeErr <- err
				}()
				testutil.WaitForLockWaiters(t, r.ctx, admin, "", 2)
				postgres.Rollback(gate)

				requireBothCommitted(t, map[string]error{"the cancel": <-cancelErr, "the " + w.name: <-writeErr})

				if noteID == "" {
					t.Fatalf("the %s made no credit note: it never asked for the number row, so this case proves nothing", w.name)
				}
				sub, err := subscription.NewPostgresStore(db).Get(r.ctx, r.tenantID, r.subID)
				if err != nil || sub.Status != domain.SubscriptionCanceled {
					t.Fatalf("subscription: %v status=%s, want canceled", err, sub.Status)
				}
				final := r.finalInvoice(t)
				if final.TotalAmountCents != usageCents || final.CreditsAppliedCents != 0 {
					t.Errorf("final invoice total=%dc credits_applied=%dc, want %dc and none applied",
						final.TotalAmountCents, final.CreditsAppliedCents, usageCents)
				}
				var totals []int64
				for _, n := range creditNotesOn(t, r.ctx, db, r.tenantID, r.lastPaidID) {
					totals = append(totals, n.TotalCents)
				}
				if !slices.Equal(totals, []int64{lockOrderNoteCents}) {
					t.Errorf("credit notes on the paid invoice = %v, want only the %s's %dc note", totals, w.name, lockOrderNoteCents)
				}
			})
		}
	}
}

// probeTaxResolver serves the tenant's real tax provider, wrapped so that
// each Calculate first runs probe.
type probeTaxResolver struct {
	inner *tax.Resolver
	probe func()
}

func (p *probeTaxResolver) Resolve(ctx context.Context, ts domain.TenantSettings) (tax.Provider, error) {
	prov, err := p.inner.Resolve(ctx, ts)
	if err != nil {
		return nil, err
	}
	return probedProvider{Provider: prov, probe: p.probe}, nil
}

type probedProvider struct {
	tax.Provider
	probe func()
}

func (p probedProvider) Calculate(ctx context.Context, req tax.Request) (*tax.Result, error) {
	p.probe()
	return p.Provider.Calculate(ctx, req)
}

// The final invoice's tax call is a network call for a Stripe Tax tenant. It
// runs before the cancel takes the number row, so no invoice or credit note
// of the tenant waits on it.
//
// Mutation: price the final invoice in writePlanned, after numbering it → the
// tax call runs holding the number row.
func TestCancel_TaxCallHoldsNoNumberRow(t *testing.T) {
	db := testutil.SetupTestDB(t)
	admin := testutil.AdminPool(t)
	r := newUsageCancelRig(t, db, "P1-08 tax call holds no lock", cancelRigOpts{usageUnits: 3000})

	var (
		mu    sync.Mutex
		probe []bool // whether the number row was free, at each tax call
	)
	probeFn := func() {
		tx, err := admin.BeginTx(r.ctx, nil)
		if err != nil {
			t.Errorf("probe: begin: %v", err)
			return
		}
		_, err = tx.ExecContext(r.ctx, `SELECT 1 FROM tenant_settings WHERE tenant_id = $1 FOR UPDATE NOWAIT`, r.tenantID)
		_ = tx.Rollback() // the probe only asked for the lock; nothing to keep
		mu.Lock()
		probe = append(probe, err == nil)
		mu.Unlock()
	}
	r.engine.SetTaxProviderResolver(&probeTaxResolver{inner: tax.NewResolver(nil), probe: probeFn})

	r.cancelImmediately(t)

	mu.Lock()
	defer mu.Unlock()
	if len(probe) != 1 {
		t.Fatalf("tax calculations during the cancel = %d, want 1 (the final invoice's)", len(probe))
	}
	if !probe[0] {
		t.Error("during the final invoice's tax call the number row was held; want it free")
	}
	if r.finalInvoice(t).TotalAmountCents != 3000 {
		t.Error("the final invoice is not the 3000c of usage")
	}
}
