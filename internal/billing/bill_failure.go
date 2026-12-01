package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/subscription"
)

// This file saves failed subscription billing attempts (ADR-119). A failure
// that counts (billClassCounted) is saved on the subscription row, and the
// next attempt waits the time in billRetryWaits. After domain.MaxBillingAttempts the subscription is
// parked: no run attempts it until an operator retries it or its due work
// changes.
//
// The saved failure is keyed to the due instant it failed on
// (domain.DueInstant). Nothing here clears it after a successful bill: the
// period advance moves the due instant, and that voids the record in the
// same statement.

// Failure classes. Only billClassCounted is saved.
const (
	// billClassInterrupted: the run's own ctx is done (shutdown, a lost
	// lease, a request timeout). Nothing is known about the
	// subscription.
	billClassInterrupted = "interrupted"
	// billClassTransient: the connection or the transaction was taken away
	// (postgres.IsTransient). The subscription's data cannot cause that.
	billClassTransient = "transient"
	// billClassCounted: everything else, including every timeout while the
	// run's ctx is alive. A timeout is the only way a subscription whose own
	// query is too slow ever shows up, so it counts.
	billClassCounted = "counted"
)

// classifyBillFailure returns the failure class of a failed billing attempt's
// error. It reads only the run's ctx and typed driver errors, never message
// text, and knows nothing about the subscription.
//
// It tests the run's ctx, not the error chain:
//   - a cancel can arrive as a driver error with no context.Canceled in it;
//   - an inner deadline (the tenant store's 5s query timeout) under a live run
//     ctx is a timeout, and a timeout counts.
func classifyBillFailure(ctx context.Context, err error) string {
	if ctx.Err() != nil {
		return billClassInterrupted
	}
	if postgres.IsTransient(err) {
		return billClassTransient
	}
	return billClassCounted
}

// billRetryWaits is the wait after each counted failure (billClassCounted)
// before the next attempt. It is separate from the tax retry waits, so tuning
// tax retries never changes when billing parks a subscription (stops
// attempting it). No jitter: the one billing leader bills due subscriptions
// one at a time, so retries that come due together still run one by one. A
// subscription parks 3d 17h 15m after its first failure at the earliest (the
// sum of the waits).
var billRetryWaits = [...]time.Duration{
	15 * time.Minute,
	time.Hour,
	4 * time.Hour,
	12 * time.Hour,
	24 * time.Hour,
	24 * time.Hour,
	24 * time.Hour,
}

// billRetryWait returns the wait after the n-th counted failure (n starts at
// 1). ok is false when there is no further attempt: the subscription parks.
// That is the case at domain.MaxBillingAttempts and for any n past the table,
// so a count above the bound can never un-park.
func billRetryWait(n int) (wait time.Duration, ok bool) {
	if n < 1 {
		n = 1
	}
	if n >= domain.MaxBillingAttempts || n > len(billRetryWaits) {
		return 0, false
	}
	return billRetryWaits[n-1], true
}

// billRefusal is a billing error that carries a sentence an operator can act
// on: a cause that fails every attempt until it is fixed (a setting, a
// subscription with no billing period), or errStillDue
// (no progress, which a race can also cause once). The sentence is saved as
// the last error. Error() and Unwrap() pass through to the wrapped error, so logs,
// tests and callers that match on the cause see the wrapped error.
//
// It does not implement errs.SafeMessageError on purpose. The helpers that
// return it are shared with request paths (create, cancel), and the
// HTTP responder turns any SafeMessageError into a 502 provider error.
type billRefusal struct {
	msg string
	err error
}

func (r *billRefusal) Error() string { return r.err.Error() }
func (r *billRefusal) Unwrap() error { return r.err }

// refuse tags err with the sentence to save if it fails a billing attempt.
func refuse(msg string, err error) error { return &billRefusal{msg: msg, err: err} }

