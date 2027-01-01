package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
	"github.com/gethardcount/hardcount/internal/platform/walk"
	"github.com/gethardcount/hardcount/internal/subscription"
)

// SettingsReader reads the tenant's settings and takes invoice numbers.
// *tenant.SettingsStore implements it.
type SettingsReader interface {
	// NextInvoiceNumberTx takes the next invoice number on tx. Take it after
	// the checks on tx, as late as possible: the numbers of a tenant are
	// locked from here to the end of tx.
	NextInvoiceNumberTx(ctx context.Context, tx *sql.Tx, tenantID string) (string, error)
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// Engine bills subscriptions. It closes each period that has ended, prices its
// usage, writes the invoice and collects it. It also gives the figures that
// must agree with the invoice: previews, the live balance and customer usage.
type Engine struct {
	subs          SubscriptionReader
	usage         UsageAggregator
	pricing       PricingReader
	invoices      InvoiceWriter
	credits       CreditCollector
	settings      SettingsReader
	paymentSetups PaymentReadiness
	charger       InvoiceCharger
	profiles      BillingProfileReader
	// creditBalances and customerSubs are what LiveCreditBalance reads
	// (live_balance.go): the customer's credit, and their active subscription.
	creditBalances CreditBalanceReader
	customerSubs   ActiveSubscriptionReader
	taxProviders   TaxProviderResolver
	taxCalcStore   TaxCalculationStore
	clock          clock.Clock
	stripeReady    StripeReadiness
	invoiceEmailer InvoiceEmailer
	auditLogger    AuditLogger
	// invoiceGrace is INVOICE_GRACE_PERIOD (ADR-120): how long after a period
	// ends the billing runs wait before they close it. See SetInvoiceGrace.
	invoiceGrace time.Duration

	// coverageReader reads the time a subscription's plan bills usage
	// (ADR-101, intervals_reader.go).
	coverageReader CoverageReader
}

// AuditLogger writes audit rows. *audit.Logger implements it, and the server
// does not start without it.
type AuditLogger interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
	// LogInTx writes the row on tx, so it is saved with the change it records
	// or not at all (ADR-090). The tenant is the one tx was opened for, and
	// who acted comes from ctx.
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// SetAuditLogger sets what writes the audit rows: one for each invoice the
// engine writes, and one for each billing run an operator starts.
func (e *Engine) SetAuditLogger(a AuditLogger) {
	e.auditLogger = a
}

// finalizeAuditEntry is the audit row of an invoice the engine wrote. Such an
// invoice is finalized from the start, so it never passes through
// invoice.Service.Finalize, which writes this row for the others.
//
// born_finalized tells the two apart. The activity line reads it to say why
// the invoice exists (ADR-128).
func finalizeAuditEntry(inv domain.Invoice) audit.Entry {
	return audit.Entry{
		Action:        domain.AuditActionFinalize,
		ResourceType:  "invoice",
		ResourceID:    inv.ID,
		ResourceLabel: inv.InvoiceNumber,
		Metadata: map[string]any{
			"invoice_number":     inv.InvoiceNumber,
			"customer_id":        inv.CustomerID,
			"total_amount_cents": inv.TotalAmountCents,
			"currency":           inv.Currency,
			"triggered_by":       string(inv.BillingReason),
			"born_finalized":     true,
		},
	}
}

// emitFinalizeAuditTx writes an invoice's audit row on tx, the transaction
// that writes the invoice. Written after the commit, it could fail and leave
// an invoice with no record of what made it (ADR-090).
func (e *Engine) emitFinalizeAuditTx(ctx context.Context, tx *sql.Tx, inv domain.Invoice) error {
	return e.auditLogger.LogInTx(ctx, tx, finalizeAuditEntry(inv))
}

// StripeReadiness reports whether a tenant has Stripe connected for a mode.
// Without it no card can be charged, and the customer is emailed the invoice
// (collectInMoney). A failed read is an error, never "not connected".
// *payment.StripeClients implements it. Required.
type StripeReadiness interface {
	HasFor(ctx context.Context, tenantID string, livemode bool) (bool, error)
}

// InvoiceEmailer emails the customer an invoice, as the operator's "Email
// invoice" does: the PDF and a link to its page, to their address and CC list.
// *invoice.Emailer implements it. Required.
//
// It returns NotifySent, or NotifySkippedNoEmail when the customer has no
// address. An error also means nothing was sent: there is no SMTP server, or
// the invoice cannot be emailed.
type InvoiceEmailer interface {
	EmailInvoice(ctx context.Context, tenantID, invoiceID string) (domain.NotifyOutcome, error)
}

// CreditCollector pays a usage invoice from its customer's credit as of asOf,
// and marks it paid at asOf when nothing is left due. It returns the invoice
// as it then is. An error may mean that marking it paid was refused.
// *invoice.Service implements it.
type CreditCollector interface {
	CollectFromCredit(ctx context.Context, tenantID, id string, asOf time.Time) (domain.Invoice, error)
}

// BillingProfileReader reads customer billing profiles: invoiceCurrency takes
// their currency, and applyTax their address, tax ids and tax status.
type BillingProfileReader interface {
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
}

// PaymentReadiness returns what a charge needs: the customer's Stripe ID and
// the ID of their default card. With no card to charge, the second is "" and
// there is no error. That card is the one charged; Stripe never picks one.
type PaymentReadiness interface {
	ResolveForCharge(ctx context.Context, tenantID, customerID string) (stripeCustomerID string, stripePaymentMethodID string, err error)
}

// InvoiceCharger charges a finalized invoice to a card at Stripe.
//
// hold is the charge hold the caller took with ClaimAutoCollect (ADR-127). The
// charge checks it again just before it sends anything, and sends nothing
// without it.
//
// A charge creates the payment, saves it on the invoice, and only then
// confirms it (ADR-137). That order is why a hold that has ended may be taken
// by another run. A provider that charges in one call, or whose charge cannot
// be canceled, would need another rule.
type InvoiceCharger interface {
	ChargeInvoice(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, stripeCustomerID, stripePaymentMethodID string) (domain.Invoice, error)
}

// SubscriptionReader reads subscription and plan data for billing.
type SubscriptionReader interface {
	// GetDueBilling returns up to limit active subscriptions whose period
	// ended by dueBy, of every tenant in ctx's mode, for the scheduled run.
	// exclude is the IDs this run already tried. dueBy is the run's start less
	// INVOICE_GRACE_PERIOD (ADR-120).
	GetDueBilling(ctx context.Context, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error)
	// GetDueBillingForTenant is GetDueBilling for one tenant, for the run an
	// operator starts. Row-level security keeps every other tenant's
	// subscriptions out.
	GetDueBillingForTenant(ctx context.Context, tenantID string, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error)
	Get(ctx context.Context, tenantID, id string) (domain.Subscription, error)
	// RecordBillingFailure saves a failed billing attempt on the subscription
	// (ADR-119). False means nothing was written, because its period has moved
	// on. That is normal.
	RecordBillingFailure(ctx context.Context, tenantID, id string, f subscription.BillingFailureWrite) (bool, error)
	// WithTenantTx runs fn in one transaction of the tenant and commits when
	// it returns nil. A period is closed in it (commitPeriodClose).
	WithTenantTx(ctx context.Context, tenantID string, fn func(tx *sql.Tx) error) error
	// ClosePeriodTx moves the subscription to its next period, while its row
	// still matches expected. Otherwise it returns subscription.ErrPeriodMoved
	// and writes nothing.
	ClosePeriodTx(ctx context.Context, tx *sql.Tx, id string, expected subscription.PeriodSnapshot, periodStart, periodEnd time.Time) error
}

// UsageAggregator adds up a customer's usage of one meter over [from, to), one
// quantity for each price. An event goes to the first claim whose labels it
// has, so pass the claims in claim order, most labels first (ADR-130). Events
// no price takes are added up apart.
//
// Quantities are decimals, so fractions of a unit such as GPU-hours are exact.
type UsageAggregator interface {
	AggregateClaims(ctx context.Context, tenantID, customerID, meterID string, claims []domain.UsageClaim, from, to time.Time) ([]domain.ClaimedUsage, error)
}

// PricingReader reads plans, meters and plan prices.
type PricingReader interface {
	GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error)
	GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error)
	// PlanPricesFrom returns the plan's prices at pin, and each from_now
	// version that takes effect after pin and before until, all from one
	// snapshot. pin is the instant a plan's prices are read at for a period.
	//
	// Everything that prices usage reads prices here (ADR-130). So the
	// invoice, the previews and the live balance agree, and a price edited
	// during a close cannot mix two versions in one invoice.
	PlanPricesFrom(ctx context.Context, tenantID, planID string, pin, until time.Time) (domain.PricesFromPin, error)
	// LatestFromNow returns when the plan's latest from_now version before
	// until takes effect, or the zero time. LatestFromNowTx does so on tx,
	// after it waits for a price change in progress (proveFromNowTx).
	LatestFromNow(ctx context.Context, tenantID, planID string, until time.Time) (time.Time, error)
	LatestFromNowTx(ctx context.Context, tx *sql.Tx, planID string, until time.Time) (time.Time, error)
}

