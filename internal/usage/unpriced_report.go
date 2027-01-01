package usage

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// This file sends the usage.unpriced webhook: once an hour, one event for
// each account with new usage no price bills.
//
// usage_unpriced_reports.reported_to keeps how far each account has been
// reported. A report moves reported_to in the transaction that queues the
// event, and only if no other report has moved it since this one read it. So
// each hour is reported once, even when a server that has just lost the
// billing job runs beside the one that took it over.

// unpricedReportMargin is how long to wait after an hour ends before
// reporting it. An event's ingested_at is when its transaction started, so it
// can appear after its hour ended. One that takes longer than this misses the
// webhook, but the dashboard's list still shows it.
const unpricedReportMargin = 5 * time.Minute

// UnpricedReportStore keeps how far each account has been reported.
type UnpricedReportStore interface {
	// UnpricedReportsDue returns the time to report up to (unpricedReportTo),
	// and the accounts with events before it not yet reported, in ctx's mode.
	UnpricedReportsDue(ctx context.Context, now time.Time) (time.Time, []UnpricedReportDue, error)
	// ClaimUnpricedReport moves the account's reported_to from was (nil:
	// none) to to, and runs queue in the same transaction. It returns false,
	// with nothing written, when another run moved it first.
	ClaimUnpricedReport(ctx context.Context, tenantID string, was *time.Time, to time.Time, queue func(*sql.Tx) error) (bool, error)
}

// UnpricedReportDue is an account to report. From is where the report starts:
// ReportedTo, or, for a first report, the hour its first event arrived.
type UnpricedReportDue struct {
	TenantID   string
	From       time.Time
	ReportedTo *time.Time
}

// unpricedReportTo returns the time to report up to: the last whole hour that
// ended at least unpricedReportMargin ago. It uses the earlier of the
// server's and the database's clocks. ingested_at is the database's time, so
// a server clock ahead of it could skip events still to come.
func unpricedReportTo(now, dbNow time.Time) time.Time {
	if dbNow.Before(now) {
		now = dbNow
	}
	return now.Add(-unpricedReportMargin).Truncate(time.Hour)
}

// OutboxEnqueuer queues an outbound webhook event in the caller's transaction.
// *webhook.OutboxStore implements it.
type OutboxEnqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// UnpricedReporter sends usage.unpriced.
type UnpricedReporter struct {
	list   *Unpriced
	store  UnpricedReportStore
	outbox OutboxEnqueuer
	clock  clock.Clock
}

// NewUnpricedReporter returns a reporter that takes its lines from list and
// queues events on outbox.
func NewUnpricedReporter(list *Unpriced, store UnpricedReportStore, outbox OutboxEnqueuer, clk clock.Clock) *UnpricedReporter {
	return &UnpricedReporter{list: list, store: store, outbox: outbox, clock: clk}
}

// ReportUnpricedUsage reports every account that is due, in ctx's mode, and
// returns how many events it queued. One account's failure does not stop the
// others.
func (r *UnpricedReporter) ReportUnpricedUsage(ctx context.Context) (int, []error) {
	to, due, err := r.store.UnpricedReportsDue(ctx, r.clock.Now(ctx))
	if err != nil {
		return 0, []error{err}
	}
	queued, errs := 0, []error(nil)
	for _, d := range due {
		sent, err := r.report(ctx, d, to)
		if err != nil {
			errs = append(errs, fmt.Errorf("usage.unpriced for %s: %w", d.TenantID, err))
			continue
		}
		if sent {
			queued++
		}
	}
	return queued, errs
}

// report queues one account's event up to to. It returns false when there was
// nothing to send, or another run reported first.
func (r *UnpricedReporter) report(ctx context.Context, d UnpricedReportDue, to time.Time) (bool, error) {
	lines, err := r.list.lines(ctx, d.TenantID, UnpricedRange{Since: d.From, Before: to, ByArrival: true})
	if err != nil {
		return false, err
	}
	// With no lines, because a price now takes them all, still move the mark,
	// so the next report does not read the same events.
	var queue func(*sql.Tx) error
	if len(lines) > 0 {
		data := domain.UnpricedUsageWebhookData(domain.NewUnpricedUsageReport(d.From, to, lines))
		queue = func(tx *sql.Tx) error {
			_, err := r.outbox.Enqueue(ctx, tx, d.TenantID, domain.EventUsageUnpriced, data)
			return err
		}
	}
	claimed, err := r.store.ClaimUnpricedReport(ctx, d.TenantID, d.ReportedTo, to, queue)
	if err != nil || !claimed || queue == nil {
		return false, err
	}
	slog.InfoContext(ctx, "usage.unpriced queued", "tenant_id", d.TenantID, "from", d.From, "to", to, "lines", len(lines))
	return true, nil
}
