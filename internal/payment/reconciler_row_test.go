package payment

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// These tests run in virtual time: a row that hangs waits out its real limit
// at once, and one with no limit ends the test as a deadlock.

// hangingStripe hangs the read of one PaymentIntent.
type hangingStripe struct {
	*mockStripeClient
	hangOn string
}

func (h hangingStripe) GetPaymentIntent(ctx context.Context, id string) (PaymentIntentResult, error) {
	if id == h.hangOn {
		<-ctx.Done()
		return PaymentIntentResult{}, ctx.Err()
	}
	return h.mockStripeClient.GetPaymentIntent(ctx, id)
}

// rowStore is the mock store whose writes fail on an ended context, as the real
// store's do. Its first stale hold hangs.
type rowStore struct {
	*mockReconcileStore
	holds   []domain.StaleChargeHold
	cleared []string
	checked []string
}

func (s *rowStore) RecordProviderSync(ctx context.Context, tenantID, id, status string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.mockReconcileStore.RecordProviderSync(ctx, tenantID, id, status)
}

func (s *rowStore) ListStaleChargeHolds(context.Context, int, []string) ([]domain.StaleChargeHold, error) {
	return s.holds, nil
}

func (s *rowStore) ClearStaleChargeHold(ctx context.Context, _, id string, _ time.Time, _ int64, _ bool) (bool, error) {
	if id == s.holds[0].Invoice.ID {
		<-ctx.Done()
		return false, ctx.Err()
	}
	s.cleared = append(s.cleared, id)
	return true, nil
}

func (s *rowStore) MarkStaleHoldChecked(ctx context.Context, _, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.checked = append(s.checked, id)
	return nil
}

// A row whose Stripe read gets no answer ends at rowBudget. It is stamped, so
// it rotates behind the others, and the sweep goes on with the next.
func TestReconcile_HangingRow_IsStampedAndTheNextIsWorked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		row := func(id, pi string) domain.Invoice {
			return domain.Invoice{ID: id, TenantID: "t1", Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentUnknown, StripePaymentIntentID: pi}
		}
		store := &rowStore{mockReconcileStore: newMockReconcileStore(row("inv_hang", "pi_hang"), row("inv_next", "pi_next"))}
		client := hangingStripe{&mockStripeClient{piStates: map[string]PaymentIntentResult{"pi_next": {ID: "pi_next", Status: "succeeded"}}}, "pi_hang"}
		settler := &recordingSettler{}
		r := NewReconciler(client, store, settler, time.Second)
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

// A stale hold whose clear hangs ends at rowBudget. It is stamped, and the next
// hold is cleared.
func TestStaleHold_HangingRow_IsStampedAndTheNextIsCleared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := func(id string) domain.StaleChargeHold {
			return domain.StaleChargeHold{Invoice: domain.Invoice{ID: id, TenantID: "t1", Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending}}
		}
		store := &rowStore{mockReconcileStore: newMockReconcileStore(), holds: []domain.StaleChargeHold{hold("inv_hang"), hold("inv_next")}}
		r := NewReconciler(&mockStripeClient{}, store, &recordingSettler{}, time.Second)
		_, errs := r.Run(postgres.WithLivemode(context.Background(), true), 50)
		if len(errs) != 1 {
			t.Errorf("errors %v, want the hanging row's", errs)
		}
		assertIDs(t, "cleared", store.cleared, "inv_next")
		assertIDs(t, "checked", store.checked, "inv_hang")
	})
}

type hangingSessionReader struct {
	fakeSessionReader
	hangOn string
}

func (h hangingSessionReader) GetCheckoutSession(ctx context.Context, id string) (CheckoutSessionResult, error) {
	if id == h.hangOn {
		<-ctx.Done()
		return CheckoutSessionResult{}, ctx.Err()
	}
	return h.fakeSessionReader.GetCheckoutSession(ctx, id)
}

// liveLedger fails a touch on an ended context, as the store does.
type liveLedger struct{ fakeHostedLedger }

func (l *liveLedger) TouchReconcile(ctx context.Context, tenantID, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return l.fakeHostedLedger.TouchReconcile(ctx, tenantID, id)
}

// A session whose read gets no answer ends at rowBudget. It is touched, so it
// rotates, and the next is checked.
func TestHostedSweep_HangingSession_RotatesAndTheRestGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newMockReconcileStore(domain.Invoice{ID: "inv_open", TenantID: "t1", Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentFailed})
		ledger := &liveLedger{fakeHostedLedger{rows: []CheckoutClaim{
			{ID: "cks_hang", TenantID: "t1", InvoiceID: "inv_open", StripeSessionID: "cs_hang", Status: "open"},
			{ID: "cks_exp", TenantID: "t1", InvoiceID: "inv_open", StripeSessionID: "cs_exp", Status: "open"},
		}}}
		r := NewReconciler(&mockStripeClient{}, store, &recordingSettler{}, time.Second)
		r.SetHostedSessions(ledger, hangingSessionReader{fakeSessionReader{"cs_exp": {Status: "expired"}}, "cs_hang"}, nil)
		_, _ = r.Run(postgres.WithLivemode(context.Background(), true), 50)
		assertIDs(t, "expired", ledger.expired, "cks_exp")
		assertIDs(t, "touched", ledger.touched, "cks_hang")
	})
}
