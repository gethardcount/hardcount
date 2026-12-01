package payment

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// The hanging rows run in virtual time: each waits out its real limit at once,
// and one with no limit ends the test as a deadlock.

// hangingSettler hangs the settle of one invoice, as one that waits for its row.
type hangingSettler struct {
	recordingSettler
	hangOn string
}

func (h *hangingSettler) SettleSucceeded(ctx context.Context, tenantID string, inv domain.Invoice, pi string, cents int64, source SettlementSource) error {
	if inv.ID == h.hangOn {
		<-ctx.Done()
		return ctx.Err()
	}
	return h.recordingSettler.SettleSucceeded(ctx, tenantID, inv, pi, cents, source)
}

// rowStore is the mock store whose stamp fails on an ended context, as the real
// store's does.
type rowStore struct{ *mockReconcileStore }

func (s rowStore) RecordProviderSync(ctx context.Context, tenantID, id, status string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.mockReconcileStore.RecordProviderSync(ctx, tenantID, id, status)
}

func unknownRow(id, pi string) domain.Invoice {
	return domain.Invoice{ID: id, TenantID: "t1", Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentUnknown, StripePaymentIntentID: pi}
}

// A row whose settle waits for a lock ends at rowBudget. It is stamped, so it
// rotates behind the others, and the sweep goes on with the next.
func TestReconcile_HangingRow_IsStampedAndTheNextIsWorked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := rowStore{newMockReconcileStore(unknownRow("inv_hang", "pi_hang"), unknownRow("inv_next", "pi_next"))}
		client := &mockStripeClient{piStates: map[string]PaymentIntentResult{
			"pi_hang": {ID: "pi_hang", Status: "succeeded"}, "pi_next": {ID: "pi_next", Status: "succeeded"},
		}}
		r := NewReconciler(client, store, &hangingSettler{hangOn: "inv_hang"}, time.Second)
		start := time.Now()
		n, errs := r.Run(postgres.WithLivemode(context.Background(), true), 50)
		if n != 1 || len(errs) != 1 {
			t.Errorf("%d resolved, errors %v; want the next row and the hanging one's error", n, errs)
		}
		if store.byID["inv_hang"].ProviderSyncedAt == nil {
			t.Error("the hanging row was not stamped, so it stays first in the list")
		}
		if took := time.Since(start); took != rowBudget {
			t.Errorf("the sweep took %s, want the row's %s", took, rowBudget)
		}
	})
}

// endingStripe ends the tick while it answers the first read.
type endingStripe struct {
	*mockStripeClient
	end context.CancelFunc
}

func (e endingStripe) GetPaymentIntent(ctx context.Context, id string) (PaymentIntentResult, error) {
	e.end()
	return PaymentIntentResult{}, context.Canceled
}

// A tick that ends during a row stamps none of the rows it did not check.
func TestReconcile_TickEnds_TheRestIsNotStamped(t *testing.T) {
	ctx, cancel := context.WithCancel(postgres.WithLivemode(context.Background(), true))
	defer cancel()
	store := rowStore{newMockReconcileStore(unknownRow("inv_1", "pi_1"), unknownRow("inv_2", "pi_2"))}
	r := NewReconciler(endingStripe{&mockStripeClient{}, cancel}, store, &recordingSettler{}, time.Second)
	_, _ = r.Run(ctx, 50)
	if store.byID["inv_2"].ProviderSyncedAt != nil {
		t.Error("the row the tick never reached was stamped as checked")
	}
}

// liveLedger fails a touch on an ended context, as the store does. The mark of
// one session hangs, as one that waits for its row.
type liveLedger struct {
	fakeHostedLedger
	hangOn string
}

func (l *liveLedger) MarkExpired(ctx context.Context, tenantID, id string) error {
	if id == l.hangOn {
		<-ctx.Done()
		return ctx.Err()
	}
	return l.fakeHostedLedger.MarkExpired(ctx, tenantID, id)
}

func (l *liveLedger) TouchReconcile(ctx context.Context, tenantID, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return l.fakeHostedLedger.TouchReconcile(ctx, tenantID, id)
}

// A session whose mark waits for a lock ends at rowBudget. It is touched, so it
// rotates, and the next is checked.
func TestHostedSweep_HangingSession_RotatesAndTheRestGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newMockReconcileStore(domain.Invoice{ID: "inv_open", TenantID: "t1", Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentFailed})
		ledger := &liveLedger{hangOn: "cks_hang", fakeHostedLedger: fakeHostedLedger{rows: []CheckoutClaim{
			{ID: "cks_hang", TenantID: "t1", InvoiceID: "inv_open", StripeSessionID: "cs_hang", Status: "open"},
			{ID: "cks_exp", TenantID: "t1", InvoiceID: "inv_open", StripeSessionID: "cs_exp", Status: "open"},
		}}}
		r := NewReconciler(&mockStripeClient{}, store, &recordingSettler{}, time.Second)
		r.SetHostedSessions(ledger, fakeSessionReader{"cs_exp": {Status: "expired"}, "cs_hang": {Status: "expired"}}, nil)
		_, _ = r.Run(postgres.WithLivemode(context.Background(), true), 50)
		assertIDs(t, "expired", ledger.expired, "cks_exp")
		assertIDs(t, "touched", ledger.touched, "cks_hang")
	})
}

// endingSessions ends the tick while it answers the first read.
type endingSessions struct{ end context.CancelFunc }

func (e endingSessions) GetCheckoutSession(context.Context, string) (CheckoutSessionResult, error) {
	e.end()
	return CheckoutSessionResult{}, context.Canceled
}

// A tick that ends during a session touches none of those it did not check.
func TestHostedSweep_TickEnds_TheRestIsNotTouched(t *testing.T) {
	ctx, cancel := context.WithCancel(postgres.WithLivemode(context.Background(), true))
	defer cancel()
	ledger := &liveLedger{fakeHostedLedger: fakeHostedLedger{rows: []CheckoutClaim{
		{ID: "cks_1", TenantID: "t1", InvoiceID: "inv_1", StripeSessionID: "cs_1", Status: "open"},
		{ID: "cks_2", TenantID: "t1", InvoiceID: "inv_1", StripeSessionID: "cs_2", Status: "open"},
	}}}
	r := NewReconciler(&mockStripeClient{}, newMockReconcileStore(), &recordingSettler{}, time.Second)
	r.SetHostedSessions(ledger, endingSessions{cancel}, nil)
	_, _ = r.Run(ctx, 50)
	assertIDs(t, "touched", ledger.touched, "cks_1")
}