// InvoiceWriter writes invoices, and takes and frees the hold to collect one.
type InvoiceWriter interface {
	// CreateWithLineItemsTx inserts an invoice and its lines on tx. Write its
	// audit row on tx right after (emitFinalizeAuditTx).
	CreateWithLineItemsTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem) (domain.Invoice, error)
	Get(ctx context.Context, tenantID, id string) (domain.Invoice, error)
	// SetInvoiceEmailedAt records that the customer was emailed the invoice,
	// so it is sent once and not on every run.
	SetInvoiceEmailedAt(ctx context.Context, tenantID, invoiceID string, at time.Time) error
	// ClaimAutoCollect takes the invoice's charge hold, so only one run at a
	// time collects it (ADR-127). Its UPDATE checks again that the invoice may
	// be collected. A hold that has ended is taken over.
	//
	// A zero ChargeHold means do not collect: another run has the invoice, or
	// its state changed.
	ClaimAutoCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error)
	// ReleaseChargeHold frees the hold this run took, when it sent no charge.
	// The next run can then take the invoice at once.
	ReleaseChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold) error
	// ChargeClaimStateOf says whether ClaimAutoCollect would take the invoice
	// now and, if not, why not. It only explains (notCollectedFor): nothing
	// may decide on it.
	ChargeClaimStateOf(ctx context.Context, tenantID, id string) (domain.ChargeClaimState, error)
	ListAutoChargePending(ctx context.Context, after walk.Key, limit int) ([]domain.Invoice, error)
	// SetTaxTransaction saves the ID and the lines of the tax transaction
	// Stripe made for the invoice (CommitTax). A later credit note or void
	// needs them to reverse the tax. lines is nil when they could not be read.
	SetTaxTransaction(ctx context.Context, tenantID, id, taxTransactionID string, lines []domain.TaxTransactionLine) error
}

func NewEngine(subs SubscriptionReader, usage UsageAggregator, pricing PricingReader, invoices InvoiceWriter, credits CreditCollector, settings SettingsReader, paymentSetups PaymentReadiness, charger InvoiceCharger, clk clock.Clock, profiles ...BillingProfileReader) *Engine {
	if clk == nil {
		clk = clock.Real()
	}
	e := &Engine{subs: subs, usage: usage, pricing: pricing, invoices: invoices, credits: credits, settings: settings, paymentSetups: paymentSetups, charger: charger, clock: clk}
	if len(profiles) > 0 {
		e.profiles = profiles[0]
	}
	return e
}

// rowBudget is the time one row of a billing run may take, with everything it
// starts: closing one period and collecting its invoice, or collecting one
// queued invoice. The run then goes on with the next row.
const rowBudget = 5 * time.Minute

// chargeLimit is the time one card charge may take, and settleRoom the time to
// save its result. No charge is sent unless the run has time for both, one
// after the other.
const (
	chargeLimit = 30 * time.Second
	settleRoom  = 30 * time.Second
)

// errRunEnding is why a run with too little time left did not charge.
var errRunEnding = errors.New("the run is near its end")

// SetStripeReadiness sets the check that Stripe is connected.
func (e *Engine) SetStripeReadiness(r StripeReadiness) {
	e.stripeReady = r
}

// SetInvoiceEmailer sets what emails an invoice that no card pays.
func (e *Engine) SetInvoiceEmailer(m InvoiceEmailer) {
	e.invoiceEmailer = m
}

// SetInvoiceGrace sets INVOICE_GRACE_PERIOD: how long after a period ends the
// billing runs wait before they close it (ADR-120). Usage arrives some time
// after it happened, and what arrives within this time is still on the
// invoice. With 0, a period is closed as soon as it has ended.
//
// Ending or moving a plan does not wait, because an operator is acting on that
// customer now.
func (e *Engine) SetInvoiceGrace(d time.Duration) {
	e.invoiceGrace = d
}

// usageInterval is one [start, end) range of a meter's usage: a window, or
// a part of one (rater.readParts).
type usageInterval struct {
	start, end time.Time
}

// errPeriodMoved means billOnePeriod wrote nothing, because what it read had
// changed: a cancel or another close moved the period, or a from_now price
// change was saved (ADR-115). billSubscription reads the subscription again
// and tries once more.
var errPeriodMoved = errors.New("billing: period moved under this close — nothing written")

// commitPeriodClose closes one period in one transaction (ADR-115). It is the
// only function that closes a period. In this order, it:
//
//  1. moves the subscription to its next period, if it still matches expected
//     (ClosePeriodTx). Of two closes at once, the second fails here, before
//     it writes an invoice;
//  2. checks that the plan's prices are still the ones the bill used
//     (proveFromNowTx). fromNow was read before pricing;
//  3. writes the invoice (writeUsageInvoiceTx), or none when lines is nil.
//
// Any error means nothing was written. ErrPeriodMoved is returned as
// errPeriodMoved. Collect the invoice after this returns, because no network
// call may run inside.
func (e *Engine) commitPeriodClose(ctx context.Context, sub domain.Subscription, expected subscription.PeriodSnapshot,
	periodStart, periodEnd, nextStart, nextEnd time.Time, fromNow fromNowRead,
	inv domain.Invoice, lines []domain.InvoiceLineItem) (domain.Invoice, error) {
	var out domain.Invoice
	err := e.subs.WithTenantTx(ctx, sub.TenantID, func(tx *sql.Tx) error {
		if err := e.subs.ClosePeriodTx(ctx, tx, sub.ID, expected, nextStart, nextEnd); err != nil {
			return err
		}
		if err := e.proveFromNowTx(ctx, tx, sub, fromNow); err != nil {
			return err
		}

		if lines == nil {
			return nil
		}
		created, err := e.writeUsageInvoiceTx(ctx, tx, sub, inv, lines)
		if err != nil {
			return err
		}
		out = created
		return nil
	})
	if errors.Is(err, subscription.ErrPeriodMoved) {
		slog.InfoContext(ctx, "billing period or plan prices moved under this close — nothing written; re-reading",
			"subscription_id", sub.ID, "tenant_id", sub.TenantID,
			"period_start", periodStart, "period_end", periodEnd)
		return domain.Invoice{}, errPeriodMoved
	}
	return out, err
}

