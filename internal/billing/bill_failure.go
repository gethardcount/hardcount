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

// This file saves why a subscription's last billing attempt failed (ADR-119).
// A failure that counts (billClassCounted) is saved on the subscription row,
// for the operator to read. It stops nothing: the next billing run tries the
// subscription again.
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

// billRefusalError is a billing error that carries a sentence an operator can act
// on: a cause that fails every attempt until it is fixed (a setting, a
// subscription with no billing period), or errStillDue (no progress, which a
// race can also cause once). The sentence is saved as the last error. Error()
// and Unwrap() pass through to the wrapped error, so logs, tests and callers
// that match on the cause see it.
//
// It does not implement errs.SafeMessageError on purpose. The helpers that
// return it are shared with request paths (a plan's end or move), and the
// HTTP responder turns a SafeMessageError into a 502 provider error.
type billRefusalError struct {
	msg string
	err error
}

func (r *billRefusalError) Error() string { return r.err.Error() }
func (r *billRefusalError) Unwrap() error { return r.err }

// refuse tags err with the sentence to save if it fails a billing attempt.
func refuse(msg string, err error) error { return &billRefusalError{msg: msg, err: err} }

const (
	refusalNoPeriod   = "This subscription has no billing period, so it cannot be billed."
	refusalNetTerms   = "The net payment terms in settings are negative. Set them to zero or more."
	refusalTimezone   = "The billing timezone in settings cannot be loaded. Set a valid timezone."
	refusalOutOfTime  = "Billing this period ran out of its 5 minutes, usually while another database session held a lock it needs. If it keeps failing, look for long transactions on the database."
	refusalNoProgress = "Billing didn't finish, and the subscription is still due."
)

// errBillPanic is the cause recorded when a billing attempt panics. The panic
// value and stack go to the log only.
var errBillPanic = errors.New("billing attempt panicked")

// maxBillingErrorRunes caps the saved error text.
const maxBillingErrorRunes = 500

// billFailureText builds the error text saved on the subscription. It is an
// allowlist: a curated sentence (a billRefusalError, or an error type that opted
// into errs.SafeMessageError) is saved as written; everything else becomes a
// generic line that names the subscription id, and the full chain stays in the
// ERROR log under that id. This text is returned on every subscription read,
// so raw error text (constraint names, provider internals) must not reach it.
//
// The result is valid UTF-8 with no NUL byte and at most 500 runes, so the
// write can never fail on its own payload.
func billFailureText(subscriptionID string, cause error) string {
	var text string
	var refusal *billRefusalError
	var safe errs.SafeMessageError
	switch {
	case errors.As(cause, &refusal):
		text = refusal.msg
	case errors.As(cause, &safe):
		text = safe.OperatorSafeMessage()
	default:
		text = "An internal error occurred. Reference: " + subscriptionID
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
	// finished the work) or "write_error". Empty when recorded, and for an
	// uncounted class, which is its own reason.
	notRecorded string
}

// billProgress is what billSubscription publishes to attemptSub while it
// runs, so both survive an error return and a panic.
type billProgress struct {
	// seen is the row read at the top of billSubscription's latest loop pass:
	// the row the failing step worked from. Until the first read it is the
	// row attemptSub was given: a row from the run's page, or the row BillDueNow
	// read.
	seen domain.Subscription
	// invoiced is how many invoices the call has generated so far.
	invoiced int
}

// recordBillFailure saves one failed billing attempt on the subscription row
// the attempt worked from (seen), when the failure counts.
//
// Nothing is written for an interrupted run, or for a transient database
// error. Those subscriptions stay due and are attempted on the next run. An
// operator's run (POST /v1/billing/run) is interrupted when its request times
// out, so a subscription that waits on a lock until then has no record.
//
// The failed billing transaction has already rolled back, so this is its own
// transaction, a run.Record. If the write errors or matches no row, it is
// logged and nothing else happens: no retry. The subscription keeps its
// previous record and stays due, so the next run attempts it and
// records then.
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
	recordCtx, cancel := run.Record(ctx)
	defer cancel()
	recorded, err := e.subs.RecordBillingFailure(recordCtx, seen.TenantID, seen.ID, subscription.BillingFailureWrite{
		DueSeen:   *due,
		FailedAt:  e.clock.Now(ctx),
		LastError: billFailureText(seen.ID, cause),
	})
	switch {
	case err != nil:
		out.notRecorded = "write_error"
		slog.ErrorContext(ctx, "billing failure not recorded",
			"subscription_id", seen.ID, "tenant_id", seen.TenantID, "error", err, "billing_error", cause)
	case !recorded:
		// Another writer finished this work.
		out.notRecorded = "moved_on"
		slog.DebugContext(ctx, "billing failure not recorded: the subscription moved on",
			"subscription_id", seen.ID, "tenant_id", seen.TenantID)
	default:
		out.recorded = true
	}
	return out
}

