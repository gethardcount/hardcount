package webhook

import (
	"context"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"log/slog"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

// DispatcherConfig sets how the Dispatcher runs.
type DispatcherConfig struct {
	// Interval is the wait between two batches, 2 s if zero.
	Interval time.Duration
	// BatchSize is the most rows claimed at once, 25 if zero.
	BatchSize int
	// BatchTimeout limits one batch, BatchSize times outboxPerRowBudget if
	// zero. It must be shorter than the claim lease,
	// outboxClaimLease(BatchSize). Otherwise another claim could take a row
	// while this batch still works on it (ADR-072).
	BatchTimeout time.Duration
}

// Dispatcher turns the rows of webhook_outbox into webhook events and
// deliveries (Service.dispatchFromOutbox). Each row is marked dispatched in
// the transaction that saves its event and deliveries. Sending a failed
// delivery again is then the work of Service.StartRetryWorker.
type Dispatcher struct {
	outbox *OutboxStore
	svc    *Service
	cfg    DispatcherConfig
	gate   leader.Gate
}

// NewDispatcher returns a dispatcher. gate lets it run only on the leader
// (ADR-114). It is a required argument, so that it cannot be forgotten; tests
// pass leader.AlwaysLead{}.
func NewDispatcher(outbox *OutboxStore, svc *Service, cfg DispatcherConfig, gate leader.Gate) *Dispatcher {
	if cfg.Interval <= 0 {
		cfg.Interval = 2 * time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 25
	}
	if cfg.BatchTimeout <= 0 {
		// Enough time for every row of the batch. With less, the batch would
		// end before its last rows, and each of them would have lost a try
		// without one.
		cfg.BatchTimeout = time.Duration(cfg.BatchSize) * outboxPerRowBudget
	}
	return &Dispatcher{outbox: outbox, svc: svc, cfg: cfg, gate: gate}
}

// Config returns the configuration with its defaults filled in.
func (d *Dispatcher) Config() DispatcherConfig { return d.cfg }

// Start runs the dispatcher until ctx ends.
func (d *Dispatcher) Start(ctx context.Context) {
	slog.InfoContext(ctx, "webhook outbox dispatcher started",
		"interval", d.cfg.Interval.String(),
		"batch_size", d.cfg.BatchSize,
	)
	scheduler.Run(ctx, leader.RoleWebhookOutbox, d.cfg.Interval, d.gate, d.tick)
}

// tick works through one batch. An error is logged, and the next tick tries
// again.
func (d *Dispatcher) tick(ctx context.Context) {
	batchCtx, cancel := context.WithTimeout(ctx, d.cfg.BatchTimeout)
	defer cancel()

	n, err := d.outbox.ProcessBatch(batchCtx, d.cfg.BatchSize, d.handle)
	if err != nil {
		slog.ErrorContext(ctx, "webhook outbox dispatcher: batch error", "error", err)
		return
	}
	if n > 0 {
		slog.DebugContext(ctx, "webhook outbox dispatcher: batch processed", "count", n)
	}
}

// handle dispatches one row. An error means that the row is tried again, until
// MaxOutboxAttempts.
//
// It sets the row's mode on ctx, because the dispatcher has none of its own.
// The event then gets the row's mode and goes only to endpoints of that mode.
func (d *Dispatcher) handle(ctx context.Context, row OutboxRow) error {
	ctx = postgres.WithLivemode(ctx, row.Livemode)
	return d.svc.dispatchFromOutbox(ctx, row.ID, row.TenantID, row.EventType, row.Payload)
}