const (
	refusalNoPeriod    = "This subscription has no billing period, so it cannot be billed."
	refusalNetTerms    = "The net payment terms in settings are negative. Set them to zero or more, then retry billing."
	refusalTimezone    = "The billing timezone in settings cannot be loaded. Set a valid timezone, then retry billing."
	refusalTaxProvider = "The tax provider in settings cannot be used. Choose a tax provider that is configured, then retry billing."
	refusalOutOfTime   = "Billing this period ran out of its 5 minutes, usually while another database session held a lock it needs. Hardcount tries again. If it keeps failing, look for long transactions on the database, then retry billing."
	refusalNoProgress  = "Billing didn't finish, and the subscription is still due. Retry billing, or wait for the next automatic try."
)

// errBillingGated is returned by billSubscription when its check of the
// freshly read row declined the attempt: the row carries a failure another run
// saved, and its wait has not passed (or it is parked: no attempts left). Nothing was
// attempted, so it is not a failure: attemptSub does not record or log it,
// drainDue leaves the sub out of the rest of the run without reporting it,
// and BillDueNow treats it as a clean return.
var errBillingGated = errors.New("billing attempt declined: a saved billing failure is waiting or parked")

// errBillPanic is the cause recorded when a billing attempt panics. The panic
// value and stack go to the log only.
var errBillPanic = errors.New("billing attempt panicked")

// maxBillingErrorRunes caps the saved error text.
const maxBillingErrorRunes = 500

// billFailureText builds the error text saved on the subscription. It is an
// allowlist: a curated sentence (a billRefusal, or an error type that opted
// into errs.SafeMessageError) is saved as written; everything else becomes a
// generic line that names the subscription id, and the full chain stays in the
// ERROR log under that id. This text is returned on every subscription read,
// so raw error text (constraint names, provider internals) must not reach it.
//
// The result is valid UTF-8 with no NUL byte and at most 500 runes, so the
// write can never fail on its own payload.
func billFailureText(subID string, cause error) string {
	var text string
	var refusal *billRefusal
	var safe errs.SafeMessageError
	switch {
	case errors.As(cause, &refusal):
		text = refusal.msg
	case errors.As(cause, &safe):
		text = safe.OperatorSafeMessage()
	default:
		text = "An internal error occurred. Reference: " + subID
	}
	text = strings.ReplaceAll(strings.ToValidUTF8(text, ""), "\x00", "")
	if utf8.RuneCountInString(text) > maxBillingErrorRunes {
		text = string([]rune(text)[:maxBillingErrorRunes])
	}
	return text
}

// billFailureOutcome is what recordBillFailure did, for the log line.
type billFailureOutcome struct {
	class    string
	recorded bool
	// notRecorded says why a counted failure was not saved:
	// "no_due_instant", "moved_on" (the write matched no row: another writer
	// finished the work or counted this attempt) or "write_error". Empty when
	// recorded, and for an uncounted class, which is its own reason.
	notRecorded string
	attempt     int
	next        *time.Time
}

// billProgress is what billSubscription publishes to attemptSub while it
// runs, so both survive an error return and a panic.
type billProgress struct {
	// seen is the row read at the top of billSubscription's latest loop pass:
	// the row the failing step planned from. Until the first read it is the
	// row attemptSub was given: a row from the run's page, or the row BillDue
	// read.
	seen domain.Subscription
	// invoiced is how many invoices the call has generated so far.
	invoiced int
}