// writeUsageInvoiceTx writes a usage invoice on tx: its number, then the
// invoice with its lines and its invoice.finalized event, then its audit row.
// They are saved together or not at all, so a rollback leaves no gap in the
// numbers (ADR-090).
//
// Call it after every check on tx. An error must roll tx back.
func (e *Engine) writeUsageInvoiceTx(ctx context.Context, tx *sql.Tx, sub domain.Subscription, row domain.Invoice,
	lines []domain.InvoiceLineItem) (domain.Invoice, error) {
	num, err := e.settings.NextInvoiceNumberTx(ctx, tx, sub.TenantID)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("allocate invoice number: %w", err)
	}
	row.InvoiceNumber = num
	created, err := e.invoices.CreateWithLineItemsTx(ctx, tx, sub.TenantID, row, lines)
	if err != nil {
		return domain.Invoice{}, err
	}
	if err := e.emitFinalizeAuditTx(ctx, tx, created); err != nil {
		return domain.Invoice{}, fmt.Errorf("finalize audit: %w", err)
	}
	return created, nil
}

// usageInvoiceRow returns a usage invoice without its number: finalized,
// without tax, owing its subtotal. [start, end) is its billing period. It is
// due netDays after issuedAt, counted in loc. created_at is issuedAt too, so
// the activity timeline shows one time.
func usageInvoiceRow(sub domain.Subscription, reason domain.InvoiceBillingReason, start, end, issuedAt time.Time,
	loc *time.Location, netDays int, currency string, subtotal int64) domain.Invoice {
	due := domain.AddDaysIn(issuedAt, netDays, loc)
	return domain.Invoice{
		TenantID:           sub.TenantID,
		CustomerID:         sub.CustomerID,
		SubscriptionID:     sub.ID,
		BillingTimezone:    loc.String(),
		Status:             domain.InvoiceFinalized,
		PaymentStatus:      domain.PaymentPending,
		Currency:           currency,
		SubtotalCents:      subtotal,
		TotalAmountCents:   subtotal,
		AmountDueCents:     subtotal,
		BillingPeriodStart: start,
		BillingPeriodEnd:   end,
		IssuedAt:           &issuedAt,
		DueAt:              &due,
		CreatedAt:          issuedAt,
		NetPaymentTermDays: netDays,
		BillingReason:      reason,
	}
}

// fromNowRead is the plan's latest from_now price change before until, the end
// of the bill, as read before pricing. at is the zero time when there is none.
type fromNowRead struct{ at, until time.Time }

// readFromNow reads the plan's latest from_now change before until. Call it
// before reading any price. A change it does not see is then saved later, and
// proveFromNowTx finds it.
func (e *Engine) readFromNow(ctx context.Context, sub domain.Subscription, until time.Time) (fromNowRead, error) {
	at, err := e.pricing.LatestFromNow(ctx, sub.TenantID, sub.PlanID, until)
	return fromNowRead{at: at, until: until}, err
}

// proveFromNowTx returns subscription.ErrPeriodMoved when the plan has a
// from_now price change, before the bill's end, that read did not see. Without
// it, a change saved while the bill was priced would leave the usage after it
// billed at the old price.
//
// It locks the plan's row FOR KEY SHARE, after the subscription's row. A price
// change locks the plan FOR UPDATE and no subscription, so the two cannot
// deadlock. A move locks its old plan here and its new one later, which is
// safe because nothing locks two plans FOR UPDATE.
func (e *Engine) proveFromNowTx(ctx context.Context, tx *sql.Tx, sub domain.Subscription, read fromNowRead) error {
	latest, err := e.pricing.LatestFromNowTx(ctx, tx, sub.PlanID, read.until)
	if err != nil {
		return err
	}
	if !latest.Equal(read.at) {
		return subscription.ErrPeriodMoved
	}
	return nil
}

// untaxedUsage marks a usage invoice's lines as carrying no tax: the credit
// that pays it was taxed when it was bought (ADR-078). No tax provider is
// asked. The PDF prints the reason (TaxReasonPaidFromCredit), except for a
// tenant that collects no tax.
//
// It also refuses amounts that do not fit (checkLineAmountsFit), as applyTax
// does for a taxed invoice.
func untaxedUsage(ts domain.TenantSettings, lineItems []domain.InvoiceLineItem) error {
	if err := checkLineAmountsFit(lineItems); err != nil {
		return err
	}
	reason := domain.TaxReasonPaidFromCredit
	if ts.TaxProvider == "none" || ts.TaxProvider == "" {
		reason = ""
	}
	for i := range lineItems {
		li := &lineItems[i]
		li.TaxRate, li.TaxAmountCents, li.TaxJurisdiction = 0, 0, ""
		li.TaxabilityReason = reason
		li.TotalAmountCents = li.AmountCents
	}
	return nil
}

// errStillDue is the failure of a subscription that was billed without an
// error but is still due. That happens when it changed twice while it was
// being billed (errPeriodMoved).
//
// A run bills no subscription twice, so it saves this as a failure (ADR-119).
// The next run tries again.
var errStillDue = refuse(refusalNoProgress, errors.New("still due after a clean billing attempt: the subscription changed concurrently or made no progress"))

// dueFetch returns up to limit subscriptions that are due, oldest first,
// without those in exclude.
type dueFetch func(ctx context.Context, exclude []string, limit int) ([]domain.Subscription, error)

// drainDue bills due subscriptions, page after page, until none is left. The
// scheduled run and the operator's run both use it.
//
// It tries each subscription once. One that fails, or is still due after its
// attempt (errStillDue), goes into exclude. Otherwise it would come first on
// every page, and those behind it would wait. Its failure is saved on it, and
// the next run tries again (ADR-119).
//
// The loop ends because each subscription on a page is either tried for the
// first time or excluded. Code added here must do one of the two.
//
// A subscription whose attempt panics counts as failed, and the rest are still
// billed. The panic is raised again at the end, so the caller sees it.
//
// fetch must use the engine's invoice grace, which the attempts use too.
func (e *Engine) drainDue(ctx context.Context, batchSize int, fetch dueFetch, limit time.Duration, logArgs ...any) (int, []SubBillError) {
	if batchSize <= 0 {
		batchSize = 50
	}
	var panics scheduler.Panics
	generated := 0
	var failures []SubBillError
	attempted := make(map[string]bool)
	var exclude []string
	for {
		if err := ctx.Err(); err != nil {
			failures = append(failures, SubBillError{Err: fmt.Errorf("billing run ctx done: %w", err)})
			panics.Repanic()
			return generated, failures
		}
		due, err := fetch(ctx, exclude, batchSize)
		if err != nil {
			failures = append(failures, SubBillError{Err: fmt.Errorf("fetch due subscriptions: %w", err)})
			panics.Repanic()
			return generated, failures
		}
		if len(due) == 0 {
			panics.Repanic()
			return generated, failures
		}
		for _, sub := range due {
			// Stop when ctx ends: the server is stopping, lost the billing
			// job, or the operator's request ended. Every subscription left
			// would only fail with the same error.
			if err := ctx.Err(); err != nil {
				failures = append(failures, SubBillError{Err: fmt.Errorf("billing run ctx done: %w", err)})
				panics.Repanic()
				return generated, failures
			}
			// Give this subscription one time for everything its attempt
			// writes. The run has none of its own. An invoice is still dated
			// at its period's end.
			rowCtx := clock.EnsureEffectiveNow(ctx, e.clock)
			if attempted[sub.ID] {
				exclude = append(exclude, sub.ID)
				// It was billed without an error and is still due: save that
				// as its failure.
				e.reportBillFailure(rowCtx, sub, 0, errStillDue, logArgs...)
				failures = append(failures, SubBillError{SubscriptionID: sub.ID, Err: errStillDue})
				continue
			}
			attempted[sub.ID] = true
			// If attemptSub panics, err keeps this value.
			n, err := 0, errBillPanic
			func() {
				defer panics.Guard(append([]any{"subscription_id", sub.ID, "tenant_id", sub.TenantID}, logArgs...)...)
				n, err = e.attemptSub(rowCtx, sub, e.invoiceGrace, limit, logArgs...)
			}()
			generated += n
			if err != nil {
				exclude = append(exclude, sub.ID)
				failures = append(failures, SubBillError{SubscriptionID: sub.ID, Err: err})
			}
		}
	}
}

