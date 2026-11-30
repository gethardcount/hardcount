package subscription

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The functions below write billing_intervals (ADR-101): which plan covers a
// subscription over [starts_at, ends_at). Every write that changes the plan a
// subscription bills writes its row in the same transaction:
//   - a create opens the subscription's first row (intervalOpen);
//   - ApplyDuePlanChange ends the open row at the period boundary and opens
//     the next (intervalChangePlan);
//   - a cancel closes the open row (intervalCloseForCancel).
//
// The billing reader reads only this table, and nothing rebuilds it. Every
// database starts from the baseline migration with these writers in place,
// so the table is complete from a subscription's first billable instant
// (TestIntervals_FreshDatabaseNeedsNoBackfill).
//
// The writers run on the caller's transaction, and a failed interval write
// fails the whole write. The table's exclusion constraints (one open row per
// subscription, no two rows of a subscription overlapping) turn a writer bug
// into a transaction error instead of a wrong bill. Lock order everywhere is
// subscription row, then interval rows.

// intervalOpen opens the subscription's first interval, on its plan, at its
// current_billing_period_start, for a create. The period start is used as
// stored (firstPeriodFromStart already snapped it to the day): deriving it
// again could disagree with the period the subscription bills, the mismatch
// this table exists to prevent. The set_livemode trigger stamps livemode
// from the tx session.
func intervalOpen(ctx context.Context, tx *sql.Tx, sub domain.Subscription, source string) error {
	if sub.CurrentBillingPeriodStart == nil {
		return fmt.Errorf("interval open (%s): subscription %s is %s with no current_billing_period_start", source, sub.ID, sub.Status)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, source)
		VALUES ($1,$2,$3,$4,$5)`,
		sub.TenantID, sub.ID, sub.PlanID, *sub.CurrentBillingPeriodStart, source,
	); err != nil {
		return fmt.Errorf("open billing interval of subscription %s (%s): %w", sub.ID, source, err)
	}
	return nil
}

// intervalChangePlan ends the subscription's open interval at `at` and opens
// the next one on newPlanID, for a scheduled plan change applied at the
// period boundary it was due at. No open interval, or an `at` before the
// open interval starts, is a writer bug and fails the tx. An open interval
// already on newPlanID is left as it is.
func intervalChangePlan(ctx context.Context, tx *sql.Tx, subscriptionID string, at time.Time, newPlanID string) error {
	var id, tenantID, planID string
	var startsAt time.Time
	err := tx.QueryRowContext(ctx, `
		SELECT id, tenant_id, plan_id, starts_at
		FROM billing_intervals
		WHERE subscription_id = $1 AND ends_at IS NULL
		FOR UPDATE`,
		subscriptionID,
	).Scan(&id, &tenantID, &planID, &startsAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("interval plan change: subscription %s has no open billing interval", subscriptionID)
	}
	if err != nil {
		return fmt.Errorf("interval plan change of subscription %s: %w", subscriptionID, err)
	}
	if startsAt.After(at) {
		return fmt.Errorf("interval plan change: instant %s is before subscription %s's open interval", at.UTC().Format(time.RFC3339Nano), subscriptionID)
	}
	if planID == newPlanID {
		return nil
	}
	// Close the open interval before the insert, so neither exclusion
	// constraint (no overlap, one open row) refuses the new row.
	if _, err := tx.ExecContext(ctx, `UPDATE billing_intervals SET ends_at = $1 WHERE id = $2`, at, id); err != nil {
		return fmt.Errorf("interval plan change close %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, source)
		VALUES ($1,$2,$3,$4,'plan_scheduled')`,
		tenantID, subscriptionID, newPlanID, at,
	); err != nil {
		return fmt.Errorf("interval plan change open of subscription %s: %w", subscriptionID, err)
	}
	return nil
}

// intervalCloseForCancel closes the subscription's open interval at the
// earlier of canceledAt and the current period end: a cancel now closes at
// the cancel instant, and a scheduled cancel, fired by a close that may run
// late, no later than the period the final invoice covers. An interval that
// opened after that instant gets zero width (GREATEST(starts_at, …)), not a
// negative range.
func intervalCloseForCancel(ctx context.Context, tx *sql.Tx, sub domain.Subscription, canceledAt time.Time) error {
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
		return fmt.Errorf("interval close (cancel) sub %s: %w", sub.ID, err)
	}
	return nil
}
