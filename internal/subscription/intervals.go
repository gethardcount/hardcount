package subscription

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The functions below write billing_intervals (ADR-101): the time
// [starts_at, ends_at) a subscription's plan bills. Only two writes touch
// it, each in the same transaction as its subscription write:
//   - a create opens the subscription's only row (intervalOpen); one from an
//     earlier release can have several;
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

// intervalOpen opens the subscription's interval, on its plan, for a
// create. The row starts when the plan starts: at started_at, not at the
// period start, 00:00 that day (ADR-012, amended 2026-12-14). So no usage
// window of the subscription opens before its plan started, and usage from
// before then is billed by the plan the customer had then, or by no one. The
// first period, shown and printed, still runs from 00:00.
//
// The period start stays the row's earliest start: a subscription stored
// with no started_at, or one before its period, opens there. The
// set_livemode trigger stamps livemode from the tx session.
func intervalOpen(ctx context.Context, tx *sql.Tx, sub domain.Subscription, source string) error {
	if sub.CurrentBillingPeriodStart == nil {
		return fmt.Errorf("interval open (%s): subscription %s is %s with no current_billing_period_start", source, sub.ID, sub.Status)
	}
	start := *sub.CurrentBillingPeriodStart
	if sub.StartedAt != nil && sub.StartedAt.After(start) {
		start = *sub.StartedAt
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, source)
		VALUES ($1,$2,$3,$4,$5)`,
		sub.TenantID, sub.ID, sub.PlanID, start, source,
	); err != nil {
		return fmt.Errorf("open billing interval of subscription %s (%s): %w", sub.ID, source, err)
	}
	return nil
}

// intervalCloseForCancel closes the subscription's open interval at the
// earlier of canceledAt and the current period end: at the cancel instant,
// but no later than the period the final invoice covers. An interval that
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