// subBillErrors returns the failures as plain errors.
func subBillErrors(failures []SubBillError) []error {
	if len(failures) == 0 {
		return nil
	}
	out := make([]error, len(failures))
	for i, f := range failures {
		out[i] = f
	}
	return out
}

// SubBillError is a subscription that could not be billed, and why. Error
// includes the cause, which may hold database or Stripe internals, so only log
// it. The API answers with the subscription's ID and a fixed text
// (RunErrSubscription).
type SubBillError struct {
	SubscriptionID string
	Err            error
}

func (e SubBillError) Error() string {
	if e.SubscriptionID == "" {
		return e.Err.Error()
	}
	return fmt.Sprintf("subscription %s: %v", e.SubscriptionID, e.Err)
}
func (e SubBillError) Unwrap() error { return e.Err }

// RunCycleForTenant is the billing run an operator starts (POST
// /v1/billing/run). It bills the due subscriptions of one tenant. It reads
// them under row-level security, so it can never bill another tenant's;
// RunCycle, which covers all tenants, is for the scheduler only.
//
// Like the scheduled run, it waits for the invoice grace (ADR-120) and saves
// each failure (ADR-119).
func (e *Engine) RunCycleForTenant(ctx context.Context, tenantID string, batchSize int) (int, []SubBillError) {
	// Use one time for the whole run, so a period that ends while it runs
	// waits for the next.
	dueBy := e.clock.Now(ctx).Add(-e.invoiceGrace)
	fetch := func(ctx context.Context, exclude []string, limit int) ([]domain.Subscription, error) {
		return e.subs.GetDueBillingForTenant(ctx, tenantID, dueBy, exclude, limit)
	}
	return e.drainDue(ctx, batchSize, fetch, rowBudget, "run", "manual")
}

// RunCycle is the scheduled billing run. It bills every subscription that is
// due, of all tenants in ctx's mode, batchSize at a time. It does not stop
// after one page: on a busy day the rest would wait days for their invoices.
//
// A subscription is due once INVOICE_GRACE_PERIOD has passed since its period
// ended (ADR-120), also when its last attempt failed. It returns how many
// invoices it wrote, and an error for each failure.
func (e *Engine) RunCycle(ctx context.Context, batchSize int) (int, []error) {
	return e.runCycle(ctx, batchSize, rowBudget)
}

// runCycle is RunCycle with a time limit for each period.
func (e *Engine) runCycle(ctx context.Context, batchSize int, limit time.Duration) (int, []error) {
	// Use one time for the whole run, so a period that ends while it runs
	// waits for the next.
	dueBy := e.clock.Now(ctx).Add(-e.invoiceGrace)
	fetch := func(ctx context.Context, exclude []string, limit int) ([]domain.Subscription, error) {
		return e.subs.GetDueBilling(ctx, dueBy, exclude, limit)
	}
	generated, failures := e.drainDue(ctx, batchSize, fetch, limit, "run", "scheduled")

	if generated > 0 || len(failures) > 0 {
		slog.InfoContext(ctx, "billing cycle complete", "generated", generated, "errors", len(failures))
	}
	return generated, subBillErrors(failures)
}

// billSubscription bills each period of sub that has ended, one after another,
// until none is due. Usually there is one. After downtime there can be
// several.
//
// A period is due once grace has passed since its end. grace is the invoice
// grace (ADR-120), or 0 when an operator ends the plan. It must be the one the
// due query used.
//
// It returns how many invoices it wrote. Each period commits by itself and has
// its own time limit, so an error does not undo the periods before it.
//
// progress, when not nil, always holds the row last read and the invoices so
// far, so the caller knows them even after an error or a panic.
//
// The loop ends because each pass must move the period forward, except for one
// retry after errPeriodMoved (ADR-028).
func (e *Engine) billSubscription(ctx context.Context, sub domain.Subscription, grace, limit time.Duration, progress *billProgress) (int, error) {
	count := 0
	movedRetry := false
	var closed *time.Time // the due instant of the period the last pass billed
	for {
		// Stop when ctx ends.
		if err := ctx.Err(); err != nil {
			return count, fmt.Errorf("billing loop ctx done: %w", err)
		}
		pass, err := e.billNextPeriod(ctx, sub, grace, limit, closed, progress)
		if pass.invoiced {
			count++
			if progress != nil {
				progress.invoiced = count
			}
		}
		if err != nil || pass.done {
			return count, err
		}
		if pass.moved {
			// Something changed the subscription while it was billed. Try once
			// more, from the row as it is now. After a second time leave it to
			// the next page, or two writers could keep each other busy.
			if movedRetry {
				return count, nil
			}
			movedRetry = true
			continue
		}
		closed = pass.closed
	}
}

// periodPass is what one billNextPeriod did: found nothing due (done), found
// that the subscription had changed (moved), or billed the period that was due
// at closed.
type periodPass struct {
	done, moved, invoiced bool
	closed                *time.Time
}

// billNextPeriod bills sub's next due period within limit. closed is when the
// period billed before it was due, or nil on the first pass.
func (e *Engine) billNextPeriod(ctx context.Context, sub domain.Subscription, grace, limit time.Duration, closed *time.Time, progress *billProgress) (pass periodPass, err error) {
	job := ctx
	ctx, cancel := run.Limit(ctx, limit)
	defer cancel()
	defer func() {
		if err != nil && ctx.Err() != nil && job.Err() == nil {
			err = refuse(refusalOutOfTime, err)
		}
	}()

	// Read the subscription again on each pass: its period has moved since the
	// last one.
	fresh, err := e.subs.Get(ctx, sub.TenantID, sub.ID)
	if err != nil {
		return pass, fmt.Errorf("refresh subscription %s: %w", sub.ID, err)
	}
	sub = fresh
	if progress != nil {
		progress.seen = fresh
	}

	// Stop when the last pass did not move the period, as for a subscription
	// that is not active. Another pass would do the same, without end.
	if closed != nil && (sub.CurrentBillingPeriodEnd == nil || !sub.CurrentBillingPeriodEnd.After(*closed)) {
		return periodPass{done: true}, nil
	}

	// Stop when the period has not ended yet, or ended less than grace ago
	// (ADR-120).
	dueBy := e.clock.Now(ctx).Add(-grace)
	if sub.CurrentBillingPeriodEnd == nil || sub.CurrentBillingPeriodEnd.After(dueBy) {
		return periodPass{done: true}, nil
	}

	invoiced, err := e.billOnePeriod(ctx, sub)
	if errors.Is(err, errPeriodMoved) {
		// Something changed the subscription or its prices first, and nothing
		// was written.
		return periodPass{moved: true}, nil
	}
	if err != nil {
		return pass, err
	}
	return periodPass{invoiced: invoiced, closed: sub.CurrentBillingPeriodEnd}, nil
}

