package subscription

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// This file writes billing_intervals: the time, [starts_at, ends_at), a
// subscription's plan bills usage (ADR-101). There are two writes, each in the
// transaction that writes the subscription:
//
//   - creating a subscription opens its row (intervalOpen);
//   - canceling it ends the open row (intervalCloseForCancel).
//
// Billing reads only this table to know what time to bill, and nothing can
// rebuild it. So a failed write here must fail the whole transaction. The
// table's constraints refuse a second open row and rows that overlap, so a bug
// in a writer is an error and not a wrong bill.
//
// Lock the subscription's row first, and its interval rows second.

// intervalOpen opens the interval of a new subscription. It starts at
// started_at, not at the period's start, which is 00:00 that day. So usage
// from earlier that day is billed by the plan the customer had then, or by
// none. The invoice still shows the period from 00:00 (ADR-012).
//
// Without a started_at, or with one before the period, it starts at the
// period's start.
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

// intervalCloseForCancel ends the subscription's open interval at canceledAt,
// or at the period's end if that is earlier: the final invoice covers no more.
// An interval that starts later ends where it starts, so it is empty and not
// negative.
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