// reportBillFailure records a failed attempt and writes its "bill subscription
// failed" ERROR line, the message the runbook greps for. Other lines may
// accompany it (a panic's stack, a failed failure write).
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
	if out.notRecorded != "" {
		args = append(args, "not_recorded_reason", out.notRecorded)
	}
	slog.ErrorContext(ctx, "bill subscription failed", append(args, logArgs...)...)
}

// attemptSub bills sub's due periods and, when the attempt fails, saves the
// failure against the row the failing step worked from. It is the one
// caller of billSubscription: the scheduler run and POST /v1/billing/run
// (drainDue), and BillDueNow, all come through it. Invoices written by other
// paths, such as a cancel's final invoice, do not, and save no failure.
//
// billSubscription keeps billProgress current with the row it last read and
// the invoices it has generated, and both survive an error return and a
// panic. So a failure in the second of three overdue periods is recorded
// against the second period's due instant.
//
// A panic is recorded as a counted failure and then re-raised. The billing
// run (drainDue) catches it, bills the rest of the due subscriptions, and
// raises it again at the end, so the scheduler still reports it. The next run
// tries the subscription again, and a bug that is still there panics again.
//
// Each period of the attempt has limit (billNextPeriod). It is classified on
// ctx, the run's, so a period that used up its limit is a timeout and counts.
//
// grace is the invoice grace the caller's run honours (see billSubscription).
func (e *Engine) attemptSub(ctx context.Context, sub domain.Subscription, grace, limit time.Duration, logArgs ...any) (n int, err error) {
	progress := billProgress{seen: sub}
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "bill subscription panicked",
				append([]any{"subscription_id", sub.ID, "tenant_id", sub.TenantID, "panic", fmt.Sprint(r), "stack", string(debug.Stack())}, logArgs...)...)
			// Report progress.invoiced as the invoice count: n is not
			// assigned when billSubscription panics, and progress holds the
			// invoices this call already committed.
			e.reportBillFailure(ctx, progress.seen, progress.invoiced, errBillPanic, logArgs...)
			panic(r)
		}
	}()
	n, err = e.billSubscription(ctx, sub, grace, limit, &progress)
	if err != nil {
		e.reportBillFailure(ctx, progress.seen, n, err, logArgs...)
	}
	return n, err
}

// BillDueNow bills one subscription's ended periods now, before a plan's end
// or move (subscription.Service.closeEndedPeriods). It is the scheduler's own
// attempt: the same billSubscription, period CAS and failure write. So a race
// with the billing run still makes one invoice per period, and a failure is
// saved for the operator to read.
//
// A clean attempt that leaves the subscription due is a failure here too
// (errStillDue). The billing run notices that case when the subscription comes
// back on a later page of the same run (drainDue); this has no later page, so
// it reads the row again after its one attempt.
//
// Every error is logged before it is returned: a failed attempt by
// attemptSub, the two reads here.
//
// No invoice grace (ADR-120): the operator is acting on this subscription
// now, so its ended period is closed now.
func (e *Engine) BillDueNow(ctx context.Context, tenantID, subscriptionID string) (int, error) {
	logArgs := []any{"run", "plan_change"}
	sub, err := e.subs.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		// No row was read, so there is nothing to record a failure against.
		slog.ErrorContext(ctx, "bill subscription failed", append([]any{
			"subscription_id", subscriptionID, "tenant_id", tenantID, "error", err, "recorded", false,
		}, logArgs...)...)
		return 0, fmt.Errorf("read subscription %s: %w", subscriptionID, err)
	}
	n, err := e.attemptSub(ctx, sub, 0, rowBudget, logArgs...)
	if err != nil {
		return n, err
	}
	fresh, err := e.subs.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		slog.ErrorContext(ctx, "bill subscription: re-read after a clean attempt failed", append([]any{
			"subscription_id", subscriptionID, "tenant_id", tenantID, "error", err,
		}, logArgs...)...)
		return n, fmt.Errorf("re-read subscription %s: %w", subscriptionID, err)
	}
	if domain.BillingDueAt(fresh, e.clock.Now(ctx)) {
		e.reportBillFailure(ctx, fresh, n, errStillDue, logArgs...)
		return n, errStillDue
	}
	return n, nil
}