// usageLineDescription describes a usage line by its meter and the labels of
// its price, as in "Tokens (gpt-4 · input)". So lines for different prices of
// one meter can be told apart. For a price without labels it is the meter and
// its unit.
func usageLineDescription(meter domain.Meter, price domain.PlanPrice) string {
	if len(price.DimensionMatch) == 0 {
		return fmt.Sprintf("%s (%s)", meter.Name, meter.Unit)
	}
	// Order the labels by name, so the text is always the same.
	keys := make([]string, 0, len(price.DimensionMatch))
	for k := range price.DimensionMatch {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, price.DimensionMatch[k])
	}
	return fmt.Sprintf("%s (%s)", meter.Name, strings.Join(parts, " · "))
}

// invoiceCurrency returns the currency of sub's invoices: that of the
// customer's billing profile or, if it has none, planCurrency (ADR-100). A
// failed read is an error, because a guess could bill in the wrong currency.
func (e *Engine) invoiceCurrency(ctx context.Context, sub domain.Subscription, planCurrency string) (string, error) {
	bp, err := e.profiles.GetBillingProfile(ctx, sub.TenantID, sub.CustomerID)
	switch {
	case err == nil && bp.Currency != "":
		return bp.Currency, nil
	case err != nil && !errors.Is(err, errs.ErrNotFound):
		return "", fmt.Errorf("read billing profile for invoice currency: %w", err)
	}
	return planCurrency, nil
}

// periodCurrency returns the currency of sub's period invoice
// (invoiceCurrency).
func (e *Engine) periodCurrency(ctx context.Context, sub domain.Subscription) (string, error) {
	plan, err := e.pricing.GetPlan(ctx, sub.TenantID, sub.PlanID)
	if err != nil {
		return "", fmt.Errorf("get plan %s: %w", sub.PlanID, err)
	}
	// The two never differ: a plan or a profile in another currency is refused
	// when it is saved (ADR-100).
	return e.invoiceCurrency(ctx, sub, plan.Currency)
}

// nominalRate returns the price's rate per unit, in cents, to show on its
// usage line. Amount ÷ quantity would show a slightly different number,
// because the amount is rounded to whole cents (ADR-054).
func nominalRate(price domain.PlanPrice) *decimal.Decimal {
	r := price.UnitAmountCents
	return &r
}

// buildLineItems returns the usage lines of an invoice over [from, to), and
// their sum. cancel is true for the final invoice of a plan that ends during
// the period.
//
// Usage no price takes is added to unpriced. The caller counts it once its
// transaction has committed. Usage below zero bills 0 (noteLeftOut).
func (e *Engine) buildLineItems(ctx context.Context, sub domain.Subscription, from, to time.Time, currency string, cancel bool, unpriced unpricedUsage) ([]domain.InvoiceLineItem, int64, error) {
	// The cancel prices this before it ends the billing interval, so the
	// interval may still be open. readPeriod stops at `to` either way.
	rd, err := e.readPeriod(ctx, sub, from, to)
	if err != nil {
		return nil, 0, err
	}
	meters, err := e.readMeters(ctx, sub.TenantID, rd.meters)
	if err != nil {
		return nil, 0, err
	}
	suffix, logPrefix := "", "cycle"
	if cancel {
		suffix, logPrefix = planEndedSuffix, "cancel"
	}
	return e.rateCloseUsage(ctx, sub, rd, meters, currency, suffix, logPrefix, unpriced)
}

// billOnePeriod closes sub's current period: it writes its invoice, unless
// nothing was used, and moves the subscription to its next period. It returns
// true when it wrote an invoice. False does not say whether the period moved.
func (e *Engine) billOnePeriod(ctx context.Context, sub domain.Subscription) (bool, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return false, err
	}

	// Bill only an active subscription.
	if sub.Status != domain.SubscriptionActive {
		slog.InfoContext(ctx, "skipping billing (not active)", "subscription_id", sub.ID, "status", sub.Status)
		return false, nil
	}

	if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return false, refuse(refusalNoPeriod, fmt.Errorf("subscription has no billing period set"))
	}

	// Date everything at the period's end, however late this runs: the
	// invoice's issue, creation and due dates, which grants had expired, and
	// when it was paid if credit covers it. This usually runs an hour or more
	// later (ADR-120), and after downtime it can be whole periods later.
	periodStart := *sub.CurrentBillingPeriodStart
	periodEnd := *sub.CurrentBillingPeriodEnd

	// The close is saved only if the subscription still has this period and
	// status then (ADR-115).
	expected := subscription.SnapshotOf(sub)

	invoiceCurrency, err := e.periodCurrency(ctx, sub)
	if err != nil {
		return false, err
	}
	// Read this before any price, so a price change saved meanwhile is noticed
	// (proveFromNowTx).
	fromNow, err := e.readFromNow(ctx, sub, periodEnd)
	if err != nil {
		return false, err
	}

	// Read the settings once, so the whole invoice uses the same ones.
	settings, err := e.settings.Get(ctx, sub.TenantID)
	if err != nil {
		return false, fmt.Errorf("read tenant settings: %w", err)
	}
	billingLoc, err := billingLocation(settings)
	if err != nil {
		return false, err
	}

	unpriced := unpricedUsage{}
	lineItems, subtotal, err := e.buildLineItems(ctx, sub, periodStart, periodEnd, invoiceCurrency, false, unpriced)
	if err != nil {
		return false, err
	}

	// The next period runs to the 1st of the next month. It is short when this
	// one ended mid-month, as some old periods do.
	nextPeriodStart := periodEnd
	nextPeriodEnd := domain.NextBillingPeriodEnd(periodEnd, billingLoc)

	// With no usage, close the period without an invoice. Usage at a price of
	// $0 still gets one, for $0. A cancel's final invoice differs: it is not
	// written when its sum is zero or less.
	if subtotal == 0 && len(lineItems) == 0 {
		_, err := e.commitPeriodClose(ctx, sub, expected, periodStart, periodEnd, nextPeriodStart, nextPeriodEnd, fromNow, domain.Invoice{}, nil)
		if errors.Is(err, errPeriodMoved) {
			return false, err
		}
		if err != nil {
			return false, fmt.Errorf("advance billing cycle (no-op invoice): %w", err)
		}
		// No later invoice will bill this usage, so count it now that the
		// close is saved.
		unpriced.record(livemode)
		slog.InfoContext(ctx, "cycle close skipped — no billable lines",
			"subscription_id", sub.ID,
			"period_start", periodStart,
			"period_end", periodEnd,
		)
		return false, nil
	}

	netDays, err := netPaymentTermDays(settings)
	if err != nil {
		return false, err
	}

	// A usage invoice carries no tax (untaxedUsage).
	if err := untaxedUsage(settings, lineItems); err != nil {
		// Nothing is written yet, so the next run tries this period again
		// (ADR-119).
		return false, fmt.Errorf("price usage invoice: %w", err)
	}

	// commitPeriodClose saves this with the move to the next period, all or
	// nothing. A unique index on the subscription and period also refuses a
	// second invoice.
	invoiceRow := usageInvoiceRow(sub, domain.BillingReasonSubscriptionCycle, periodStart, periodEnd, periodEnd,
		billingLoc, netDays, invoiceCurrency, subtotal)
	inv, err := e.commitPeriodClose(ctx, sub, expected, periodStart, periodEnd, nextPeriodStart, nextPeriodEnd, fromNow, invoiceRow, lineItems)
	if errors.Is(err, errPeriodMoved) {
		return false, err
	}
	if err != nil {
		// Return a unique violation as an error too. If the period already has
		// an invoice, something is wrong: a close at the same time would have
		// failed with errPeriodMoved before this. Ignoring it would close the
		// period and bill nothing.
		return false, fmt.Errorf("create invoice: %w", err)
	}
	// Count this after the commit, so a close that rolled back and ran again
	// counts once. The invoice, its audit row and its event are saved by now,
	// so a crash from here on loses none of them.
	unpriced.record(livemode)

	// Pay the invoice from credit now, as of the period's end: a grant that
	// expired before then is not used, and credit bought after it is. What is
	// left waits for more credit, and no card is charged. If this fails, the
	// auto-charge sweep does it later.
	e.CollectInvoice(ctx, sub.TenantID, inv.ID, &periodEnd)

	slog.InfoContext(ctx, "invoice generated",
		"invoice_id", inv.ID,
		"subscription_id", sub.ID,
		"total_cents", subtotal,
		"line_items", len(lineItems),
	)

	return true, nil
}

