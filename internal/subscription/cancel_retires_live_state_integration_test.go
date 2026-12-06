package subscription

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// A canceled subscription carries no cancel schedule: it says what a live
// subscription does next. Every cancel writer used to leave it, so the API
// and the dashboard showed a scheduled cancel (with Undo) on a canceled
// subscription.

// liveStateRig is one tenant with a plan, for subscriptions that carry a
// cancel schedule.
type liveStateRig struct {
	t        *testing.T
	ctx      context.Context
	db       *postgres.DB
	store    *PostgresStore
	tenantID string
	custID   string
	planA    domain.Plan
	now      time.Time
}

func newLiveStateRig(t *testing.T, name string) *liveStateRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	return &liveStateRig{
		t: t, ctx: ctx, db: db, store: NewPostgresStore(db), tenantID: tenantID,
		custID: ivCustomer(t, db, ctx, tenantID, "cus_live_state"),
		planA:  ivPlan(t, db, ctx, tenantID, "live-state-a", 1000),
		now:    time.Now().UTC().Truncate(time.Second),
	}
}

// seed creates an active subscription. The caller schedules its cancel.
func (r *liveStateRig) seed(code string) domain.Subscription {
	r.t.Helper()
	start := r.now.Add(-24 * time.Hour)
	end := start.AddDate(0, 1, 0)
	in := domain.Subscription{
		Code: code, DisplayName: code, CustomerID: r.custID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt: &start, CurrentBillingPeriodStart: &start, CurrentBillingPeriodEnd: &end, NextBillingAt: &end,
		PlanID: r.planA.ID,
	}
	sub, err := r.store.Create(r.ctx, r.tenantID, in)
	if err != nil {
		r.t.Fatalf("create %s: %v", code, err)
	}
	return sub
}

func (r *liveStateRig) schedule(sub domain.Subscription) {
	r.t.Helper()
	if _, err := r.store.ScheduleCancellation(r.ctx, r.tenantID, sub.ID); err != nil {
		r.t.Fatalf("schedule cancel: %v", err)
	}
}

// requireRetired fails unless sub (the returned and the stored row) is
// canceled with no schedule.
func (r *liveStateRig) requireRetired(label string, sub domain.Subscription) {
	r.t.Helper()
	if sub.Status != domain.SubscriptionCanceled {
		r.t.Fatalf("%s: status %s, want canceled", label, sub.Status)
	}
	if sub.CancelAtPeriodEnd {
		r.t.Errorf("%s: cancel schedule left on a canceled subscription: cancel_at_period_end=%v", label, sub.CancelAtPeriodEnd)
	}
	if sub.PlanID != r.planA.ID {
		r.t.Errorf("%s: plan %q, want %s: the cancel keeps the plan the subscription billed", label, sub.PlanID, r.planA.ID)
	}
}

// TestCancelWriters_RetireLiveOnlyState runs each cancel writer on a
// subscription with a cancel schedule. Each must hand back, and store, a row
// with no schedule. Each writer queues one subscription.canceled whose
// subscription is the stored row (ADR-131): queued before the retire, it
// would still show the schedule.
//
// Mutation: drop retireLiveOnlyStateTx from any one writer and its case
// fails; queue the event before the retire and every case fails.
func TestCancelWriters_RetireLiveOnlyState(t *testing.T) {
	r := newLiveStateRig(t, "Cancel Retires Live State")
	r.store.SetOutboxEnqueuer(webhook.NewOutboxStore(r.db))

	type writer struct {
		name   string
		cancel func(t *testing.T, sub domain.Subscription) domain.Subscription
	}
	writers := []writer{
		{"CancelAtomicWithBill", func(t *testing.T, sub domain.Subscription) domain.Subscription {
			r.schedule(sub)
			got, err := r.store.CancelAtomicWithBill(r.ctx, r.tenantID, sub.ID, SnapshotOf(sub), r.now, nil)
			if err != nil {
				t.Fatalf("cancel: %v", err)
			}
			return got
		}},
		{"FireScheduledCancellationTx", func(t *testing.T, sub domain.Subscription) domain.Subscription {
			r.schedule(sub)
			var got domain.Subscription
			if err := r.store.WithTenantTx(r.ctx, r.tenantID, func(tx *sql.Tx) error {
				var err error
				got, err = r.store.FireScheduledCancellationTx(r.ctx, tx, r.tenantID, sub.ID, SnapshotOf(sub), r.now)
				return err
			}); err != nil {
				t.Fatalf("fire at period end: %v", err)
			}
			return got
		}},
	}
	for _, w := range writers {
		t.Run(w.name, func(t *testing.T) {
			sub := r.seed("sub-live-state-" + strings.ToLower(w.name))

			got := w.cancel(t, sub)

			r.requireRetired("returned row", got)
			stored, err := r.store.Get(r.ctx, r.tenantID, sub.ID)
			if err != nil {
				t.Fatalf("re-read: %v", err)
			}
			r.requireRetired("stored row", stored)
			sent := r.canceledEvent(sub.ID)
			var sentSub domain.Subscription
			if err := json.Unmarshal(sent, &sentSub); err != nil {
				t.Fatalf("decode subscription.canceled: %v", err)
			}
			r.requireRetired("subscription.canceled", sentSub)
			var sentMap any
			if err := json.Unmarshal(sent, &sentMap); err != nil {
				t.Fatalf("decode subscription.canceled: %v", err)
			}
			sentJSON, _ := json.Marshal(sentMap)
			want, _ := json.Marshal(domain.SubscriptionWebhookData(stored, nil)[domain.WebhookResourceSubscription])
			if string(sentJSON) != string(want) {
				t.Errorf("subscription.canceled is not the stored row:\n event %s\nstored %s", sentJSON, want)
			}
		})
	}
}

// canceledEvent is the subscription, as JSON, of the one
// subscription.canceled queued for subID.
func (r *liveStateRig) canceledEvent(subID string) json.RawMessage {
	r.t.Helper()
	var raws [][]byte
	if err := r.db.WithTenantTx(r.ctx, r.tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(r.ctx, `SELECT payload FROM webhook_outbox
			WHERE event_type = $1 AND payload->'subscription'->>'id' = $2`, domain.EventSubscriptionCanceled, subID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			raws = append(raws, raw)
		}
		return rows.Err()
	}); err != nil {
		r.t.Fatalf("read outbox: %v", err)
	}
	if len(raws) != 1 {
		r.t.Fatalf("subscription.canceled rows for %s: %d, want 1", subID, len(raws))
	}
	var payload struct {
		Subscription json.RawMessage `json:"subscription"`
	}
	if err := json.Unmarshal(raws[0], &payload); err != nil {
		r.t.Fatalf("decode subscription.canceled: %v", err)
	}
	return payload.Subscription
}
