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

// The times and counts here are judgments.
const (
	// warnEvery is how often the credit_warning job runs, so a warning goes
	// out about a minute after the figure falls.
	warnEvery = time.Minute
	// warnLookBack is how much further back each run searches than the last
	// run's start. A row can appear minutes after its date, such as a
	// gateway's batch of usage or a long transaction. A row dated further
	// back is missed, and the customer is read at their next usage or ledger
	// entry.
	warnLookBack = 5 * time.Minute
	// warnMostBack limits the search when this process has not run the job
	// for a while, or ever. With warnLookBack, a run searches 65 minutes back
	// at most.
	warnMostBack = time.Hour
	// warnReads is how many figures a run reads at once, beside the gate's
	// own maxFigures. It leaves connections for requests.
	warnReads = 5
	// warnCheckLimit ends one customer's check, so a stuck one does not hold
	// a slot for good.
	warnCheckLimit = time.Minute
)

// BalanceLowData builds the data of a credit.balance_low event on tx. It
// finds the reason in the ledger and in the usage after since.
// *credit.PostgresStore implements it.
type BalanceLowData interface {
	BalanceLowDataTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, currency string, since time.Time, extra map[string]any) (map[string]any, error)
}

// Enqueuer queues an outbound webhook event in the caller's transaction.
// *webhook.OutboxStore implements it.
type Enqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// Warner sends the credit.balance_low event when what is left of a customer's
// credit, less usage not yet invoiced, falls below the account's warning
// level. It sends one event per fall, and can send again once the figure is
// back at the level or above.
//
// It runs once a minute on one server, as the credit_warning job. Each run
// reads only customers with new usage, a new ledger entry or expired credit.
// A figure that moves for another reason, such as a voided invoice or a price
// change, is read at the customer's next usage or ledger entry.
type Warner struct {
	store    *PostgresStore
	marks    MarksReader
	figures  Figures
	balances BalanceLowData
	outbox   Enqueuer

	// searched is when each mode's last whole run in this process started.
	searched map[bool]time.Time
}

// NewWarner returns a Warner. Call Start to run it.
func NewWarner(store *PostgresStore, figures Figures, balances BalanceLowData, outbox Enqueuer) *Warner {
	return &Warner{store: store, marks: store, figures: figures, balances: balances, outbox: outbox, searched: map[bool]time.Time{}}
}

// Start runs the job under gate's leases until ctx ends.
func (w *Warner) Start(ctx context.Context, gate leader.Gate) {
	scheduler.Run(ctx, leader.RoleCreditWarning, warnEvery, gate, w.Run, nil)
}

// Run runs the job once, for live mode and then test mode. ctx must carry the
// job's lease token, as it does under Start: Warn and Rearm check it.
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

// runMode checks the candidates of every account in one mode, warnReads at a
// time over all accounts.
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

// runAccount starts a check of each of the account's candidates as a slot
// comes free. It does not wait for them: wg does.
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

// check reads the customer's figure, then warns them if it fell below the
// level, or clears the warning if it is back at the level or above. It uses
// one instant for the figure and for the reason it gives.
//
// A panic becomes its error: a panic in a goroutine would stop the server.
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

// steadyFigure reads the customer's figure, and reads it again if their
// ledger, subscriptions or invoices changed meanwhile (Marks). A period that
// closes during the read can make the figure too high. That would clear the
// warning, and the next run would send a second one for the same fall.
//
// It returns false when the customer has no figure: archived, gone, or no
// active subscription.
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