// CollectFinalInvoice pays the final invoice of a cancel from credit, and
// emails it to the customer if anything is left (CollectInvoice). Call it
// after the commit, never in the transaction. If it fails, the auto-charge
// sweep collects the invoice later.
func (e *Engine) CollectFinalInvoice(ctx context.Context, sub domain.Subscription, inv domain.Invoice) {
	e.CollectInvoice(ctx, sub.TenantID, inv.ID, nil)
}

// PriceCancelBill prices the final invoice of sub, canceled at `at`, with no
// transaction open (ADR-139). It returns InvalidState (code unbilled_period)
// when the current period has already ended: it was not billed, and no run
// bills a canceled subscription.
//
// The BillWriter it returns writes the invoice on the cancel's transaction,
// after the cancel itself. Before writing it checks the plan's prices again
// (proveFromNowTx). It writes no invoice when the sum is zero or less, or when
// there was nothing to bill. It makes no network call, and reads nothing
// outside tx.
//
// After the commit, run afterCommit, then CollectFinalInvoice. afterCommit
// counts the usage no price took, which a cancel that rolls back and runs
// again must not count twice.
func (e *Engine) PriceCancelBill(ctx context.Context, sub domain.Subscription, at time.Time) (subscription.BillWriter, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	canceled := sub
	canceled.CanceledAt = &at
	unpriced := unpricedUsage{}
	final, err := e.priceFinalOnCancel(ctx, canceled, unpriced)
	if err != nil {
		return nil, fmt.Errorf("final-on-cancel invoice: %w", err)
	}
	return func(ctx context.Context, tx *sql.Tx, locked domain.Subscription) (domain.Invoice, func(), error) {
		inv, err := e.writeFinalOnCancel(ctx, tx, locked, final)
		if err != nil {
			return domain.Invoice{}, nil, fmt.Errorf("final-on-cancel invoice: %w", err)
		}
		return inv, func() { unpriced.record(livemode) }, nil
	}, nil
}

// planEndedSuffix is added to each usage line of a final invoice, because the
// plan ended before the period did.
const planEndedSuffix = " - plan ended mid-period"

// finalOnCancelKind says what a cancel has to bill.
type finalOnCancelKind int

const (
	// finalOnCancelNone: nothing, because there is no period or it had not
	// started. Nothing is written.
	finalOnCancelNone finalOnCancelKind = iota
	// finalOnCancelZero: the sum is zero or less, so no invoice is written.
	// The plan's prices are still checked again.
	finalOnCancelZero
	// finalOnCancelBill: an invoice.
	finalOnCancelBill
)

// finalOnCancel is a cancel's final invoice, priced and not yet written.
type finalOnCancel struct {
	kind finalOnCancelKind
	// row is the invoice, for finalOnCancelBill.
	row       domain.Invoice
	lineItems []domain.InvoiceLineItem
	// fromNow was read before pricing, for proveFromNowTx.
	fromNow fromNowRead
}

// priceFinalOnCancel checks and prices a cancel's final invoice for
// PriceCancelBill, which has set sub's canceled_at.
func (e *Engine) priceFinalOnCancel(ctx context.Context, sub domain.Subscription, unpriced unpricedUsage) (finalOnCancel, error) {
	p := finalOnCancel{}

	// Only old data has no period. The command `hardcount doctor` reports it.
	if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return p, nil
	}
	periodStart := *sub.CurrentBillingPeriodStart
	periodEnd := *sub.CurrentBillingPeriodEnd
	canceledAt := *sub.CanceledAt

	// Canceled before the period began: nothing of it was used.
	if !canceledAt.After(periodStart) {
		return p, nil
	}

	// Refuse when the period had ended before the cancel. It was not billed,
	// and after the cancel nothing would bill it.
	//
	// EndPlan and MovePlan bill ended periods first. So this happens only when
	// that failed, or when the period ended in between.
	if !canceledAt.Before(periodEnd) {
		return finalOnCancel{}, errs.InvalidState(
			"this subscription has a billing period that ended and is not invoiced yet; if the subscription has a billing_failure, fix what it says, then try again").
			WithCode("unbilled_period")
	}

	invoiceCurrency, err := e.periodCurrency(ctx, sub)
	if err != nil {
		return finalOnCancel{}, err
	}
	// Read this before any price, so a price change saved meanwhile is noticed
	// (proveFromNowTx).
	if p.fromNow, err = e.readFromNow(ctx, sub, canceledAt); err != nil {
		return finalOnCancel{}, err
	}

	// Read the settings once, so the whole invoice uses the same ones.
	settings, err := e.settings.Get(ctx, sub.TenantID)
	if err != nil {
		return finalOnCancel{}, fmt.Errorf("read tenant settings: %w", err)
	}
	netDays, err := netPaymentTermDays(settings)
	if err != nil {
		return finalOnCancel{}, err
	}
	billingLoc, err := billingLocation(settings)
	if err != nil {
		return finalOnCancel{}, err
	}
	// No later invoice will bill usage left out here. The caller counts it,
	// after its commit.
	lineItems, subtotal, err := e.buildLineItems(ctx, sub, periodStart, canceledAt, invoiceCurrency, true, unpriced)
	if err != nil {
		return finalOnCancel{}, fmt.Errorf("price final invoice on cancel: %w", err)
	}
	if subtotal <= 0 {
		p.kind = finalOnCancelZero
		return p, nil
	}

	if err := untaxedUsage(settings, lineItems); err != nil {
		return finalOnCancel{}, fmt.Errorf("price final invoice on cancel: %w", err)
	}
	p.kind = finalOnCancelBill
	p.lineItems = lineItems
	// Issue the invoice at the time of the cancel, which the caller put on
	// ctx.
	p.row = usageInvoiceRow(sub, domain.BillingReasonSubscriptionCancel, periodStart, canceledAt, e.clock.Now(ctx),
		billingLoc, netDays, invoiceCurrency, subtotal)
	return p, nil
}

// writeFinalOnCancel writes the priced invoice, if any, on tx, the cancel's
// transaction. sub is the row the cancel returned.
func (e *Engine) writeFinalOnCancel(ctx context.Context, tx *sql.Tx, sub domain.Subscription, p finalOnCancel) (domain.Invoice, error) {
	if p.kind == finalOnCancelNone {
		return domain.Invoice{}, nil
	}
	if err := e.proveFromNowTx(ctx, tx, sub, p.fromNow); err != nil {
		return domain.Invoice{}, err
	}
	if p.kind == finalOnCancelZero {
		return domain.Invoice{}, nil
	}
	return e.writeUsageInvoiceTx(ctx, tx, sub, p.row, p.lineItems)
}

// CollectQueuedInvoices tries to collect every finalized invoice still waiting
// to be paid (auto_charge_pending): a usage invoice from credit, an operator's
// invoice from the card. The billing job calls it on every run. Comments and
// logs call it the auto-charge sweep.
//
// It reads the whole queue, pageSize at a time. Some invoices stay in it,
// waiting for more credit or a card, and must not hold up those behind them.
func (e *Engine) CollectQueuedInvoices(ctx context.Context, pageSize int) (int, []error) {
	return e.collectQueuedInvoices(ctx, pageSize, rowBudget)
}

