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

// This file saves why a subscription's last billing attempt failed, for the
// operator to read (ADR-119). It stops nothing: the next run tries the
// subscription again.
//
// The failure is saved with the time its period was due (domain.DueInstant).
// Nothing clears it after a bill that works: the period moves on, and a
// failure saved for an earlier one no longer counts.

// Failure classes. Only billClassCounted is saved.
const (
	// billClassInterrupted: the run itself ended, because the server stopped,
	// lost the billing job, or the request timed out. That says nothing about
	// the subscription.
	billClassInterrupted = "interrupted"
	// billClassTransient: the database connection or the transaction was lost
	// (postgres.IsTransient). The subscription's data cannot cause that.
	billClassTransient = "transient"
	// billClassCounted: everything else, a timeout during a live run included.
	// A timeout is the only sign of a subscription whose own query is too
	// slow.
	billClassCounted = "counted"
)

// classifyBillFailure returns the class of a failed attempt's error. ctx must
// be the run's, not the attempt's.
//
// It looks at ctx and not at err to see that the run ended, because err can
// mislead both ways. A canceled run may surface as a plain driver error. A
// query's own time limit looks like an ended run, but is a timeout, which
// counts.
func classifyBillFailure(ctx context.Context, err error) string {
	if ctx.Err() != nil {
		return billClassInterrupted
	}
	if postgres.IsTransient(err) {
		return billClassTransient
	}
	return billClassCounted
}

// billRefusalError is a billing error with a sentence for the operator, which
// is saved as the failure: a cause they must fix, such as a setting, or
// errStillDue. Its Error and Unwrap are those of the cause.
//
// Do not make it an errs.SafeMessageError. Requests such as ending a plan can
// return it too, and the API would answer 502, as for a provider's error.
type billRefusalError struct {
	msg string
	err error
}

func (r *billRefusalError) Error() string { return r.err.Error() }
func (r *billRefusalError) Unwrap() error { return r.err }

// refuse returns err with the sentence to save if it fails a billing attempt.
func refuse(msg string, err error) error { return &billRefusalError{msg: msg, err: err} }

const (
	refusalNoPeriod   = "This subscription has no billing period, so it cannot be billed."
	refusalNetTerms   = "The net payment terms in settings are negative. Set them to zero or more."
	refusalTimezone   = "The billing timezone in settings cannot be loaded. Set a valid timezone."
	refusalOutOfTime  = "Billing this period ran out of its 5 minutes, usually while another database session held a lock it needs. If it keeps failing, look for long transactions on the database."
	refusalNoProgress = "Billing didn't finish, and the subscription is still due."
)

// errBillPanic is the failure saved when an attempt panics. The panic itself
// goes to the log only.
var errBillPanic = errors.New("billing attempt panicked")

// maxBillingErrorRunes is the longest error text saved.
const maxBillingErrorRunes = 500

// billFailureText returns the text to save on the subscription, which every
// read of it shows. So it holds no raw error, which could name constraints or
// a provider's internals. An error written for people (billRefusalError,
// errs.SafeMessageError) is saved as it is. Any other gives a general line
// with the subscription's ID, which finds the full error in the log.
//
// The text is valid UTF-8, without NUL, and at most 500 characters, so saving
// it cannot fail because of its content.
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

// billFailureOutcome is what recordBillFailure did, for the log.
type billFailureOutcome struct {
	class    string
	recorded bool
	// notRecorded says why a failure that counts was not saved:
	// "no_due_instant", "moved_on" (another run finished the work) or
	// "write_error".
	notRecorded string
}

// billProgress is how far billSubscription has come. attemptSub reads it even
// after an error or a panic.
type billProgress struct {
	// seen is the subscription as last read, which is what the failing step
	// worked from. Until the first read it is the row attemptSub was given.
	seen domain.Subscription
	// invoiced is how many invoices it has written so far.
	invoiced int
}

// recordBillFailure saves a failed attempt on the subscription, if it counts.
// seen is the row the attempt worked from.
//
// An interrupted run or a lost connection saves nothing: the subscription
// stays due and the next run tries it. So does one that waits on a lock until
// an operator's request times out.
//
// It writes in a transaction of its own, because the attempt's was rolled
// back. If that fails too, it is only logged.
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
		// Another run finished the work.
		out.notRecorded = "moved_on"
		slog.DebugContext(ctx, "billing failure not recorded: the subscription moved on",
			"subscription_id", seen.ID, "tenant_id", seen.TenantID)
	default:
		out.recorded = true
	}
	return out
}

// reportBillFailure saves a failed attempt and logs "bill subscription
// failed", the text the runbook searches for. When a failure that counts was
// not saved, the line says why (not_recorded_reason).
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

// attemptSub bills sub's due periods and, if that fails, saves the failure on
// the subscription. Everything that bills due periods goes through it: the
// scheduled run, the operator's run and BillDueNow. The final invoice of a
// cancel does not.
//
// If the second of three periods fails, the failure is saved for the second:
// billProgress holds the row last read.
//
// A panic is saved as a failure and raised again. drainDue catches it, so the
// rest of the run goes on.
//
// limit is for each period. One that runs out of it is a timeout and counts,
// because the run itself is still alive. grace is the invoice grace
// (billSubscription).
func (e *Engine) attemptSub(ctx context.Context, sub domain.Subscription, grace, limit time.Duration, logArgs ...any) (n int, err error) {
	progress := billProgress{seen: sub}
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "bill subscription panicked",
				append([]any{"subscription_id", sub.ID, "tenant_id", sub.TenantID, "panic", fmt.Sprint(r), "stack", string(debug.Stack())}, logArgs...)...)
			// n is not set when billSubscription panics, so take the number of
			// invoices from progress.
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

// BillDueNow bills one subscription's ended periods now, before its plan is
// ended or moved. It is the same attempt the scheduled run makes, so the two
// at once still write one invoice for each period, and a failure is saved. It
// does not wait for the invoice grace, because an operator is acting now
// (ADR-120).
//
// If the subscription is still due after an attempt without an error, that is
// a failure too (errStillDue). So it reads the row again at the end.
//
// Every error is logged before it is returned.
func (e *Engine) BillDueNow(ctx context.Context, tenantID, subscriptionID string) (int, error) {
	logArgs := []any{"run", "plan_change"}
	sub, err := e.subs.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		// No row was read, so there is nothing to save the failure on.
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