// recordBillFailure saves one failed billing attempt on the subscription the
// attempt planned from (seen), when the failure counts.
//
// Nothing is written for an interrupted run, or for a transient database
// error. Those subscriptions stay due and are attempted on the next run.
//
// The failed billing transaction has already rolled back, so this is its own
// transaction, a run.Record. If the write errors or matches no row, it is
// logged and nothing else happens: no retry. The subscription keeps its
// previous record and stays due, so the next run attempts it and
// records then. The attempt count is then one low: that can delay parking
// (no more attempts after domain.MaxBillingAttempts), never park a
// subscription early.
func (e *Engine) recordBillFailure(ctx context.Context, seen domain.Subscription, cause error) billFailureOutcome {
	out := billFailureOutcome{class: classifyBillFailure(ctx, cause)}
	if out.class != billClassCounted {
		return out
	}
	due := domain.DueInstant(seen)
	if due == nil {
		out.notRecorded = "no_due_instant"
		return out
	}
	observed := 0
	if seen.BillingFailure != nil {
		observed = seen.BillingFailure.Attempts
	}
	out.attempt = observed + 1
	// Take now from the app clock, not the database's now(): the due scans
	// compare next_attempt_at with the run's e.clock.Now(ctx).
	now := e.clock.Now(ctx)
	if wait, ok := billRetryWait(out.attempt); ok {
		next := now.Add(wait)
		out.next = &next
	}
	recordCtx, cancel := run.Record(ctx)
	defer cancel()
	recorded, err := e.subs.RecordBillingFailure(recordCtx, seen.TenantID, seen.ID, subscription.BillingFailureWrite{
		DueSeen:          *due,
		ObservedAttempts: observed,
		Attempts:         out.attempt,
		FailedAt:         now,
		NextAttemptAt:    out.next,
		LastError:        billFailureText(seen.ID, cause),
	})
	switch {
	case err != nil:
		out.notRecorded = "write_error"
		slog.Error("billing failure not recorded",
			"subscription_id", seen.ID, "tenant_id", seen.TenantID, "error", err, "billing_error", cause)
	case !recorded:
		// Another writer finished this work or already counted this attempt.
		out.notRecorded = "moved_on"
		slog.Debug("billing failure not recorded: the subscription moved on",
			"subscription_id", seen.ID, "tenant_id", seen.TenantID, "attempt", out.attempt)
	default:
		out.recorded = true
		if out.next == nil {
			slog.Error("subscription billing parked",
				"subscription_id", seen.ID, "tenant_id", seen.TenantID, "attempts", out.attempt)
		}
	}
	return out
}

// reportBillFailure records a failed attempt and writes its "bill subscription
// failed" ERROR line, the message the runbook greps for. Other lines may
// accompany it (a panic's stack, a failed failure write, the "subscription
// billing parked" line).
//
// The line carries class, and recorded. When a counted failure was not saved,
// not_recorded_reason says why, so class=counted recorded=false is never
// ambiguous.
func (e *Engine) reportBillFailure(ctx context.Context, seen domain.Subscription, invoicesBefore int, cause error, logArgs ...any) {
	out := e.recordBillFailure(ctx, seen, cause)
	args := []any{
		"subscription_id", seen.ID, "tenant_id", seen.TenantID,
		"invoices_before_error", invoicesBefore, "error", cause,
		"class", out.class, "recorded", out.recorded,
	}
	if out.recorded {
		args = append(args, "attempt", out.attempt)
		if out.next != nil {
			args = append(args, "next_attempt_at", *out.next)
		}
	} else if out.notRecorded != "" {
		args = append(args, "not_recorded_reason", out.notRecorded)
	}
	slog.Error("bill subscription failed", append(args, logArgs...)...)
}

// attemptSub bills sub's due periods and, when the attempt fails, saves the
// failure against the row the failing step planned from. It is the one
// caller of billSubscription: the scheduler run and POST /v1/billing/run
// (drainDue), and BillDue, all come through it. Invoices written by other
// paths, such as the first invoice billed when a subscription is created or
// a cancel's final invoice, do not, and save no failure.
//
// billSubscription keeps billProgress current with the row it last read and
// the invoices it has generated, and both survive an error return and a
// panic. So a failure in the second of three overdue periods is recorded
// against the second period's due instant.
//
// A panic is recorded as a counted failure and then re-raised. The billing
// run (drainDue) catches it, bills the rest of the due subscriptions, and
// raises it again at the end, so the scheduler still reports it. The next
// tick skips this subscription until its wait ends, so one bad subscription
// does not replay the same panic at the head of every tick.
//
// Each period of the attempt has limit (billNextPeriod). It is classified on
// ctx, the run's, so a period that used up its limit is a timeout and counts.
//
// grace is the invoice grace the caller's run honours (see billSubscription).
func (e *Engine) attemptSub(ctx context.Context, sub domain.Subscription, grace, limit time.Duration, logArgs ...any) (n int, err error) {
	progress := billProgress{seen: sub}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("bill subscription panicked",
				append([]any{"subscription_id", sub.ID, "tenant_id", sub.TenantID, "panic", fmt.Sprint(r), "stack", string(debug.Stack())}, logArgs...)...)
			// Report progress.invoiced as the invoice count: n is not
			// assigned when billSubscription panics, and progress holds the
			// invoices this call already committed.
			e.reportBillFailure(ctx, progress.seen, progress.invoiced, errBillPanic, logArgs...)
			panic(r)
		}
	}()
	n, err = e.billSubscription(ctx, sub, grace, limit, &progress)
	if err != nil && !errors.Is(err, errBillingGated) {
		e.reportBillFailure(ctx, progress.seen, n, err, logArgs...)
	}
	return n, err
}

