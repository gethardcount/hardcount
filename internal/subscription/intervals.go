package subscription

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// ADR-101: billing_intervals writers.
//
// Every write that changes what an item bills records its billable
// lifetime [starts_at, ends_at) in the SAME transaction as the item write:
// a create opens one interval per item, the boundary apply of a scheduled
// plan change ends the item's interval and opens its successor, and a cancel
// seals them all. The billing reader reads only this table, and nothing
// reconstructs it: every database starts from the goose baseline with these
// writers in place, so the table is complete from an item's first billable
// instant (TestIntervals_FreshDatabaseNeedsNoBackfill).
//
// Interval writers run on the caller's tx and are loud: a failed interval
// write fails the whole item write. The table's exclusion constraints (one
// open per item, no overlaps) turn writer bugs into transaction errors
// instead of silent misbilling. Lock order everywhere is subscription row →
// item rows → interval rows.

// intervalOpenForItems opens one interval per item at the subscription's
// current_billing_period_start — the creation writer. The stored period
// start is used as is: it is already day-snapped (firstPeriodFromStart), and
// re-snapping here would re-introduce the derive-at-read bug class this
// table exists to end. livemode is stamped by the set_livemode trigger from
// the tx session, like every mode-aware table.
func intervalOpenForItems(ctx context.Context, tx *sql.Tx, sub domain.Subscription, source string) error {
	if sub.CurrentBillingPeriodStart == nil {
		return fmt.Errorf("interval open (%s): subscription %s is %s with no current_billing_period_start", source, sub.ID, sub.Status)
	}
	for _, it := range sub.Items {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO billing_intervals (tenant_id, subscription_id, subscription_item_id, plan_id, quantity, starts_at, source)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			sub.TenantID, sub.ID, it.ID, it.PlanID, it.Quantity, *sub.CurrentBillingPeriodStart, source,
		)
		if err != nil {
			return fmt.Errorf("open billing interval item %s (%s): %w", it.ID, source, err)
		}
	}
	return nil
}

// intervalChangePlan ends the item's open interval at `at` and opens its
// successor on newPlanID, at the same quantity: the writer of a scheduled
// plan change, applied at the period boundary it was due at. `at` must fall
// inside the open interval. An item with no open interval, or an instant
// before it starts, is a writer bug and fails the tx. An item already on
// newPlanID writes nothing.
func intervalChangePlan(ctx context.Context, tx *sql.Tx, itemID string, at time.Time, newPlanID string) error {
	var id, tenantID, subID, planID string
	var qty int64
	var startsAt time.Time
	err := tx.QueryRowContext(ctx, `
		SELECT id, tenant_id, subscription_id, plan_id, quantity, starts_at
		FROM billing_intervals
		WHERE subscription_item_id = $1 AND ends_at IS NULL
		FOR UPDATE`,
		itemID,
	).Scan(&id, &tenantID, &subID, &planID, &qty, &startsAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("interval plan change: item %s has no open billing interval", itemID)
	}
	if err != nil {
		return fmt.Errorf("interval plan change item %s: %w", itemID, err)
	}
	if startsAt.After(at) {
		return fmt.Errorf("interval plan change: instant %s is before item %s's open interval (sub %s)", at.UTC().Format(time.RFC3339Nano), itemID, subID)
	}
	if planID == newPlanID {
		return nil
	}
	// Seal the open interval at `at` (shrink BEFORE insert so the no-overlap
	// exclusion never sees both ranges wide).
	if _, err := tx.ExecContext(ctx, `UPDATE billing_intervals SET ends_at = $1 WHERE id = $2`, at, id); err != nil {
		return fmt.Errorf("interval plan change close %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO billing_intervals (tenant_id, subscription_id, subscription_item_id, plan_id, quantity, starts_at, source)
		VALUES ($1,$2,$3,$4,$5,$6,'plan_scheduled')`,
		tenantID, subID, itemID, newPlanID, qty, at,
	); err != nil {
		return fmt.Errorf("interval plan change open item %s: %w", itemID, err)
	}
	return nil
}

// intervalCloseAllForCancel seals every open interval under the sub at
// LEAST(canceledAt, current period end): a cancel now closes at the cancel
// instant, and a cancel at the period's end, fired by a close that may run
// late, closes no later than the period the final invoice covers.
// GREATEST(starts_at, …) is the floor: an interval that opened after the
// cancel instant gets zero width, not a negative range, and the earlier,
// already-billed intervals keep their history.
func intervalCloseAllForCancel(ctx context.Context, tx *sql.Tx, sub domain.Subscription, canceledAt time.Time) error {
	closeAt := canceledAt
	if sub.CurrentBillingPeriodEnd != nil && sub.CurrentBillingPeriodEnd.Before(closeAt) {
		closeAt = *sub.CurrentBillingPeriodEnd
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE billing_intervals SET ends_at = GREATEST(starts_at, $1::timestamptz)
		WHERE subscription_id = $2 AND ends_at IS NULL`,
		closeAt, sub.ID,
	)
	if err != nil {
		return fmt.Errorf("interval close-all (cancel) sub %s: %w", sub.ID, err)
	}
	return nil
}
