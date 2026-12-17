package gate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

const (
	// warnEvery is how often the credit_warning job runs. It is a judgment: a
	// warning goes out about a minute after the figure falls, and running
	// more often would read the same customers' figures more often.
	warnEvery = time.Minute
	// warnLookBack widens each search for customers whose usage or ledger
	// moved. A row is dated by its event or by the request that wrote it,
	// which can be minutes before the row is there to find: a gateway's batch
	// of usage, a long transaction. A row dated further back is found at the
	// customer's next one. Five minutes is a judgment, like the usage.unpriced
	// report's margin: a wider look-back reads more customers on every run.
	warnLookBack = 5 * time.Minute
	// warnMostBack is the furthest a search starts back before warnLookBack
	// widens it, so a search goes back 65 minutes at most: on a process's
	// first run, or after no process ran the job for that long. It covers
	// the runs other servers made while they held the job.
	warnMostBack = time.Hour
	// warnReads is how many figures a run reads at once, beside the gate's own
	// maxFigures. It is a judgment, as maxFigures is: it leaves connections
	// for requests, and a run with many customers to check takes longer.
	warnReads = 5
	// warnCheckLimit ends one customer's check: its reads and its write. It is
	// a judgment: it stops a stuck check from holding one of the warnReads
	// slots for good.
	warnCheckLimit = time.Minute
)

// BalanceLowData builds credit.balance_low's data on tx, with its reason
// taken from the ledger's falls since since. Implemented by
// *credit.PostgresStore.
type BalanceLowData interface {
	BalanceLowDataTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, currency string, since time.Time, extra map[string]any) (map[string]any, error)
}

// Enqueuer queues an outbound webhook event on the caller's tx. Implemented
// by *webhook.OutboxStore.
type Enqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// Warner sends credit.balance_low when a customer's figure, what is left of
// their credit with usage not yet invoiced, falls under the account's warning
// level: once per crossing, until a read finds the figure back at or above
// the level. It is the credit_warning job, which runs once a minute on one
// server, in live mode, then test mode. Each run reads the customers whose
// usage or ledger moved, or whose credit expired, since this process's last
// run. So a figure that changes with none of these (a voided invoice, a price
// change) is read at the customer's next usage or ledger entry.
type Warner struct {
	store    *PostgresStore
	marks    MarksReader
	figures  Figures
	balances BalanceLowData
	outbox   Enqueuer

	// searched is when each mode's last whole run in this process started.
	searched map[bool]time.Time
}

// NewWarner reads figures with figures, and queues the event on outbox with
// balances' data.
func NewWarner(store *PostgresStore, figures Figures, balances BalanceLowData, outbox Enqueuer) *Warner {
	return &Warner{store: store, marks: store, figures: figures, balances: balances, outbox: outbox, searched: map[bool]time.Time{}}
}

// Start runs the job under gate's leases until ctx ends.
func (w *Warner) Start(ctx context.Context, gate leader.Gate) {
	scheduler.Run(ctx, leader.RoleCreditWarning, warnEvery, gate, w.Run, nil)
}

// Run is one run of the job, live mode then test mode. Its writes need ctx to
// carry the credit_warning lease token, as Start's runs do.
func (w *Warner) Run(ctx context.Context) {
	levels, err := w.store.Levels(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "credit warning: the accounts' warning levels were not read", "error", err)
		return
	}
	for _, live := range []bool{true, false} {
		w.runMode(postgres.WithLivemode(ctx, live), live, levels)
	}
}

// runMode checks the candidates of every account, warnReads at a time
// across the accounts.
func (w *Warner) runMode(ctx context.Context, live bool, levels []Level) {
	started := time.Now()
	since := started.Add(-warnMostBack)
	if last := w.searched[live]; last.After(since) {
		since = last
	}
	since = since.Add(-warnLookBack)
	slots := make(chan struct{}, warnReads)
	var wg sync.WaitGroup
	for _, l := range levels {
		if ctx.Err() != nil {
			break
		}
		w.runAccount(ctx, l, since, started, slots, &wg)
	}
	wg.Wait()
	// A run cut short searches its window again next time.
	if ctx.Err() == nil {
		w.searched[live] = started
	}
}