// BillDueNow bills one subscription now, for the operator's retry-billing
// action (subscription.Service.RetryBilling). It is the scheduler's own
// attempt: the same billSubscription, period CAS and failure write, so a
// retry that races the billing run still produces one invoice per period, and
// a retry that fails is saved like any other failed attempt.
//
// The caller has already cleared the failure record. If a billing run saved a
// new failure in between, billSubscription's check of the fresh row stops
// this attempt (errBillingGated).
//
// A clean attempt that leaves the subscription due is a failure here too. The
// billing run notices that case when the subscription comes back on a later
// page of the same run (drainDue); a retry has no later page, so it re-reads
// after its one attempt and saves errStillDue the same way. Without this a
// retry of a subscription that makes no progress would read as a success and
// the next run would only then find it failing again. A subscription that
// already carries a record is left alone: another run saved it, and counting
// here as well would count one attempt twice.
//
// Every error is logged before it is returned, so the caller may answer the
// operator without it: a failed attempt by attemptSub, the two reads here.
//
// No invoice grace (ADR-120): the operator is acting on this subscription
// now, so its ended period is closed now. It is BillDue with grace 0.
func (e *Engine) BillDueNow(ctx context.Context, tenantID, subscriptionID string) (int, error) {
	return e.BillDue(ctx, tenantID, subscriptionID, 0)
}

// BillDue is BillDueNow honouring an invoice grace: a due instant counts only
// once grace has passed after it (billSubscription). After a clean attempt,
// the subscription counts as a failure only if it is still due at now minus
// grace, so a period still inside its grace is not a failure.
//   - Grace 0 bills every ended period now. Retry-billing passes it, and so
//     does subscription.Service.closeEndedPeriods before an operator's write
//     to the subscription, such as an immediate cancel.
//   - Dunning's final cancel passes INVOICE_GRACE_PERIOD (ADR-120
//     amendment): a catch-up over several ended periods bills those past
//     their grace and leaves the newest.
func (e *Engine) BillDue(ctx context.Context, tenantID, subscriptionID string, grace time.Duration) (int, error) {
	logArgs := []any{"run", "operator_retry"}
	if grace > 0 {
		logArgs = []any{"run", "close_with_grace"}
	}
	sub, err := e.subs.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		// No row was read, so there is nothing to record a failure against.
		slog.Error("bill subscription failed", append([]any{
			"subscription_id", subscriptionID, "tenant_id", tenantID, "error", err, "recorded", false,
		}, logArgs...)...)
		return 0, fmt.Errorf("read subscription %s: %w", subscriptionID, err)
	}
	n, err := e.attemptSub(ctx, sub, grace, rowBudget, logArgs...)
	if errors.Is(err, errBillingGated) {
		// A billing run saved a failure between the caller's clear and this
		// attempt. The response shows that record.
		return n, nil
	}
	if err != nil {
		return n, err
	}
	fresh, err := e.subs.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		slog.Error("bill subscription: re-read after a clean attempt failed", append([]any{
			"subscription_id", subscriptionID, "tenant_id", tenantID, "error", err,
		}, logArgs...)...)
		return n, fmt.Errorf("re-read subscription %s: %w", subscriptionID, err)
	}
	if fresh.BillingFailure == nil && domain.BillingDueAt(fresh, e.clock.Now(ctx).Add(-grace)) {
		e.reportBillFailure(ctx, fresh, n, errStillDue, logArgs...)
		return n, errStillDue
	}
	return n, nil
}
