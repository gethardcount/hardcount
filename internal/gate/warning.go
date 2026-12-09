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
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

const (
	// warnEvery is how often the credit_warning job runs.
	warnEvery = time.Minute
	// warnLookBack widens each search for customers whose usage or ledger
	// moved. A row is dated by its event or by the request that wrote it,
	// which can be minutes before the row is there to find: a gateway's batch
	// of usage, a long transaction.
	warnLookBack = 5 * time.Minute
	// warnFirstLook is how far back a process's first search reaches, for
	// the minutes no process ran the job.
	warnFirstLook = time.Hour
	// warnReads is how many figures the job reads at once. The gate's own
	// reads have maxFigures more.
	warnReads = 5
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
// usage or ledger moved, or whose credit expired, since the last run. So a
// figure that changes with none of these (a voided invoice, a price change)
// is read at the customer's next usage or ledger entry.
type Warner struct {
	store    *PostgresStore
	marks    MarksReader
	figures  Figures
	balances BalanceLowData
	outbox   Enqueuer

	// searched is when each mode's last whole run started.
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

func (w *Warner) runMode(ctx context.Context, live bool, levels []Level) {
	//nolint:forbidigo // wall-clock: the search window, not a billing instant
	started := time.Now()
	since := w.searched[live]
	if since.IsZero() {
		since = started.Add(-warnFirstLook)
	}
	since = since.Add(-warnLookBack)
	for _, l := range levels {
		w.runAccount(ctx, l, since, started)
	}
	// A run cut short searches its window again next time.
	if ctx.Err() == nil {
		w.searched[live] = started
	}
}

// runAccount checks the account's candidates, warnReads at a time.
func (w *Warner) runAccount(ctx context.Context, l Level, since, until time.Time) {
	candidates, err := w.store.Candidates(ctx, l.TenantID, since, until)
	if err != nil {
		slog.ErrorContext(ctx, "credit warning: the customers to check were not read", "tenant_id", l.TenantID, "error", err)
		return
	}
	slots := make(chan struct{}, warnReads)
	var wg sync.WaitGroup
	for _, c := range candidates {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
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
	wg.Wait()
}

// check reads the customer's figure and moves their mark: it sends the
// warning when the figure is under the level and the customer can be warned,
// and clears the mark when the figure is back at or above it. A panic is its
// error: a goroutine's panic would stop the server.
func (w *Warner) check(ctx context.Context, l Level, c Candidate, since time.Time) (err error) {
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
	for range maxReads {
		if errors.Is(err, errs.ErrNotFound) || err == nil && (m.Archived || m.Subscriptions == "") {
			return domain.CreditLiveCurrency{}, false, nil
		}
		if err != nil {
			return domain.CreditLiveCurrency{}, false, fmt.Errorf("read marks: %w", err)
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
	return domain.CreditLiveCurrency{}, false, errors.New("the customer changed under every read")
}