// runAccount starts a check of each of the account's candidates, each when
// it takes a slot. wg counts the checks.
func (w *Warner) runAccount(ctx context.Context, l Level, since, until time.Time, slots chan struct{}, wg *sync.WaitGroup) {
	candidates, err := w.store.Candidates(ctx, l.TenantID, since, until)
	if err != nil {
		if ctx.Err() == nil {
			slog.ErrorContext(ctx, "credit warning: the customers to check were not read", "tenant_id", l.TenantID, "error", err)
		}
		return
	}
	for _, c := range candidates {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			if err := w.check(ctx, l, c, since); err != nil {
				slog.ErrorContext(ctx, "credit warning: a customer was not checked", "tenant_id", l.TenantID, "customer_id", c.CustomerID, "error", err)
			}
		}()
	}
}

// check reads the customer's figure and moves their mark: it sends the
// warning when the figure is under the level and the customer can be warned,
// and clears the mark when the figure is back at or above it. It binds one
// instant, so the figure and the reason read the same time. A panic is its
// error: a goroutine's panic would stop the server.
func (w *Warner) check(ctx context.Context, l Level, c Candidate, since time.Time) (err error) {
	ctx, cancel := run.Limit(clock.EnsureEffectiveNow(ctx, clock.Real()), warnCheckLimit)
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "credit warning: a check panicked", "tenant_id", l.TenantID, "customer_id", c.CustomerID, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			err = fmt.Errorf("the check panicked: %v", p)
		}
	}()
	figure, ok, err := w.steadyFigure(ctx, l.TenantID, c.ExternalID)
	if err != nil || !ok {
		return err
	}
	left := figure.EstimatedRemainingCents - figure.PastZeroCents
	switch {
	case left >= l.Cents && c.Warned:
		return w.store.Rearm(ctx, l.TenantID, c.CustomerID)
	case left < l.Cents && !c.Warned:
		_, err := w.store.Warn(ctx, l.TenantID, c.CustomerID, figure.Currency, func(tx *sql.Tx) error {
			data, err := w.balances.BalanceLowDataTx(ctx, tx, l.TenantID, c.CustomerID, figure.Currency, since,
				map[string]any{"threshold_cents": l.Cents, "live_balance": figure})
			if err != nil {
				return err
			}
			_, err = w.outbox.Enqueue(ctx, tx, l.TenantID, domain.EventCreditBalanceLow, data)
			return err
		})
		return err
	}
	return nil
}

// steadyFigure reads the customer's figure between two reads of their marks,
// and again when the marks differ, as an ask does (Service.read). A period
// that closes during the read can make the figure read high, and a high
// reading would clear a mark that the next read sets again: a second warning
// for one crossing. false: the customer has no figure now (archived, gone, or
// no active subscription).
func (w *Warner) steadyFigure(ctx context.Context, tenantID, externalID string) (domain.CreditLiveCurrency, bool, error) {
	m, err := w.marks.Marks(ctx, tenantID, externalID)
	for reads := 0; ; reads++ {
		if errors.Is(err, errs.ErrNotFound) || err == nil && (m.Archived || m.Subscriptions == "") {
			return domain.CreditLiveCurrency{}, false, nil
		}
		if err != nil {
			return domain.CreditLiveCurrency{}, false, fmt.Errorf("read marks: %w", err)
		}
		if reads == maxReads {
			return domain.CreditLiveCurrency{}, false, errors.New("the customer changed under every read")
		}
		figure, ok, ferr := w.figures.InvoicedCredit(ctx, tenantID, m.CustomerID)
		if ferr != nil || !ok {
			return figure, ok, ferr
		}
		var after Marks
		if after, err = w.marks.Marks(ctx, tenantID, externalID); err == nil && after == m {
			return figure, true, nil
		}
		m = after
	}
}
