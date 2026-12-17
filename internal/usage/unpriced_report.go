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

// The hourly usage.unpriced webhook. Each billing tick, per mode, it queues
// one event per account with usage no price bills that arrived since the
// account's last report: Home's lines (unpriced.go), read by arrival time
// (ingested_at). usage_unpriced_reports keeps where each account's next
// report starts: its report mark, reported_to. A report moves the mark in
// the transaction that queues its event, and only from the value it read,
// so each hour is reported once across restarts and servers. The billing
// tick runs under the billing leader lease, but this write does not check
// the lease's fencing token (leader_fence), so a server that has just lost
// the lease may still run a report. The compare-and-set keeps the two
// servers from reporting one hour twice.

// unpricedReportMargin is how long after an hour ends it waits to be
// reported. A row's ingested_at is the start of the transaction that wrote
// it, so a request that starts before the hour ends can commit after it.
// Five minutes is a judgment. An ingest transaction usually commits within
// seconds, but one that takes longer than the margin (a large batch, or a
// call waiting on a release's locks) lands in an hour already reported, and
// its rows miss the webhook; Home's list still shows them. A longer margin
// delays every report by as much.
const unpricedReportMargin = 5 * time.Minute

// UnpricedReportStore keeps how far each account has reported
// (PostgresStore implements it).
type UnpricedReportStore interface {
	// UnpricedReportsDue returns the end of the span to report, by
	// unpricedReportTo, and, in the ctx's mode, each account with a flagged
	// row that arrived before it and not yet reported.
	UnpricedReportsDue(ctx context.Context, now time.Time) (time.Time, []UnpricedReportDue, error)
	// ClaimUnpricedReport moves the account's report mark from was (nil:
	// none) to
	// to and runs queue on the same transaction. It returns false, with
	// nothing written, when another run moved the mark first.
	ClaimUnpricedReport(ctx context.Context, tenantID string, was *time.Time, to time.Time, queue func(*sql.Tx) error) (bool, error)
}

// UnpricedReportDue is an account with usage to report. From is where its
// span starts: its report mark, or, on its first report, the hour its first
// such row arrived. ReportedTo is its report mark, nil before its first
// report.
type UnpricedReportDue struct {
	TenantID   string
	From       time.Time
	ReportedTo *time.Time
}

// unpricedReportTo is the end of the span a run reports: the last whole hour
// that ended at least unpricedReportMargin ago, by the server's clock or the
// database's, whichever is behind. ingested_at is the database's time, so a
// server clock ahead of it must not move a report mark past rows still to
// come.
func unpricedReportTo(now, dbNow time.Time) time.Time {
	if dbNow.Before(now) {
		now = dbNow
	}
	return now.Add(-unpricedReportMargin).Truncate(time.Hour)
}

// Enqueuer queues an outbound webhook event on the caller's tx. Implemented
// by *webhook.OutboxStore.
type Enqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// UnpricedReporter queues usage.unpriced.
type UnpricedReporter struct {
	list   *Unpriced
	store  UnpricedReportStore
	outbox Enqueuer
	clock  clock.Clock
}

// NewUnpricedReporter reads lines with list and queues events on outbox.
func NewUnpricedReporter(list *Unpriced, store UnpricedReportStore, outbox Enqueuer, clk clock.Clock) *UnpricedReporter {
	return &UnpricedReporter{list: list, store: store, outbox: outbox, clock: clk}
}

// ReportUnpricedUsage reports, in the ctx's mode, every hour that ended at
// least unpricedReportMargin ago, and returns how many events it queued.
// One account's failure does not stop the others.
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

// report claims d's span up to to and queues its event, when it has lines.
// It returns whether it queued one.
func (r *UnpricedReporter) report(ctx context.Context, d UnpricedReportDue, to time.Time) (bool, error) {
	lines, err := r.list.lines(ctx, d.TenantID, UnpricedRange{Since: d.From, Before: to, ByArrival: true})
	if err != nil {
		return false, err
	}
	// With no lines left, all taken by a price now, the claim still moves
	// the mark, so the next report does not read those rows again.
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