// collectQueuedInvoices is CollectQueuedInvoices with a time limit for each
// invoice.
func (e *Engine) collectQueuedInvoices(ctx context.Context, pageSize int, limit time.Duration) (int, []error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return 0, []error{err}
	}
	if pageSize <= 0 {
		pageSize = 50
	}
	start := time.Now() //nolint:forbidigo // wall-clock: measures how long the sweep ran, for its log line; not a billing instant
	list := func(ctx context.Context, after walk.Key, limit int) ([]domain.Invoice, error) {
		pending, err := e.invoices.ListAutoChargePending(ctx, after, limit)
		if err != nil {
			return nil, fmt.Errorf("list pending charges: %w", err)
		}
		return pending, nil
	}
	listed, charged := 0, 0
	var rowErrs []error
	for inv, err := range walk.Walk(ctx, "ListAutoChargePending", list, autoChargePendingKey, pageSize) {
		if err != nil {
			rowErrs = append(rowErrs, fmt.Errorf("auto-charge sweep: %w", err))
			break
		}
		listed++
		rowCtx, cancel := run.Limit(ctx, limit)
		collected, rerr := e.collectOne(rowCtx, inv, nil)
		cancel()
		if collected {
			charged++
		}
		switch {
		case rerr == nil:
		case refusedClaim(rerr):
			slog.DebugContext(ctx, "auto-charge: another charge has the invoice", "invoice_id", inv.ID, "error", rerr)
		case errors.Is(rerr, domain.ErrLeftForNextRun): // a later run does it
			slog.WarnContext(ctx, "auto-charge: left for the next run", "invoice_id", inv.ID, "error", rerr)
		default:
			rowErrs = append(rowErrs, rerr)
		}
	}
	if listed > 0 {
		slog.InfoContext(ctx, "auto-charge sweep", "mode", domain.ModeName(livemode), "listed", listed,
			"charged", charged, "errors", len(rowErrs), "duration_ms", time.Since(start).Milliseconds())
	}
	return charged, rowErrs
}

// autoChargePendingKey is an invoice's place in the auto-charge queue, which
// the sweep reads by (created_at, id).
func autoChargePendingKey(inv domain.Invoice) walk.Key {
	return walk.Key{At: inv.CreatedAt, ID: inv.ID}
}

// stripeConnected reports whether the tenant has Stripe connected in ctx's
// mode.
func (e *Engine) stripeConnected(ctx context.Context, tenantID string) (bool, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return false, err
	}
	return e.stripeReady.HasFor(ctx, tenantID, livemode)
}

// emailInvoiceOnce emails the customer an invoice that no card pays, unless
// that was done before (invoice_emailed_at). The caller must hold the
// invoice's charge hold, so two runs cannot both send it.
//
// When the customer has no address, or sending fails, nothing is recorded and
// the next run tries again. A crash between sending and recording sends it
// twice.
func (e *Engine) emailInvoiceOnce(ctx context.Context, inv domain.Invoice) {
	if inv.InvoiceEmailedAt != nil {
		return
	}
	outcome, err := e.invoiceEmailer.EmailInvoice(ctx, inv.TenantID, inv.ID)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "auto-charge: the invoice's email was not sent; the next visit tries again",
			"invoice_id", inv.ID, "error", err)
	case outcome == domain.NotifySkippedNoEmail:
		slog.InfoContext(ctx, "auto-charge: the invoice's email skipped: customer has no email on file", "invoice_id", inv.ID)
	default:
		if serr := e.invoices.SetInvoiceEmailedAt(ctx, inv.TenantID, inv.ID, e.clock.Now(ctx)); serr != nil {
			slog.WarnContext(ctx, "auto-charge: failed to stamp the invoice-emailed marker; the next visit may email it again", "invoice_id", inv.ID, "error", serr)
		}
		slog.InfoContext(ctx, "auto-charge: the invoice's email queued", "invoice_id", inv.ID)
	}
}

// collectOne collects one finalized invoice. It takes the invoice's charge
// hold, reads the invoice again, and then pays it from credit
// (collectFromCredit) or in money (collectInMoney). The sweep and
// CollectInvoice both use it.
//
// Credit is applied as of asOf, which is also when the invoice counts as paid
// if nothing is left due. nil means the time on ctx.
//
// It returns true only when the invoice is paid. False without an error can
// mean that Stripe has not finished the charge; a webhook or the payment
// reconciler records the result. domain.ErrLeftForNextRun means a later run
// will try.
func (e *Engine) collectOne(ctx context.Context, inv domain.Invoice, asOf *time.Time) (bool, error) {
	// Use one time for everything written about this invoice: the one already
	// on ctx, or the clock's now.
	ctx = clock.EnsureEffectiveNow(ctx, e.clock)
	// Take no hold once ctx has ended, because the server is stopping or lost
	// the billing job. Return no error: the sweep reports the stop once, not
	// for each invoice left.
	if ctx.Err() != nil {
		return false, nil
	}
	// Take the charge hold first, so one run at a time collects the invoice.
	// This also checks again that the invoice may be charged: it may have been
	// paid since it was listed.
	//
	// It is refused while another run has the hold, and while the result of an
	// earlier charge is unknown, because charging again could take the money
	// twice. domain/charge_hold.go says why a hold that has ended may be taken
	// over.
	hold, cerr := e.invoices.ClaimAutoCollect(ctx, inv.TenantID, inv.ID)
	if cerr != nil {
		return false, fmt.Errorf("claim auto-charge %s: %w", inv.ID, cerr)
	}
	if !hold.Held() {
		// Another charge has not finished, the customer is paying on the
		// invoice's page, or nothing is left to charge. notCollectedFor finds
		// out which.
		return false, e.notCollectedFor(ctx, inv, "another run was collecting it just then", errChargeClaimRefused)
	}
	// release frees the hold. Call it on every path that sends no charge, or
	// the invoice is blocked until the hold ends. It works after ctx has
	// ended. Never call it after ChargeInvoice, which then owns the hold.
	release := func() {
		if err := e.invoices.ReleaseChargeHold(ctx, inv.TenantID, inv.ID, hold); err != nil {
			slog.WarnContext(ctx, "auto-charge: releasing the charge hold failed — the invoice waits until its hold ends, within 5 minutes",
				"invoice_id", inv.ID, "error", err)
		}
	}
	// Read the invoice again: another run may have applied credit or emailed
	// it before this one took the hold.
	fresh, err := e.invoices.Get(ctx, inv.TenantID, inv.ID)
	if err != nil {
		release()
		return false, fmt.Errorf("reload invoice %s after claim: %w", inv.ID, err)
	}
	inv = fresh

	// Every invoice is paid one way, fixed when it was created.
	if inv.PaidFromCreditOnly() {
		// settleAt is when the invoice counts as paid: asOf, or else the time
		// on ctx.
		settleAt := e.clock.Now(ctx)
		if asOf != nil {
			settleAt = *asOf
		}
		return e.collectFromCredit(ctx, inv, release, settleAt)
	}
	return e.collectInMoney(ctx, inv, hold, release)
}

// collectFromCredit pays a usage invoice from the customer's credit, and frees
// the hold. No card is ever charged for one (ADR-088). It returns true when
// this call paid it.
//
// When money is still due, it emails the customer the invoice once and leaves
// it in the queue, so their next credit purchase pays it. When the credit
// could not be applied, the next run tries again (notCollectedFor). Any other
// error is returned.
func (e *Engine) collectFromCredit(ctx context.Context, inv domain.Invoice, release func(), settleAt time.Time) (bool, error) {
	collected, err := e.credits.CollectFromCredit(ctx, inv.TenantID, inv.ID, settleAt)
	// Send the email before freeing the hold, or another run could send it
	// too.
	if err == nil && collected.Status == domain.InvoiceFinalized && collected.AmountDueCents > 0 {
		e.emailInvoiceOnce(ctx, collected)
	}
	release()
	switch {
	case errs.Code(err) == domain.InvoiceAlreadyPaidCode:
		slog.InfoContext(ctx, "auto-charge: not collected, another writer paid the invoice first", "invoice_id", inv.ID)
		return false, nil
	case errors.Is(err, domain.ErrCreditNotApplied):
		return false, e.notCollectedFor(ctx, inv, "the customer's credit could not be applied", err)
	case err != nil:
		return false, fmt.Errorf("collect invoice %s from credit: %w", inv.ID, err)
	case collected.Status == domain.InvoicePaid:
		slog.InfoContext(ctx, "auto-charge: paid from credit", "invoice_id", inv.ID)
		return true, nil
	}
	return false, nil
}

// collectInMoney collects an invoice an operator made, which is paid in money
// and not from credit. In this order:
//
//   - the card or the Stripe connection cannot be read: it returns the error
//     and sends nothing;
//   - no card, or Stripe is not connected: it emails the customer the invoice
//     once, and the invoice stays in the queue;
//   - too little time left in this run: it leaves the invoice for the next
//     (domain.ErrLeftForNextRun);
//   - otherwise it charges the card (chargeCard).
//
// An invoice that buys credit, a top-up, never gets here: it is a draft until
// it is paid.
func (e *Engine) collectInMoney(ctx context.Context, inv domain.Invoice, hold domain.ChargeHold, release func()) (bool, error) {
	stripeCustomerID, stripePaymentMethodID, err := e.paymentSetups.ResolveForCharge(ctx, inv.TenantID, inv.CustomerID)
	if err != nil {
		// A failed read does not mean there is no card, so send no email. The
		// invoice stays in the queue.
		release()
		return false, fmt.Errorf("resolve payment method for invoice %s: %w", inv.ID, err)
	}
	// Check that Stripe is connected before sending or charging anything. A
	// failed read does not mean it is not, so return the error. The invoice
	// stays in the queue.
	connected, rerr := e.stripeConnected(ctx, inv.TenantID)
	if rerr != nil {
		release()
		return false, fmt.Errorf("read the Stripe connection for invoice %s: %w", inv.ID, rerr)
	}
	if stripePaymentMethodID == "" || stripeCustomerID == "" || !connected {
		// Email the invoice, also when a card was saved before Stripe was
		// disconnected. Charging that card would fail on every run, and the
		// customer would hear nothing.
		e.emailInvoiceOnce(ctx, inv)
		// Free the hold, so a card added now is charged by the next run.
		release()
		return false, nil
	}
	// Charge only with time left to hear the result and save it. Otherwise the
	// card could be charged while the invoice says unknown.
	if end, ok := ctx.Deadline(); ok && time.Until(end) < chargeLimit+settleRoom {
		release()
		return false, e.notCollectedFor(ctx, inv, "too little time was left to charge it and save the result", errRunEnding)
	}
	return e.chargeCard(ctx, inv, hold, stripeCustomerID, stripePaymentMethodID)
}

// chargeCard charges inv to the customer's card and handles the result.
// ChargeInvoice owns the hold from here on. It returns:
//
//   - paid: true;
//   - Stripe has not finished the charge: false and no error;
//   - the amount is below Stripe's minimum, or the card was refused: no error.
//     ChargeInvoice has marked the invoice failed and, for a refused card,
//     told the customer;
//   - Stripe could not take the charge just then: domain.ErrLeftForNextRun;
//   - anything else, such as a wrong parameter or an answer that never came:
//     the error. The payment reconciler finds out what became of a charge with
//     no answer.
func (e *Engine) chargeCard(ctx context.Context, inv domain.Invoice, hold domain.ChargeHold, stripeCustomerID, stripePaymentMethodID string) (bool, error) {
	chargeCtx, cancel := context.WithTimeout(ctx, chargeLimit)
	charged, err := e.charger.ChargeInvoice(chargeCtx, inv.TenantID, inv, hold, stripeCustomerID, stripePaymentMethodID)
	cancel()
	ctx = clock.AtArrival(ctx, e.clock) // date what follows by when Stripe answered
	if err != nil {
		// Stripe refused the charge for certain. ChargeInvoice has marked the
		// invoice failed, which takes it out of the queue: only the operator's
		// Collect payment charges it again (ADR-116).
		//
		// If that write was lost, nothing is charged twice. After a refused
		// card the invoice stays unknown, which ClaimAutoCollect never takes,
		// until the webhook or the reconciler records it. After a charge that
		// was never created, the next run sends the same one, and it is
		// refused again.
		var pe *payment.PaymentError
		belowMinimum := errors.Is(err, domain.ErrBelowMinimumCharge)
		if belowMinimum || (errors.As(err, &pe) && !pe.Unknown) {
			// This is normal for a small invoice, so it is no error.
			if belowMinimum {
				slog.InfoContext(ctx, "auto-charge: Stripe refused the amount as below its minimum charge; left for the operator",
					"invoice_id", inv.ID)
				return false, nil
			}
			// A refused card is for the customer to fix, and the operator sees
			// it on the invoice, so it is no error of this run. Return any
			// other refusal.
			if level := pe.LogLevel(); level < slog.LevelError {
				slog.LogAttrs(ctx, level, "auto-charge declined; the invoice waits for Collect payment, a payment or a void",
					slog.String("invoice_id", inv.ID), slog.String("decline_code", pe.DeclineCode), slog.Any("error", err))
				return false, nil
			}
			return false, fmt.Errorf("charge invoice %s refused: %w", inv.ID, err)
		}
		// No payment was confirmed, and nothing counts as a refusal: a rate
		// limit, a key that could not be read or was refused, or no clear
		// answer before the confirm. ChargeInvoice may still have the hold, so
		// notCollectedFor reads what state the invoice is in.
		if errors.Is(err, payment.ErrPaymentTransient) {
			return false, e.notCollectedFor(ctx, inv, "Stripe could not take the charge just then", err)
		}
		// Return everything else, so the run counts it as an error.
		return false, fmt.Errorf("charge invoice %s: %w", inv.ID, err)
	}

	if charged.Status != domain.InvoicePaid {
		slog.InfoContext(ctx, "auto-charge: sent to Stripe, no result yet", "invoice_id", inv.ID)
		return false, nil
	}
	slog.InfoContext(ctx, "auto-charge: charged", "invoice_id", inv.ID)
	return true, nil
}

// TenantLocation returns the tenant's billing time zone, for the subscription
// handler to show a period in.
func (e *Engine) TenantLocation(ctx context.Context, tenantID string) (*time.Location, error) {
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("read tenant timezone: %w", err)
	}
	return billingLocation(ts)
}

// netPaymentTermDays is how many days after its issue an invoice is due. 0 is
// a setting too: due at once. A negative value is refused.
func netPaymentTermDays(ts domain.TenantSettings) (int, error) {
	if ts.NetPaymentTerms < 0 {
		return 0, refuse(refusalNetTerms, fmt.Errorf("tenant net payment terms is negative (%d)", ts.NetPaymentTerms))
	}
	return ts.NetPaymentTerms, nil
}

// billingLocation returns the tenant's billing time zone, or UTC when none is
// set (ADR-077). Every date of a period is worked out in it, never in the
// server's own zone (ADR-058).
//
// A zone that cannot be loaded is an error, never UTC: in the wrong zone,
// hours of usage would land on another month's invoice. For the same reason, a
// caller that cannot read the settings must fail.
func billingLocation(ts domain.TenantSettings) (*time.Location, error) {
	loc, err := ts.Location()
	if err != nil {
		return nil, refuse(refusalTimezone, err)
	}
	return loc, nil
}
