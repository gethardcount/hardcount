package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
	"github.com/gethardcount/hardcount/internal/platform/telemetry"
	"github.com/gethardcount/hardcount/internal/platform/walk"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/tax"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// roundDays converts a duration to whole-day count, rounded to nearest.
// Period boundaries snapped to 00:00 in tenant TZ produce durations
// that are either exact day-multiples or within ±1h of one (DST
// spring-forward subtracts an hour, fall-back adds one). Round absorbs
// the DST drift; truncation would silently miscount.
func roundDays(d time.Duration) int {
	return int(math.Round(d.Hours() / 24))
}

// SettingsReader reads tenant settings for invoice configuration.
type SettingsReader interface {
	// NextInvoiceNumberTx allocates on the caller's tx. The period closers
	// (ADR-115) take the number AFTER the row CAS on the same tx, so a lost
	// race burns no number and a rolled-back invoice leaves no sequence gap.
	NextInvoiceNumberTx(ctx context.Context, tx *sql.Tx, tenantID string) (string, error)
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// Engine orchestrates the billing cycle: finds subscriptions due for billing,
// aggregates usage, computes charges, and generates invoices with line items.
//
// It coordinates across domain boundaries (subscription, usage, pricing, invoice)
// without those domains knowing about each other.
type Engine struct {
	subs          SubscriptionReader
	usage         UsageAggregator
	pricing       PricingReader
	invoices      InvoiceWriter
	credits       CreditApplier
	settings      SettingsReader
	paymentSetups PaymentReadiness
	charger       InvoiceCharger
	profiles      BillingProfileReader
	// creditBalances and customerSubs are the two reads LiveCreditBalance
	// composes (live_balance.go): the customer's spendable credit per
	// currency, and the customer's subscriptions.
	creditBalances  CreditBalanceReader
	customerSubs    CustomerSubscriptionLister
	taxProviders    TaxProviderResolver
	taxCalcStore    TaxCalculationWriter
	clock           clock.Clock
	noPMNotifier    NoPaymentMethodNotifier
	stripeReady     StripeReadiness
	invoiceEmailer  InvoiceEmailer
	dunningStarter  DunningStarter
	dunningResolver DunningResolver
	auditLogger     AuditWriter
	// invoiceGrace is INVOICE_GRACE_PERIOD (ADR-120): how long after a period
	// ends the billing runs wait before they close it. See SetInvoiceGrace.
	invoiceGrace time.Duration

	// intervalSnap reads billing_intervals (ADR-101, intervals_reader.go): a
	// subscription's plan history, which every period's plan stretches (the
	// times in the period it was on one plan) are built from, and where the
	// customer's other subscriptions stopped billing a meter.
	intervalSnap IntervalSnapshotter
}

// AuditWriter is the narrow audit surface the engine needs. Defined
// here (not imported from internal/audit) so billing doesn't gain a
// reverse import of the audit package — production wires
// *audit.Logger via SetAuditLogger in wire.go. Required: MustValidate and
// audit.MustWired refuse to boot without it; only a test's partial engine
// has none.
type AuditWriter interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
	// LogInTx writes the row on the caller's transaction (ADR-090 shared fate):
	// the row and the business mutation commit or roll back together. tenant_id
	// and actor are derived from ctx + the tx GUC, so the Entry carries only
	// the row's own facts. Used by the engine's finalize emission so
	// the audit row rides the invoice-create tx instead of a lossy post-commit
	// write. The concrete *audit.Logger satisfies this directly.
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// SetAuditLogger wires the audit logger used by the engine to record
// background-fired lifecycle events (scheduled cancellation, engine-
// finalized invoices), so the operator Activity feed and the audit log show
// them, not only outbound webhooks and slog. Required (see AuditWriter).
func (e *Engine) SetAuditLogger(a AuditWriter) {
	e.auditLogger = a
}

// auditWriter returns the engine's audit logger to the billing HTTP handler
// (same package). POST /v1/billing/run writes its "run triggered" audit row
// through the same logger as the run's finalize rows. So billing's audit
// logger is wired in one place, engine.SetAuditLogger, which
// audit.MustWired(engine) checks at boot, and there is no second setter for
// wire.go to forget.
func (e *Engine) auditWriter() AuditWriter { return e.auditLogger }

// finalizeAuditEntry builds the finalize audit row for an invoice the engine
// created already finalized (a period close, a new subscription's invoice, a
// cancel's final invoice), or returns ok=false for a draft.
//
// Engine invoices are born finalized and never pass through
// invoice.Service.finalizeHook, so without this row they leave no audit
// trace. A draft (tax pending) is skipped: finalizeHook writes its row on the
// transaction that finalizes it (the operator's Finalize, or the tax retry's
// finalize), and a row here too would count it twice.
//
// LogInTx takes tenant_id and actor from ctx and the transaction's GUC, and
// created_at is the machine's time, so the Entry carries only the row's own
// facts.
//
// born_finalized marks the row as one of these: the invoice was finalized in
// the statement that created it, never a draft someone finalized. The
// activity line reads it to say why the invoice exists (ADR-128); the rows
// invoice.Service.Finalize writes never carry it.
func finalizeAuditEntry(inv domain.Invoice) (audit.Entry, bool) {
	if inv.Status != domain.InvoiceFinalized {
		return audit.Entry{}, false
	}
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
	}, true
}

// emitFinalizeAuditTx writes the finalize audit row on tx (ADR-090 shared
// fate), so the row commits with the invoice or not at all. A separate write
// after the commit could fail and leave a finalized invoice with no record of
// what created it. Returns nil for a draft, and when no audit logger is
// wired: boot refuses a nil logger (MustValidate, audit.MustWired), so only a
// test's partial engine has none.
func (e *Engine) emitFinalizeAuditTx(ctx context.Context, tx *sql.Tx, inv domain.Invoice) error {
	if e.auditLogger == nil {
		return nil
	}
	entry, ok := finalizeAuditEntry(inv)
	if !ok {
		return nil
	}
	return e.auditLogger.LogInTx(ctx, tx, entry)
}

// NoPaymentMethodNotifier emails the customer a card-setup link for an owed
// invoice when the customer has no default card to charge and Stripe is
// connected. The collection (processAutoCharge) sends it once per invoice, at
// the collect right after finalize or on a later auto-charge sweep, and
// stamps no_pm_notified_at once it is sent. Without it the customer is never
// told to add a card. Stripe sends a similar "payment method needed" email
// for a failed charge; this gives the no-card case the same email.
//
// REQUIRED: MustValidate refuses to boot without it, and the collection calls
// it with no nil check. Wire via SetNoPaymentMethodNotifier.
type NoPaymentMethodNotifier interface {
	NotifyNoPaymentMethod(ctx context.Context, tenantID string, inv domain.Invoice, trigger string) (domain.NotifyOutcome, error)
}

// StripeReadiness reports whether a tenant has Stripe connected for a mode:
// the same check the hosted invoice page makes before it offers Pay.
// Implemented by *payment.StripeClients (HasFor). A read error is an error,
// never "not connected" (no silent fallbacks).
//
// The collection (processAutoCharge) reads it for every owed invoice whose
// payment method could be read, card or no card (ADR-060 amendment
// 2026-10-30):
//   - not connected: nothing is charged, not even a saved card; the customer
//     is emailed the invoice itself (InvoiceEmailer) and no-payment dunning
//     starts;
//   - connected, no card: the customer is emailed a card-setup link and
//     no-payment dunning starts;
//   - connected, with a card: the card is charged.
//
// REQUIRED; wire via SetStripeReadiness.
type StripeReadiness interface {
	HasFor(ctx context.Context, tenantID string, livemode bool) (bool, error)
}

// InvoiceEmailer emails the customer the invoice itself: the PDF and the
// hosted invoice page link, the same email as the operator's "Email
// invoice", to the customer's email address and stored CC list. The
// collection (processAutoCharge) sends it once for an owed invoice when
// Stripe is not connected for the invoice's mode, whether or not a card is
// saved. The outcomes:
//   - NotifySent: sent; the collection stamps invoice_emailed_at.
//   - NotifySkippedNoEmail: the customer has no email address; nothing sent.
//   - an error (no SMTP on this server, an invoice that cannot be emailed, a
//     failed read): nothing sent; the auto-charge sweep's next visit to the
//     invoice tries again.
//
// REQUIRED; wire via SetInvoiceEmailer.
type InvoiceEmailer interface {
	EmailInvoice(ctx context.Context, tenantID, invoiceID string) (domain.NotifyOutcome, error)
}

// DunningStarter enrolls a stuck invoice into a dunning campaign.
//
// Why this exists: a card DECLINE already starts dunning inline
// (ChargeInvoice → StartDunning), so the declined-card customer is
// escalated toward a terminal (cancel/uncollectible). But an
// invoice with NO resolvable payment method is only flagged
// auto_charge_pending + emailed once, then visited by RetryPendingCharges
// every tick with nothing to charge — with no escalation it would sit unpaid
// for good. Routing the no-card invoice into the SAME dunning machine gives it
// the same escalation-to-terminal the declined-card path gets. The invoice
// stays queued while the run escalates, so a card added mid-campaign is
// charged on the next visit.
//
// StartDunning is idempotent (one run per invoice, lifetime), so calling
// it every tick for the same candidate is safe — an invoice that already
// has a run (e.g. from a prior decline) is a no-op. A "dunning disabled"
// outcome is a deliberate skip (the adapter swallows it), matching the
// declined-card path's behaviour when dunning is off.
//
// REQUIRED — boot fails closed if unwired (#442); the old nil skip left
// card-less invoices out of dunning forever. Wire in wire.go via
// SetDunningStarter.
type DunningStarter interface {
	StartDunning(ctx context.Context, tenantID, invoiceID, customerID string, cause domain.DunningStartCause) error
}

// DunningResolver resolves an invoice's active dunning run when the engine
// settles the invoice itself. The collection (processAutoCharge, run by the
// auto-charge sweep and by the collect right after a period close or other
// finalize) marks an invoice paid with no charge when nothing is owed: born
// at zero, covered by credits, or reduced to zero by a credit note. That
// settle does not go through invoice.Service, which resolves dunning on its
// own paths. Without the resolve, a paid invoice keeps an active run: a stale
// badge, and on the run's next due tick dunning.processRun could send a
// dunning email or take the final action (cancel the subscription).
//
// The resolve is idempotent (no active run: no-op), so it runs on every such
// settle. It runs after the commit and is best-effort: a failure is logged
// and never fails the settle. dunning.processRun's check for a paid invoice
// is the durable backstop. REQUIRED (MustValidate); wire via
// SetDunningResolver.
type DunningResolver interface {
	ResolveByInvoice(ctx context.Context, tenantID, invoiceID string, resolution domain.DunningResolution) error
}

// CreditApplier applies customer credits to an invoice before it is charged.
// ApplyToInvoiceAt stamps the ledger's usage entry and the invoice's
// updated_at with at. The engine passes the collection's instant.
type CreditApplier interface {
	ApplyToInvoiceAt(ctx context.Context, tenantID, customerID, invoiceID string, amountCents int64, at time.Time, invoiceNumber ...string) (int64, error)
}

// BillingProfileReader reads customer billing profiles for tax exemption checks.
type BillingProfileReader interface {
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
}

// PaymentReadiness resolves the data the engine needs to decide
// "can we auto-charge this customer's invoice right now?" Two values
// in one call — the Stripe Customer ID (required as the PI customer
// param) plus the Stripe PaymentMethod id of the customer's active
// default card (empty when there's no chargeable default). The same
// resolved PM id is threaded into the charge so the card we gate on is
// the exact card charged — Hardcount is the single source of truth for PM
// selection (we never let Stripe pick). Reads customers.stripe_customer_id
// for the mapping and the default payment_methods row canonically.
type PaymentReadiness interface {
	ResolveForCharge(ctx context.Context, tenantID, customerID string) (stripeCustomerID string, stripePaymentMethodID string, err error)
}

// InvoiceCharger creates a Stripe PaymentIntent for a finalized invoice, with
// no tag on it. A caller that must tag the PaymentIntent calls
// *payment.Stripe's own method: the dunning retrier calls
// ChargeInvoiceForDunningRetry, which sets hardcount_purpose=dunning_retry so
// the webhook does not send a second payment-failed email. So the engine
// package needs no charge options.
//
// hold is the charge hold the caller's claim returned (ADR-127): the charge
// re-checks it right before sending and sends nothing without it.
type InvoiceCharger interface {
	ChargeInvoice(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, stripeCustomerID, stripePaymentMethodID string) (domain.Invoice, error)
}

// SubscriptionReader reads subscription and plan data for billing.
type SubscriptionReader interface {
	// GetDueBilling returns up to limit due active subscriptions of every
	// tenant in ctx's livemode, for the scheduled run (the scheduler calls it
	// once per livemode). Only the billing leader's tick can call it: it
	// needs the billing leader's lease (leader.Fence). exclude is the ids the
	// run (drainDue) already tried. It takes two instants:
	//   - now: a subscription with a saved billing failure is skipped while
	//     it is parked (out of attempts) or its next attempt is after now
	//     (ADR-119);
	//   - dueBy: now less the invoice grace (INVOICE_GRACE_PERIOD, ADR-120);
	//     a subscription is due once its next_billing_at (its period end) is
	//     at or before dueBy, the same instant billSubscription checks.
	GetDueBilling(ctx context.Context, now, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error)
	// GetDueBillingForTenant is GetDueBilling for one tenant, for the
	// operator's run (POST /v1/billing/run). It runs under the tenant's RLS
	// scope, so it never returns another tenant's subscriptions. now and
	// dueBy are as for GetDueBilling: now is what a saved billing failure's
	// next attempt is compared with, and dueBy is now less the invoice grace.
	GetDueBillingForTenant(ctx context.Context, tenantID string, now, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error)
	Get(ctx context.Context, tenantID, id string) (domain.Subscription, error)
	// RecordBillingFailure saves one counted billing failure on a
	// subscription (ADR-119) and reports whether a row was written. Zero rows
	// is normal: the due instant moved, or another run counted this attempt.
	// It writes only the five billing_* columns.
	RecordBillingFailure(ctx context.Context, tenantID, id string, f subscription.BillingFailureWrite) (bool, error)
	// WithTenantTx runs fn in one tenant-scoped transaction, committed when
	// fn returns nil: the period close's transaction (ADR-115). The
	// subscription store opens it because it owns the period columns. The
	// engine runs ClosePeriodTx or FireScheduledCancellationTx as its first
	// statement, then the invoice-number allocation and the invoice insert.
	// So a period close whose PeriodSnapshot is stale (ErrPeriodMoved) rolls
	// back before any invoice exists.
	WithTenantTx(ctx context.Context, tenantID string, fn func(tx *sql.Tx) error) error
	// ClosePeriodTx is THE period writer: one UPDATE that row-locks the
	// subscription and proves `expected` (status, period start,
	// next_billing_at), then re-stamps the period. subscription.ErrPeriodMoved
	// when the snapshot is stale — the caller wrote nothing.
	ClosePeriodTx(ctx context.Context, tx *sql.Tx, tenantID, id string, expected subscription.PeriodSnapshot, periodStart, periodEnd, nextBillingAt time.Time) error
	// ApplyDuePlanChange makes the subscription's scheduled plan change its
	// plan when pending_plan_effective_at <= gate. The close calls it at the
	// boundary, so the closed period bills on the old plan and the next one
	// on the new. It returns the subscription read on its transaction after
	// the change, and the plan it left (empty when no change was due), and
	// queues subscription.pending_change.applied, with applied_at appliedAt,
	// in the same transaction.
	ApplyDuePlanChange(ctx context.Context, tenantID, subscriptionID string, gate, appliedAt time.Time) (subscription.AppliedPlanChange, error)

	// FireScheduledCancellationTx cancels a subscription flagged
	// cancel_at_period_end, on the period close's transaction (ADR-115). One
	// UPDATE sets status canceled and canceled_at = at (the period close's
	// instant), only if the row is active and still matches `expected`'s
	// period start and next_billing_at. It then closes the open billing
	// interval and queues subscription.canceled; the caller inserts the
	// final invoice on the same transaction. A row that no longer matches
	// returns subscription.ErrPeriodMoved, for "period moved" and "already
	// canceled" alike: the period close's snapshot is stale either way. A
	// row that is gone returns errs.ErrNotFound.
	FireScheduledCancellationTx(ctx context.Context, tx *sql.Tx, tenantID, id string, expected subscription.PeriodSnapshot, at time.Time) (domain.Subscription, error)
}

// UsageAggregator reads a customer's usage over [from, to): a window of a
// period close or a cancel, or the span a preview or customer usage
// estimates. Quantities are decimal.Decimal so fractional usage (GPU-hours,
// cached-token ratios) keeps its precision; the engine converts to cents
// when it multiplies by the price.
//   - AggregateClaims splits one meter's events into one bucket per price.
//     Each price is a claim (domain.UsageClaim): an event goes to the first
//     price whose labels (Match) it carries, the prices with the most labels
//     first (ADR-130 §4); an event no price takes is the unclaimed bucket.
//     Each bucket is aggregated under the meter's one aggregation (ADR-130
//     §2). The previews, the live balance and customer usage read every
//     meter this way; the period close and the cancel read every meter not
//     priced by one catch-all price this way.
//   - AggregateForBillingPeriodByAgg is the period close's and the cancel's
//     read for meters priced by one catch-all price (one that takes every
//     event): one query covers all of them for the window, with the same
//     aggregates as AggregateClaims, the `last` tie-break included. So a
//     preview and the invoice agree.
type UsageAggregator interface {
	AggregateForBillingPeriodByAgg(ctx context.Context, tenantID, customerID string, meters map[string]string, from, to time.Time) (map[string]decimal.Decimal, error)
	AggregateClaims(ctx context.Context, tenantID, customerID, meterID, aggregation string, claims []domain.UsageClaim, from, to time.Time) ([]domain.ClaimedUsage, error)
}

// PricingReader reads plans, meters, plan prices and overrides.
type PricingReader interface {
	GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error)
	// GetPlanTx is GetPlan on the caller's transaction (TxTenant).
	GetPlanTx(ctx context.Context, tx *sql.Tx, id string) (domain.Plan, error)
	GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error)
	// PlanPricesAt returns the plan's prices that take part at `at`, each with
	// its version in force then, in claim order (the order an event finds its
	// price: most labels first, domain.ClaimOrder). `at` is the plan's pin:
	// the instant a plan's prices are read at for a period. Every rating path
	// reads prices here (ADR-130 §4). So the period close, the cancel, the
	// previews and the live balance agree, and a price edit saved during a
	// period close cannot mix versions inside one invoice.
	PlanPricesAt(ctx context.Context, tenantID, planID string, at time.Time) ([]domain.PlanPrice, error)
	// GetOverrideAt returns the customer's negotiated price for priceID in
	// force at `at`, the plan's pin (the instant the plan's prices are read at
	// for the period). errs.ErrNotFound means no override: bill the list
	// price. Any other error fails the rating, so a transient database failure
	// never bills the list price.
	GetOverrideAt(ctx context.Context, tenantID, customerID, priceID string, at time.Time) (domain.CustomerPriceOverride, error)
}

// InvoiceWriter creates invoices and line items.
type InvoiceWriter interface {
	// CreateInvoiceWithLineItemsTx inserts an invoice and its line items on
	// the caller's transaction, the one that also changes the subscription
	// (BillOnCreateTx, the period close, the cancel). The caller writes the
	// finalize audit row on the same transaction right after the insert
	// (emitFinalizeAuditTx), so the invoice and its row commit together.
	CreateInvoiceWithLineItemsTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem) (domain.Invoice, error)
	GetInvoice(ctx context.Context, tenantID, id string) (domain.Invoice, error)
	ListLineItems(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceLineItem, error)
	MarkPaid(ctx context.Context, tenantID, id string, stripePaymentIntentID string, paidAt time.Time) (domain.Invoice, error)
	// SetNoPMNotifiedAt stamps the send-once marker for the no-PM setup-link
	// email (ADR-087 follow-up): whoever delivers the email stamps it; the
	// auto-charge sweep checks it so a card-less invoice is emailed exactly
	// once, not once per tick.
	SetNoPMNotifiedAt(ctx context.Context, tenantID, invoiceID string, at time.Time) error
	// SetInvoiceEmailedAt stamps the send-once marker for the invoice email
	// the collector sends when Stripe is not connected for the invoice's mode
	// (ADR-060 amendment 2026-10-30).
	SetInvoiceEmailedAt(ctx context.Context, tenantID, invoiceID string, at time.Time) error
	// ClaimAutoCharge takes the invoice's charge hold (ADR-127), which lets
	// one collector at a time charge it. Its UPDATE re-checks every condition
	// for an auto-charge and refuses while any hold is set. A zero ChargeHold
	// means skip, never charge: another owner holds the invoice, a hold whose
	// charge was lost waits for the stale-hold sweep (payment.Reconciler), or
	// the invoice's state moved on.
	ClaimAutoCharge(ctx context.Context, tenantID, id string) (domain.ChargeHold, error)
	// ReleaseChargeHold clears this owner's hold, matched by its token, on
	// paths that sent no charge. The next tick can then claim the invoice at
	// once, without waiting for the stale-hold sweep (payment.Reconciler).
	ReleaseChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold) error
	// ChargeClaimStateOf says whether ClaimAutoCharge would take the invoice
	// now, and if not, why not, from the claim's own SQL. When a run sent no
	// charge, chargeNotMadeFor uses it to say whether the charge is still
	// owed and why. Nothing gates on it.
	ChargeClaimStateOf(ctx context.Context, tenantID, id string) (domain.ChargeClaimState, error)
	ListAutoChargePending(ctx context.Context, after walk.Key, limit int) ([]domain.Invoice, error)
	// ListFailedWithoutDunningRun lists finalized, still-owed invoices in
	// payment_status 'failed' that have no dunning run, for the
	// dunning_backfill reconciler. SettleFailed starts dunning after its
	// commit, so a crash there, or a StartDunning that failed every retry,
	// leaves such an invoice. olderThan is the cool-off that lets the normal
	// start come first.
	ListFailedWithoutDunningRun(ctx context.Context, olderThan time.Time, limit int) ([]domain.Invoice, error)
	SetAutoChargePending(ctx context.Context, tenantID, id string, pending bool) error
	// SetTaxTransaction persists the upstream provider's tax_transaction
	// reference (Stripe: tx_xxx) after CommitTax succeeds. Required for
	// later reversal when a credit note is issued against the invoice.
	SetTaxTransaction(ctx context.Context, tenantID, id string, taxTransactionID string) error
	// UpdateTaxAtomic re-stamps a draft's tax decision. Used by
	// computeAndPersistInvoiceTax (retry and finalize-time tax) to persist
	// the recomputed line amounts, per-line and invoice-level tax fields
	// atomically. then, when not nil, runs on the same transaction before it
	// commits (a tax retry finalizes there); its error rolls the write back.
	UpdateTaxAtomic(ctx context.Context, tenantID, invoiceID string, update domain.InvoiceTaxRetryUpdate, lineItems []domain.InvoiceLineItem,
		then func(ctx context.Context, tx *sql.Tx, taxed domain.Invoice) error) (domain.Invoice, error)
	// RecordTaxRetryAttempt counts a tax retry whose write was rolled back
	// by its hook (the finalize failed), and sets the next retry time. Only
	// a draft with tax pending is changed.
	RecordTaxRetryAttempt(ctx context.Context, tenantID, invoiceID string, nextRetryAt *time.Time) error
}

// MustValidate panics unless every collaborator field on the Engine is
// wired, naming ALL nil fields in one message. The composition root calls it
// after the last Set* — so a production boot with a missing collaborator
// fails closed at startup instead of silently changing money math at 3am
// (the 2026-07-10 design review found ~10 prod paths whose nil-collaborator
// arms diverge on money).
//
// Why boot-time and not construction-time: the engine and its peer services
// are mutually referential (invoiceSvc needs the engine as tax committer;
// the engine needs the invoice emailer, built on invoiceSvc), so a fully-populated
// construction-time deps struct is not achievable without restructuring the
// services — the setters exist BECAUSE of that cycle. Boot-validate is the
// minimal complete mechanism: same guarantee, no restructuring. Tests that
// construct partial engines deliberately do not call this.
//
// Reflection walks the struct's interface fields so a new collaborator
// cannot be forgotten here (drift-guarded by
// TestMustValidate_CoversEveryCollaborator).
func (e *Engine) MustValidate() {
	v := reflect.ValueOf(e).Elem()
	t := v.Type()
	var missing []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Type.Kind() != reflect.Interface {
			continue // collaborators are interfaces; other fields are settings
		}
		if v.Field(i).IsNil() {
			missing = append(missing, f.Name)
		}
	}
	if len(missing) > 0 {
		panic(fmt.Sprintf("billing.Engine misconfigured — nil collaborators: %s (every field must be wired before serving; see MustValidate doc)", strings.Join(missing, ", ")))
	}
}

func NewEngine(subs SubscriptionReader, usage UsageAggregator, pricing PricingReader, invoices InvoiceWriter, credits CreditApplier, settings SettingsReader, paymentSetups PaymentReadiness, charger InvoiceCharger, clk clock.Clock, profiles ...BillingProfileReader) *Engine {
	if clk == nil {
		clk = clock.Real()
	}
	e := &Engine{subs: subs, usage: usage, pricing: pricing, invoices: invoices, credits: credits, settings: settings, paymentSetups: paymentSetups, charger: charger, clock: clk}
	if len(profiles) > 0 {
		e.profiles = profiles[0]
	}
	return e
}

// TaxProviderResolver returns the Provider implementation for a given
// tenant's settings. Injected into the engine so billing doesn't need to
// know about Stripe keys or the tenant's provider choice directly.
type TaxProviderResolver interface {
	Resolve(ctx context.Context, ts domain.TenantSettings) (tax.Provider, error)
}

// TaxCalculationWriter persists a provider calculation to the
// tax_calculations audit table. Separate interface so engine tests can
// skip persistence without wiring a full postgres store.
//
// LookupCalculationUsableUntil powers the CommitTax expiry guard.
// A Stripe Tax calculation expires (90 days after it is made, the
// expires_at Stripe returns with it) — an operator-finalized draft held
// longer than that fails at commit time and leaves the invoice with
// tax_calculation_id but no tax_transaction_id (i.e. Stripe Tax reporting
// silently broken). Returning the calc's expiry lets CommitTax fail loud
// before calling Stripe so the operator knows to retry tax first. Returns
// errs.ErrNotFound when no row matches; the caller skips the check. Manual
// and none results have no calculation id, so they are never looked up.
type TaxCalculationWriter interface {
	Record(ctx context.Context, tenantID, invoiceID string, req tax.Request, res *tax.Result) (string, error)
	LookupCalculationUsableUntil(ctx context.Context, tenantID, invoiceID, providerRef string) (time.Time, error)
	// LinkInvoice backfills invoice_id on the audit row once the invoice
	// exists. Record runs before the invoice is persisted (invoice_id NULL);
	// CommitTax calls this with the known id so audit joins + the expiry
	// guard's invoice_id filter resolve.
	LinkInvoice(ctx context.Context, tenantID, invoiceID, providerRef string) error
}

// taxCalculationExpiryMargin is how long before a calculation's expiry the
// commit guard stops using it, so one about to expire isn't sent to Stripe
// just to bounce. The expiry itself is the calculation's own: Stripe Tax's
// expires_at, 90 days after it was made (tax.CalculationUsableUntilSQL).
// Operator guidance on expiry: "Retry tax to refresh, then finalize."
const taxCalculationExpiryMargin = time.Hour

// rowBudget bounds one row of a billing tick, with everything it starts: one
// period's close (a call to Stripe Tax, 92s at its limit, the tax's commit, and
// the collect, which sends a charge only with time left for it), one queued
// invoice's collection, or one dunning enrolment. The tick goes on with the next
// row.
const rowBudget = 5 * time.Minute

// commitBudget bounds a tax retry's write, with the finalize that runs inside
// it: one transaction of local statements on a ctx its caller cannot cancel
// (computeAndPersistInvoiceTax). 30s is the limit the same transaction has on
// an API request. Inside a longer run it ends with that run if that is earlier.
const commitBudget = 30 * time.Second

// chargeLimit bounds one card charge of a collect, and settleRoom is what its
// run must have left after it for the settle's transaction. A charge is not
// sent on a run with less than both left.
const (
	chargeLimit = 30 * time.Second
	settleRoom  = 30 * time.Second
)

// errRunEnding is why a run with too little time left did not charge.
var errRunEnding = errors.New("the run is near its end")

// SetTaxProviderResolver wires the per-tenant tax provider resolver. It is
// required: MustValidate refuses to boot without it. Without it a new
// invoice's tax fails (loadTaxSettings) rather than bill zero tax.
func (e *Engine) SetTaxProviderResolver(r TaxProviderResolver) {
	e.taxProviders = r
}

// SetTaxCalculationStore wires the writer of tax_calculations rows. It is
// required: MustValidate refuses to boot without it, and the expiry check
// (CheckTaxCalculationUsable) reads its rows.
func (e *Engine) SetTaxCalculationStore(s TaxCalculationWriter) {
	e.taxCalcStore = s
}

// CommitTax commits the named calculation to a tax_transaction, at the
// provider that made it: a calculation id is a Stripe Tax reference, so the
// commit goes to Stripe Tax whatever provider the tenant has selected since
// (settingsForTaxDocument). Used after invoice finalize to finalize Stripe Tax
// reporting. Returns nil when no resolver or settings reader is wired; an
// error when the tenant's settings can't be loaded or the commit fails. The invoice still
// exists either way, so the caller logs and does not unwind.
//
// On success, the returned upstream transaction id (Stripe: tx_xxx) is
// persisted onto the invoice so a later credit note can issue a tax
// reversal against it. Persistence failures are logged but non-fatal —
// the tax is still committed upstream and the calculation row + Stripe
// dashboard let an operator reconcile manually.
func (e *Engine) CommitTax(ctx context.Context, tenantID, invoiceID, calculationID string) error {
	if e.taxProviders == nil || e.settings == nil {
		return nil
	}
	// Put the tenant on ctx: the Stripe Tax provider finds the tenant's Stripe
	// keys by auth.TenantID(ctx), which a background worker's ctx lacks.
	ctx = auth.WithTenantID(ctx, tenantID)
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("load tenant settings: %w", err)
	}
	provider, err := e.taxProviders.Resolve(ctx, settingsForTaxDocument(ts, calculationID))
	if err != nil {
		return fmt.Errorf("resolve provider: %w", err)
	}
	if provider == nil {
		return nil
	}
	// Expiry guard — shared with the finalize pre-check so the rule that
	// blocks a commit and the rule that blocks a finalize can never drift.
	if err := e.CheckTaxCalculationUsable(ctx, tenantID, invoiceID, calculationID); err != nil {
		return err
	}
	txID, err := provider.Commit(ctx, calculationID, invoiceID)
	if err != nil {
		return err
	}
	if txID != "" {
		// Stripe has committed: save its id also when the row's time is used up.
		saveCtx, cancel := run.Record(ctx)
		defer cancel()
		if err := e.invoices.SetTaxTransaction(saveCtx, tenantID, invoiceID, txID); err != nil {
			slog.Warn("tax: commit succeeded but persisting tax_transaction_id failed",
				"error", err, "tenant_id", tenantID, "invoice_id", invoiceID,
				"tax_transaction_id", txID)
		}
	}
	return nil
}

// CheckTaxCalculationUsable returns an error when the invoice's Stripe Tax
// calculation can no longer be committed. A calculation is valid until its
// expires_at, 90 days after it was made; the check stops
// taxCalculationExpiryMargin before that. Stripe refuses to commit an
// expired calculation ("calculation expired"), and only a fresh one (retry
// tax) fixes it. That error has code tax_calculation_expired.
//
// Callers:
//   - CommitTax, so an expired calculation is never sent to Stripe;
//   - invoice.Service.Finalize, before the invoice leaves draft;
//   - RetryTaxForInvoice, which refreshes only a calculation proven expired.
//
// The finalize check matters most. A commit that fails after finalize does
// not undo the finalize: invoice.Service.RetryPendingTaxCommit commits it
// again later, which works until the calculation expires. Expiry is the one
// failure that retry can never fix: the invoice would be collected with tax
// on its PDF that Stripe never reports. So finalize is refused while the
// invoice is still a draft and "retry tax" still works.
//
// Returns nil when there is nothing to check: the store, resolver or settings
// reader is not wired, there is no calculation, or no tax_calculations row
// matches it. A failed read is an error: a finalize let through on an
// unreadable check could finalize an expired calculation. A refused finalize
// can be retried; a caller that needs "proven expired" checks for the
// tax_calculation_expired code.
func (e *Engine) CheckTaxCalculationUsable(ctx context.Context, tenantID, invoiceID, calculationID string) error {
	if e.taxCalcStore == nil || calculationID == "" || e.taxProviders == nil || e.settings == nil {
		return nil
	}
	ctx = auth.WithTenantID(ctx, tenantID)
	// Resolve the tenant's selected provider. The expiry check applies
	// whatever provider is selected, because the calculation is Stripe Tax's.
	// The resolver never returns a nil provider, so the nil check below only
	// serves a stub resolver in tests.
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("tax expiry guard: read settings: %w", err)
	}
	provider, perr := e.taxProviders.Resolve(ctx, ts)
	if perr != nil {
		return fmt.Errorf("tax expiry guard: resolve provider: %w", perr)
	}
	if provider == nil {
		return nil
	}
	// Backfill invoice_id on the audit row now that the invoice is
	// persisted — Record wrote it during tax application before the
	// invoice existed. The lookup below filters on it, so a failed link
	// would read as "no row" and skip the guard: fail instead.
	if linkErr := e.taxCalcStore.LinkInvoice(ctx, tenantID, invoiceID, calculationID); linkErr != nil {
		return fmt.Errorf("tax expiry guard: link calculation %s to invoice: %w", calculationID, linkErr)
	}
	usableUntil, lookupErr := e.taxCalcStore.LookupCalculationUsableUntil(ctx, tenantID, invoiceID, calculationID)
	if lookupErr == nil {
		// The machine's time, not clock.Now(ctx): the calculation expires at
		// Stripe in real time, and usableUntil is Stripe's own instant.
		if now := time.Now().UTC(); now.After(usableUntil.Add(-taxCalculationExpiryMargin)) { //nolint:forbidigo // wall-clock: the calculation expires at Stripe in real time, not at the action's bound instant
			de := errs.InvalidState(fmt.Sprintf(
				"tax calculation expired (usable until %s) — retry tax to refresh, then finalize",
				usableUntil.UTC().Format(time.RFC3339)))
			// Stable machine code: integrators and the dashboard branch on
			// this, never on the message text.
			return de.WithCode("tax_calculation_expired")
		}
	} else if !errors.Is(lookupErr, errs.ErrNotFound) {
		return fmt.Errorf("tax expiry guard: look up calculation expiry: %w", lookupErr)
	}
	return nil
}

// ReverseTax issues a reversal against a previously committed
// tax_transaction, at the provider that made it: a transaction id is a Stripe
// Tax reference, so the reversal goes to Stripe Tax whatever provider the
// tenant has selected since (settingsForTaxDocument). Called from the void
// path, the credit note issue path and their sweeps. Stripe Tax answers a
// reversal with a transaction id or an error, for a zero-tax transaction too
// (checked in test mode, 2026-11-10). An empty ReversalResult comes back only
// when no resolver is wired or the request names no transaction; a caller
// that holds a committed transaction treats it as a failure.
func (e *Engine) ReverseTax(ctx context.Context, tenantID string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	if e.taxProviders == nil || e.settings == nil {
		return &tax.ReversalResult{}, nil
	}
	// Put the tenant on ctx: the Stripe Tax provider finds the tenant's Stripe
	// keys by auth.TenantID(ctx), which a background worker's ctx lacks.
	ctx = auth.WithTenantID(ctx, tenantID)
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("load tenant settings: %w", err)
	}
	provider, err := e.taxProviders.Resolve(ctx, settingsForTaxDocument(ts, req.OriginalTransactionID))
	if err != nil {
		return nil, fmt.Errorf("resolve provider: %w", err)
	}
	if provider == nil {
		return &tax.ReversalResult{}, nil
	}
	return provider.Reverse(ctx, req)
}

// settingsForTaxDocument makes a commit or a reversal go to the provider that
// made the document, not the one the tenant has selected today. upstreamRef is
// the document's Stripe Tax reference: the calculation to commit, or the
// transaction to reverse. Only Stripe Tax has upstream state (the manual and
// none providers return no reference), so a non-empty one means the document
// is Stripe Tax's, and it is committed and reversed there.
func settingsForTaxDocument(ts domain.TenantSettings, upstreamRef string) domain.TenantSettings {
	if upstreamRef != "" {
		ts.TaxProvider = "stripe_tax"
	}
	return ts
}

// SetNoPaymentMethodNotifier wires the customer-notification dispatcher
// fired when an invoice finalizes without a PaymentSetup ready. See
// the NoPaymentMethodNotifier doc-comment for the full rationale.
func (e *Engine) SetNoPaymentMethodNotifier(n NoPaymentMethodNotifier) {
	e.noPMNotifier = n
}

// SetStripeReadiness wires the Stripe-connected check. The collection
// (processAutoCharge) reads it for every owed invoice whose payment method
// could be read. Not connected, it charges nothing, not even a saved card:
// it emails the invoice and starts no-payment dunning. Connected with no
// card, it sends the card-setup email. See StripeReadiness.
func (e *Engine) SetStripeReadiness(r StripeReadiness) {
	e.stripeReady = r
}

// SetInvoiceEmailer wires the invoice email the collection
// (processAutoCharge) sends for an owed invoice when Stripe is not
// connected, whether or not a card is saved. See InvoiceEmailer.
func (e *Engine) SetInvoiceEmailer(m InvoiceEmailer) {
	e.invoiceEmailer = m
}

// SetDunningStarter wires the dunning enroller. The collection
// (processAutoCharge) uses it to start no-payment dunning for an owed
// invoice with no card, or with Stripe not connected. The invoice then
// reaches the dunning policy's final action (cancel the subscription, write
// off the invoice, or leave both to the operator) instead of only being
// revisited by RetryPendingCharges. EnrollFailedWithoutDunning uses it too.
// See DunningStarter.
func (e *Engine) SetDunningStarter(d DunningStarter) {
	e.dunningStarter = d
}

// SetDunningResolver wires the resolver that closes an invoice's active
// dunning run when the engine's collection marks the invoice paid with no
// charge. See DunningResolver.
func (e *Engine) SetDunningResolver(d DunningResolver) {
	e.dunningResolver = d
}

// SetInvoiceGrace sets INVOICE_GRACE_PERIOD (ADR-120). Usage reaches Hardcount
// some time after it happens, so the two billing runs (the scheduler's
// RunCycle and the operator's POST /v1/billing/run) close a period only once
// the grace has passed after its end. Usage stamped inside the period that
// arrives within the grace is then on the invoice. Unset (0) closes a period
// as soon as it is due.
//
// Other period closes do not wait. An operator acting on one subscription
// closes the ended period now: an immediate cancel, retry-billing, and the
// close of ended periods before any other subscription write
// (subscription.Service.CloseEndedPeriodFirst). Dunning's final cancel does
// wait: it closes through BillDue with the same grace
// (subscription.Service.SetInvoiceGrace).
func (e *Engine) SetInvoiceGrace(d time.Duration) {
	e.invoiceGrace = d
}

// resolveDunningRecovered resolves an invoice's active dunning run as payment
// recovered, after the engine settled the invoice itself (not through
// invoice.Service, which resolves dunning on its own paths). It moves no
// money, and no active run is a no-op. It runs after the settle committed,
// so a failure is logged and never fails the settle; dunning.processRun's
// check for a paid invoice is the durable backstop.
func (e *Engine) resolveDunningRecovered(ctx context.Context, tenantID, invoiceID string) {
	// Resolve the run, with no nil check: dunningResolver is required
	// (MustValidate refuses to boot without it).
	if err := e.dunningResolver.ResolveByInvoice(ctx, tenantID, invoiceID, domain.ResolutionPaymentRecovered); err != nil {
		slog.WarnContext(ctx, "failed to resolve dunning after background credit settle",
			"invoice_id", invoiceID, "error", err)
	}
}

// shouldFireScheduledCancel reports whether the close of the period ending at
// periodEnd, run at now, cancels sub: it is flagged cancel_at_period_end and
// the period has ended. That close still bills the ended period, cancels in
// the same transaction (commitPeriodClose), and skips the next period's
// in-advance base fee (closeBaseFeeLines).
func shouldFireScheduledCancel(sub domain.Subscription, periodEnd, now time.Time) bool {
	return sub.CancelAtPeriodEnd && !periodEnd.After(now)
}

// usageInterval is one [start, end) range in which a meter was on the
// subscription. meterUsageIntervals builds them from the period's plan
// stretches (planStretch: the time in a period the subscription was on one
// plan), the same stretches (periodStretches) the base fee is billed from.
type usageInterval struct {
	start, end time.Time
}

// mergeUsageIntervals collapses overlapping or touching ranges into
// disjoint intervals, sorted by start, so the windows of one plan and meter
// that touch (a plan an earlier release changed away from and back to in one
// period) are rated as one window.
func mergeUsageIntervals(ivs []usageInterval) []usageInterval {
	if len(ivs) == 0 {
		return nil
	}
	sort.Slice(ivs, func(i, j int) bool { return ivs[i].start.Before(ivs[j].start) })
	out := []usageInterval{ivs[0]}
	for _, iv := range ivs[1:] {
		last := &out[len(out)-1]
		// Touching or overlapping intervals merge — covers the
		// boundary-swap case where seg1.end == seg2.start.
		if !iv.start.After(last.end) {
			if iv.end.After(last.end) {
				last.end = iv.end
			}
			continue
		}
		out = append(out, iv)
	}
	return out
}

// usageFloors holds, in coverageEnds, the instants at which another
// subscription of the customer stopped billing each meter
// (domain.MeterCoverageEnd). This subscription's usage window for a meter
// does not start before such an instant inside it (ADR-012).
//
// A period starts at midnight of the day it started (ADR-012), and usage is
// summed per customer and meter, with no subscription key. So a window that
// opens at the period start can reach usage that is not this subscription's.
// rejectMeterOverlap keeps two live subscriptions off one meter. So when
// another subscription stopped billing the meter inside this window, it held
// the meter before this one did, and the usage before that instant is its
// to bill.
type usageFloors struct {
	coverageEnds map[string][]time.Time
}

// start is where a usage window [s, e) for meter mid opens: at s, moved to
// the latest coverage end of another subscription strictly inside the
// window. Strictly before e is what
// keeps an earlier subscription's window whole: a later subscription's
// coverage always ends after the earlier one's window does, so it never
// moves it. The result can be at or past e, an empty window.
func (f usageFloors) start(mid string, s, e time.Time) time.Time {
	for _, t := range f.coverageEnds[mid] {
		if t.After(s) && t.Before(e) {
			s = t
		}
	}
	return s
}

// loadUsageFloors reads sub's usage floors for windows inside [from, to].
// A read failure is returned: a window built without its floor bills usage
// another subscription already billed.
func (e *Engine) loadUsageFloors(ctx context.Context, sub domain.Subscription, from, to time.Time) (usageFloors, error) {
	ends, err := e.intervalSnap.ListCustomerMeterCoverageEnds(ctx, sub.TenantID, sub.CustomerID, sub.ID, from, to)
	if err != nil {
		return usageFloors{}, fmt.Errorf("usage window: other subscriptions' meter coverage: %w", err)
	}
	return floorsOf(ends), nil
}

// floorsOf is the usage floors given the coverage ends read for a
// subscription's window.
func floorsOf(ends []domain.MeterCoverageEnd) usageFloors {
	var f usageFloors
	for _, end := range ends {
		if f.coverageEnds == nil {
			f.coverageEnds = make(map[string][]time.Time)
		}
		f.coverageEnds[end.MeterID] = append(f.coverageEnds[end.MeterID], end.EndsAt)
	}
	return f
}

// meterUsageIntervals returns, per (plan, meter), the windows a period's
// usage is billed over (a window: the span of a period a plan bills a meter
// over). Each plan stretch (the time in the period the subscription was on
// one plan) gives its [start, end] to every meter its plan prices.
// planMeters is read at each plan's pin, the instant a plan's prices are
// read at for the period. So a meter bills only while a plan pricing it was
// on the subscription, each stretch at its own plan's prices (ADR-130 §9).
// Every reader that bills or rates a period's usage calls it, so they cannot
// disagree.
//
// floors moves each window's start first (usageFloors.start) to the latest
// instant strictly inside the window at which another subscription of the
// customer stopped billing the meter: the usage before it is that
// subscription's. A window left empty is dropped. Stretches never
// overlap, so neither do one meter's windows. Callers merge the windows with
// mergeUsageIntervals.
func meterUsageIntervals(stretches []planStretch, planMeters map[string][]string, floors usageFloors) map[planMeter][]usageInterval {
	out := map[planMeter][]usageInterval{}
	for _, st := range stretches {
		for _, mid := range planMeters[st.planID] {
			s := floors.start(mid, st.start, st.end)
			if !st.end.After(s) {
				continue
			}
			k := planMeter{planID: st.planID, meterID: mid}
			out[k] = append(out[k], usageInterval{s, st.end})
		}
	}
	return out
}

// hydrateSegmentPlans reads into plans every plan only a stretch names: a
// plan an earlier release changed away from in the middle of the period. A
// failed read fails the caller: dropping the stretch would leave it off the
// invoice and undercharge the customer.
func (e *Engine) hydrateSegmentPlans(ctx context.Context, sub domain.Subscription, stretches []planStretch, plans map[string]domain.Plan) error {
	for _, st := range stretches {
		if _, ok := plans[st.planID]; ok {
			continue
		}
		pl, err := e.pricing.GetPlan(ctx, sub.TenantID, st.planID)
		if err != nil {
			return fmt.Errorf("get segment plan %s: %w", st.planID, err)
		}
		plans[st.planID] = pl
	}
	return nil
}

// emitBaseSegmentLine appends a base-fee line item for one [start, end]
// segment of an in_arrears period, prorated over the period's cycle
// (domain.CyclePeriod.CycleDays, with the segment's plan's interval): a
// 14-day segment of a 30-day cycle bills 14/30 of the plan's fee. The cycle
// is never shorter than the period, so the segments of a period never bill
// more than one fee.
//
// A segment's days are its two boundaries, each rounded to whole days from
// the period's start, then subtracted. So a period's segments add up to the
// period whatever the change instants. Rounding each segment's own length
// instead can bill 29 or 31 days of a 30-day period: after two mid-day
// changes, one change at an exact half day, or in a period that crosses a DST
// change.
func emitBaseSegmentLine(seg planStretch, plan domain.Plan, period domain.CyclePeriod, currency string, lineItems *[]domain.InvoiceLineItem, subtotal *int64) error {
	segDays := roundDays(seg.end.Sub(period.Start)) - roundDays(seg.start.Sub(period.Start))
	if segDays <= 0 {
		return nil
	}
	period.Interval = plan.BillingInterval
	line, err := baseFeeLine(plan, baseFeeSpan{start: seg.start, end: seg.end, days: segDays, cycleDays: period.CycleDays()}, currency)
	if err != nil {
		return err
	}
	*lineItems = append(*lineItems, line)
	*subtotal, err = addCents(*subtotal, line.AmountCents)
	return err
}

// errPeriodMoved: billOnePeriod wrote NOTHING because its snapshot went stale —
// another closer (a cancel, a sibling close) committed between this close's
// read and its write (ADR-115).
// billSubscription re-reads once and re-plans; a second miss leaves the sub
// to the next fetch.
var errPeriodMoved = errors.New("billing: period moved under this close — nothing written")

// periodCloseOutcome is what commitPeriodClose committed.
type periodCloseOutcome struct {
	inv      domain.Invoice       // zero when no invoice was inserted (nothing to bill)
	canceled *domain.Subscription // set when the scheduled cancel fired
}

// commitPeriodClose commits one period close in one transaction (ADR-115).
// It is the only place a period close commits. Order inside the transaction:
//
//  1. Lock the row and prove the PeriodSnapshot `expected`:
//     FireScheduledCancellationTx when this boundary ends the subscription
//     (shouldFireScheduledCancel), ClosePeriodTx otherwise. It is the first
//     statement, so a period close planned from a stale snapshot fails here,
//     before any insert. One that waits on another period close's row lock
//     re-checks against the row that one committed.
//  2. NextInvoiceNumberTx, after step 1, so a lost race uses up no number.
//  3. CreateInvoiceWithLineItemsTx, then emitFinalizeAuditTx on the same
//     transaction (ADR-090: the invoice and its audit row commit together).
//  4. The subscription.net_negative_usage row for belowZero, when any usage
//     was below zero (net_negative.go), with or without an invoice.
//
// Steps 2 and 3 run only when lines != nil; a period with nothing to bill
// advances without an invoice. No network call runs inside: tax ran before,
// and CommitTax, credits and the charge run after. The invoice store queues
// the invoice's invoice.finalized event on this transaction. Errors:
// subscription.ErrPeriodMoved is returned as errPeriodMoved; any other error,
// a unique violation included, is returned as it is. Either way nothing is
// written.
func (e *Engine) commitPeriodClose(ctx context.Context, sub domain.Subscription, expected subscription.PeriodSnapshot,
	periodStart, periodEnd, nextStart, nextEnd, now time.Time,
	inv domain.Invoice, lines []domain.InvoiceLineItem, belowZero netNegativeUsage) (periodCloseOutcome, error) {
	var out periodCloseOutcome
	err := e.subs.WithTenantTx(ctx, sub.TenantID, func(tx *sql.Tx) error {
		if shouldFireScheduledCancel(sub, periodEnd, now) {
			canceled, err := e.subs.FireScheduledCancellationTx(ctx, tx, sub.TenantID, sub.ID, expected, now)
			if err != nil {
				return err
			}
			out.canceled = &canceled
		} else if err := e.subs.ClosePeriodTx(ctx, tx, sub.TenantID, sub.ID, expected, nextStart, nextEnd, nextEnd); err != nil {
			return err
		}

		if lines == nil {
			return e.noteNetNegativeTx(ctx, tx, sub, belowZero, domain.BillingReasonSubscriptionCycle, periodStart, periodEnd, domain.Invoice{})
		}
		num, err := e.settings.NextInvoiceNumberTx(ctx, tx, sub.TenantID)
		if err != nil {
			return fmt.Errorf("allocate invoice number: %w", err)
		}
		inv.InvoiceNumber = num
		created, err := e.invoices.CreateInvoiceWithLineItemsTx(ctx, tx, sub.TenantID, inv, lines)
		if err != nil {
			return err
		}
		// Write the finalize audit row on the period close's transaction
		// (ADR-090 shared fate): a finalized invoice cannot exist without it.
		if err := e.emitFinalizeAuditTx(ctx, tx, created); err != nil {
			return err
		}
		if err := e.noteNetNegativeTx(ctx, tx, sub, belowZero, domain.BillingReasonSubscriptionCycle, periodStart, periodEnd, created); err != nil {
			return err
		}
		out.inv = created
		return nil
	})
	if errors.Is(err, subscription.ErrPeriodMoved) {
		slog.InfoContext(ctx, "billing period moved under this close — nothing written; re-reading",
			"subscription_id", sub.ID, "tenant_id", sub.TenantID,
			"period_start", periodStart, "period_end", periodEnd)
		return periodCloseOutcome{}, errPeriodMoved
	}
	return out, err
}

// afterScheduledCancel runs after a period close that fired a scheduled
// cancel has committed: it logs the cancel and writes the AuditActionCancel
// row with canceled_by "schedule". An operator's cancel and a portal cancel
// write the same action, so the subscription's activity timeline shows the
// cancel after "Cancellation scheduled" whichever way it happened.
// canceled_by matches the field on the outbound webhook. The
// subscription.canceled event itself was queued on the period close's
// transaction by FireScheduledCancellationTx.
func (e *Engine) afterScheduledCancel(ctx context.Context, sub, canceled domain.Subscription, now time.Time) {
	slog.Info("scheduled cancel fired",
		"subscription_id", sub.ID,
		"tenant_id", sub.TenantID,
		"canceled_at", now.UTC(),
	)
	if e.auditLogger != nil {
		_ = e.auditLogger.Log(ctx, sub.TenantID, domain.AuditActionCancel, "subscription", canceled.ID, canceled.Code, map[string]any{
			"canceled_by": "schedule",
			"customer_id": canceled.CustomerID,
		})
	}
}

// TaxApplication is the invoice-level tax summary returned by
// ApplyTaxToLineItems. The line items passed in are mutated in place with
// per-line TaxRateBP, TaxAmountCents, Jurisdiction, TaxCode, and
// TotalAmountCents so caller-side sums reconcile to TaxAmountCents.
//
// SubtotalCents and DiscountCents are the net (ex-tax) values the caller
// should persist to invoice.SubtotalCents / invoice.DiscountCents. In
// tax-exclusive mode they are the caller's subtotal and 0. In tax-inclusive
// mode the provider carves tax out of the gross line amounts and the engine
// rewrites lineItems[i].AmountCents to the net value so the invariant
// SubtotalCents - DiscountCents + TaxAmountCents = customer payment holds.
//
// TaxProvider / TaxCalculationID / TaxReverseCharge / TaxExemptReason are
// the durable audit snapshot stamped onto the invoice header.
//
// TaxStatus signals whether the calculation succeeded (ok) or was deferred
// because the provider failed under a block-on-failure policy (pending).
// Pending invoices are persisted without tax amounts and are blocked from
// finalize until a retry worker completes the calculation.
type TaxApplication struct {
	// TaxFacts: the shared 13-field calculation bundle (see
	// domain/tax_facts.go) — writers copy it onto invoices as ONE struct
	// assignment instead of 13 hand-mirrored fields.
	domain.TaxFacts
	SubtotalCents int64
	DiscountCents int64
	// TaxInclusive is the pricing terms applyTax was given: for a new
	// invoice, the tenant's setting in the same read that priced it; for a
	// stored invoice, its own TaxInclusive. Set before the provider is
	// called, so an invoice whose tax is left pending records it too. A new
	// invoice's writer copies it onto the invoice; on a stored invoice it is
	// never written back.
	TaxInclusive bool
}

// displayTaxRate picks the rate to persist as invoice-level invoices.tax_rate.
// When every taxed line shares one rate (the common single-jurisdiction case)
// that statutory rate is authoritative — it is the real rate the customer was
// charged and what an auditor expects to read on the invoice. Only when lines
// carry genuinely different rates (a multi-jurisdiction invoice, where no
// single statutory rate exists) do we fall back to the blended effective rate
// (tax ÷ subtotal). Untaxed/exempt lines (TaxAmountCents == 0) are skipped so
// a mix of taxed + exempt lines still counts as single-rate.
//
// This unifies stripe_tax with the manual provider, which already reports its
// configured statutory rate as the effective rate. Stripe computes effective
// as tax÷subtotal, so a $100 NYC invoice would otherwise store 8.88 (888÷10000)
// instead of the 8.8750 its line items carry — a display/audit defect, never a
// mischarge (the amount is always Stripe's verbatim figure). See ADR-047.
func displayTaxRate(lines []tax.ResultLine, effectiveRate float64) float64 {
	rate := -1.0
	for _, l := range lines {
		if l.TaxAmountCents == 0 {
			continue
		}
		switch {
		case rate < 0:
			rate = l.TaxRate
		case math.Abs(l.TaxRate-rate) > 1e-9:
			return effectiveRate // genuinely mixed rates → blended effective
		}
	}
	if rate <= 0 {
		return effectiveRate // no taxed line carried a positive rate
	}
	return rate
}

// domesticReverseCharge reports whether a reverse_charge customer sits in the
// seller's own registration country — a likely-wrong override, since reverse
// charge applies only to CROSS-BORDER B2B (the buyer self-accounts in their own
// country; a buyer in the seller's country is taxed normally). Returns false
// when the status isn't reverse_charge or when either country is unknown (can't
// judge). Case- and whitespace-insensitive. CompanyCountry is a single-
// registration proxy (ADR-052), so this is a best-effort home-country signal,
// not full multi-registration enforcement.
func domesticReverseCharge(status domain.CustomerTaxStatus, customerCountry, registrationCountry string) bool {
	if status != domain.TaxStatusReverseCharge {
		return false
	}
	c := strings.TrimSpace(customerCountry)
	r := strings.TrimSpace(registrationCountry)
	if c == "" || r == "" {
		return false
	}
	return strings.EqualFold(c, r)
}

// ApplyTaxToLineItems resolves the tenant's configured tax provider, calls
// Calculate, and stamps the per-line + invoice-level results back onto the
// supplied domain types. Used by the period close, the day-1 invoice
// (BillOnCreateTx) and the cancel's final invoice, so every invoice shape
// carries the same audit snapshot.
//
// Flow:
//  1. Load tenant settings + customer billing profile.
//  2. Resolve the Provider (NoneProvider / ManualProvider / StripeTaxProvider).
//  3. Build a tax.Request from the line items, billing profile, and plan-level
//     tax codes collected by the caller via InvoiceLineItem.TaxCode.
//  4. Call Provider.Calculate; on a provider error, DEFER the invoice — persist
//     it with tax_status=pending (placeholder zero-tax lines) + a classified
//     pending reason, and leave finalize blocked until a retry worker re-runs
//     calculation. Never silently charges zero tax (ADR-041).
//  5. Mutate line items in place with the per-line results. In inclusive
//     mode the provider returns carved net amounts; the engine rewrites
//     AmountCents to that net value so Subtotal - Discount + Tax == gross.
//  6. Persist the calculation to tax_calculations for durable audit.
//
// A zero subtotal is taxed like any other: the provider is called and each
// line it returns is stamped.
//
// discount must be 0: an invoice has no discount of its own, and the
// providers tax the whole line amounts.
func (e *Engine) ApplyTaxToLineItems(ctx context.Context, tenantID, customerID, currency string, subtotal, discount int64, lineItems []domain.InvoiceLineItem) (TaxApplication, error) {
	if discount != 0 {
		return TaxApplication{}, fmt.Errorf("tax: an invoice discount (%d) is not supported", discount)
	}
	ctx, ts, err := e.loadTaxSettings(ctx, tenantID)
	if err != nil {
		return TaxApplication{}, err
	}
	return e.applyTax(ctx, ts, ts.TaxInclusive, tenantID, customerID, currency, subtotal, lineItems)
}

// loadTaxSettings checks the tax wiring, puts the tenant on ctx and reads
// the tenant's settings: the provider, the tax name and the failure policy.
// Whether prices include tax is read from them only for a new invoice
// (ApplyTaxToLineItems); a stored invoice's own TaxInclusive decides its
// terms (computeAndPersistInvoiceTax).
func (e *Engine) loadTaxSettings(ctx context.Context, tenantID string) (context.Context, domain.TenantSettings, error) {
	// Wiring is required, not optional. Tests that don't need tax
	// must wire NoneProvider explicitly (e.NewResolver(nil) +
	// e.SetTaxProviderResolver) — the previous silent zero-tax
	// fallback masked misconfiguration in production. Fail loudly
	// here so the caller sees the misconfiguration in the log
	// instead of getting a $0-tax invoice.
	if e.taxProviders == nil {
		return ctx, domain.TenantSettings{}, fmt.Errorf("tax provider resolver not wired (call SetTaxProviderResolver)")
	}
	if e.settings == nil {
		return ctx, domain.TenantSettings{}, fmt.Errorf("settings store not wired")
	}

	// Put tenant_id on ctx before resolving the provider. The
	// StripeTaxProvider's clientForCtx reads auth.TenantID(ctx) to find the
	// tenant's Stripe keys, and a background worker's ctx (the scheduler
	// tick) has no tenant. Without it a worker's tax call finds no Stripe
	// client even when the keys exist.
	// A request's ctx already carries the tenant (the auth middleware).
	ctx = auth.WithTenantID(ctx, tenantID)

	// SettingsStore.Get synthesizes Hardcount defaults on miss
	// (tenant.DefaultSettings) — this Get returns a real error
	// only on a true DB failure, never on missing-row. Bootstrap
	// always creates the settings row, so missing-row is itself
	// rare.
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return ctx, domain.TenantSettings{}, fmt.Errorf("load tenant settings: %w", err)
	}
	return ctx, ts, nil
}

// applyTax is ApplyTaxToLineItems after the settings read: ctx carries the
// tenant, and ts is the tenant's settings. inclusive is whether these prices
// include tax: for a new invoice, the setting it is priced under; for a stored
// invoice, its own TaxInclusive. The provider request and the net-sum check
// read it, never ts.TaxInclusive.
func (e *Engine) applyTax(ctx context.Context, ts domain.TenantSettings, inclusive bool, tenantID, customerID, currency string, subtotal int64, lineItems []domain.InvoiceLineItem) (TaxApplication, error) {
	// Every invoice with priced lines passes here, so this is where its
	// amounts are held to int64 cents: when the lines' sizes sum inside
	// int64, no sum of them wraps, whatever the caller or the steps below
	// add up. (The callers' own sums are checked too.)
	if err := checkLineAmountsFit(lineItems); err != nil {
		return TaxApplication{}, err
	}
	subtotal, err := commitInvoiceSubtotal(lineItems, subtotal)
	if err != nil {
		return TaxApplication{}, err
	}
	app := TaxApplication{
		SubtotalCents: subtotal,
		TaxFacts:      domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK},
		TaxInclusive:  inclusive,
	}
	app.TaxName = ts.TaxName

	// The resolver fails loud (ADR-041): tax_provider=stripe_tax with no
	// wired client, or an unrecognized provider string, returns an error
	// rather than silently substituting manual/none. A Resolve error aborts
	// invoice creation here — surfacing the misconfiguration instead of
	// emitting a wrong-tax invoice.
	provider, err := e.taxProviders.Resolve(ctx, ts)
	if err != nil {
		return TaxApplication{}, refuse(refusalTaxProvider, fmt.Errorf("resolve tax provider: %w", err))
	}
	app.TaxProvider = provider.Name()
	commitReason := commitLineTaxReason(provider.Name())

	var profile domain.CustomerBillingProfile
	if e.profiles != nil && customerID != "" {
		bp, err := e.profiles.GetBillingProfile(ctx, tenantID, customerID)
		switch {
		case err == nil:
			profile = bp
			app.TaxCountry = bp.Country
			app.TaxID = bp.TaxID
		case errors.Is(err, errs.ErrNotFound):
			// No billing profile: calculate tax with an empty profile.
		default:
			// Any other read error fails the tax. An empty profile would
			// compute and commit tax without the customer's exemption,
			// reverse-charge status, address and tax ID.
			return TaxApplication{}, fmt.Errorf("get billing profile for tax: %w", err)
		}
	}

	// Log a warning, without blocking, when a reverse_charge customer is in
	// the seller's own registration country. Reverse charge applies only to
	// cross-border B2B; a buyer in the seller's country is taxed normally.
	//   - Not blocked: the operator's explicit status is honored, like an
	//     exempt status. On the manual and none providers it is the only way
	//     to reverse-charge.
	//   - Logged: the status zero-rates a sale that should be taxed.
	// For a standard customer the tax engine makes the cross-border decision
	// (Stripe applies reverse charge from the tax ID and the jurisdictions;
	// ADR-052). No-op when either country is unknown. CompanyCountry stands in
	// for a single registration country, so this is a best-effort check.
	if domesticReverseCharge(profile.TaxStatus, profile.Country, ts.CompanyCountry) {
		slog.WarnContext(ctx, "tax: domestic reverse charge — buyer is in the seller's registration country, so reverse charge does not apply; invoice zero-rated on the operator's explicit override. Verify this customer's tax status (reverse charge is cross-border B2B only).",
			"tenant_id", tenantID, "customer_id", customerID,
			"customer_country", profile.Country, "registration_country", ts.CompanyCountry)
	}

	onFailure := ts.TaxOnFailure
	if onFailure == "" {
		onFailure = tax.OnFailureBlock
	}

	// Fold each negative line into a positive line before the provider call:
	// Stripe Tax answers a negative line with a 400, and the manual provider
	// clamps it to zero, which corrupts the per-line split. The tax retry
	// paths pass the stored lines, and a split proration invoice (ADR-048)
	// made before #1943 and left a draft with tax pending stores a negative
	// credit line. Folding sends the same net lines the
	// invoice's create path sent; lineGroups maps the results back. No-op
	// when no line is negative.
	reqLines, lineGroups, err := collapseTaxRequestLines(lineItems, ts.DefaultProductTaxCode)
	if err != nil {
		return TaxApplication{}, err
	}

	// Stamp the commit lines untaxed and return, without asking the provider,
	// when the request is empty but the invoice is not. Every line but a
	// commit line reaches the request, so then every line is a commit line:
	// it sells prepaid credit, an advance payment with nothing to tax
	// (ADR-078 amendment 2026-10-19). Not asking the provider means:
	//   - a provider outage cannot leave the invoice's tax pending;
	//   - the customer's exemption or reverse-charge status is not printed
	//     on a sale that is untaxed for another reason.
	if len(reqLines) == 0 && len(lineItems) > 0 {
		for i := range lineItems {
			if lineItems[i].IsCommitLine() {
				stampUntaxedCommitLine(&lineItems[i], commitReason)
			}
		}
		return app, nil
	}

	req := tax.Request{
		Currency: currency,
		CustomerAddress: tax.Address{
			Line1:      profile.AddressLine1,
			Line2:      profile.AddressLine2,
			City:       profile.City,
			State:      profile.State,
			PostalCode: profile.PostalCode,
			Country:    profile.Country,
		},
		CustomerTaxID:        profile.TaxID,
		CustomerTaxIDType:    profile.TaxIDType,
		CustomerStatus:       profile.TaxStatus,
		CustomerExemptReason: profile.TaxExemptReason,
		TaxInclusive:         inclusive,
		DefaultTaxCode:       ts.DefaultProductTaxCode,
		OnFailure:            onFailure,
		LineItems:            reqLines,
	}

	res, err := provider.Calculate(ctx, req)
	if err != nil {
		// Defer the invoice's tax when the provider fails: zero the tax on
		// every line but the commit lines (stamped untaxed) and mark the tax
		// pending. Under tax.OnFailureBlock, the only on-failure policy, the
		// provider returns an error rather than a guessed tax, so no invoice
		// is charged a wrong tax. A pending invoice stays a draft and cannot
		// be finalized while its tax is pending. The tax retry calculates
		// again: it finalizes an engine-made draft in the same transaction;
		// an operator's draft stays a draft for the operator to finalize.
		slog.Warn("tax: provider calculation failed, deferring invoice",
			"error", err, "tenant_id", tenantID, "provider", provider.Name())
		for i := range lineItems {
			if lineItems[i].IsCommitLine() {
				stampUntaxedCommitLine(&lineItems[i], commitReason)
				continue
			}
			lineItems[i].TaxRate = 0
			lineItems[i].TaxAmountCents = 0
			lineItems[i].TotalAmountCents = lineItems[i].AmountCents
		}
		app.TaxStatus = domain.InvoiceTaxPending
		// Classify the provider error into a typed taxonomy so the
		// dashboard banner and webhook consumers can branch on cause
		// (customer-data fix vs provider-outage retry). The pending
		// reason is the cleaned upstream message (Stripe Tax JSON
		// envelope unwrapped) — preserved verbatim in tax_calculations
		// for diagnostic depth.
		app.TaxErrorCode = string(tax.Classify(err))
		app.TaxPendingReason = errs.Clip(tax.CleanMessage(err.Error()), 500)
		// Stamp tax_deferred_at with the instant bound on ctx (the request's,
		// or the billing run's row's). The nil-clock branch serves unit tests
		// that build an Engine without a Clock; production always wires one.
		var deferredAt time.Time
		if e.clock != nil {
			deferredAt = e.clock.Now(ctx)
		} else {
			deferredAt = clock.Now(ctx)
		}
		app.TaxDeferredAt = &deferredAt
		// Persist the failed attempt so operators can see why. Uses a nil
		// result — the store's RecordFromResult handles that by marking the
		// provider "none" with the marshaled request as audit material.
		if e.taxCalcStore != nil {
			if _, perr := e.taxCalcStore.Record(ctx, tenantID, "", req, nil); perr != nil {
				slog.Warn("tax: failed to persist deferred tax_calculations row",
					"error", perr, "tenant_id", tenantID)
			}
		}
		return app, nil
	}

	app.TaxAmountCents = res.TotalTaxCents
	app.TaxRate = displayTaxRate(res.Lines, res.EffectiveRate)
	if res.TaxName != "" {
		app.TaxName = res.TaxName
	}
	if res.TaxCountry != "" {
		app.TaxCountry = res.TaxCountry
	}
	app.TaxCalculationID = res.CalculationID
	app.TaxReverseCharge = res.ReverseCharge
	app.TaxExemptReason = res.ExemptReason

	// Apply per-line results. expandTaxResultLines returns one entry per
	// original line item (collapsed groups re-partitioned by the ADR-048
	// split rule); with no negative lines it is the provider's positional
	// result unchanged. An empty Ref marks a line the provider never
	// produced — leave that line item untouched, as the positional loop
	// always has. A commit line was never sent: it is stamped untaxed, and
	// its price counts toward the net subtotal as it stands.
	expanded, err := expandTaxResultLines(res.Lines, lineGroups, lineItems)
	if err != nil {
		return TaxApplication{}, err
	}
	var netSubtotalSum int64
	for i := range lineItems {
		if lineItems[i].IsCommitLine() {
			stampUntaxedCommitLine(&lineItems[i], commitReason)
			if netSubtotalSum, err = addCents(netSubtotalSum, lineItems[i].AmountCents); err != nil {
				return TaxApplication{}, fmt.Errorf("invoice net subtotal: %w", err)
			}
			continue
		}
		if i >= len(expanded) {
			break
		}
		rl := expanded[i]
		if rl.Ref == "" {
			continue
		}
		net := rl.NetAmountCents
		lineItems[i].AmountCents = net
		lineItems[i].TaxRate = rl.TaxRate
		lineItems[i].TaxAmountCents = rl.TaxAmountCents
		lineItems[i].TaxJurisdiction = rl.Jurisdiction
		lineItems[i].TaxCode = rl.TaxCode
		lineItems[i].TaxabilityReason = rl.TaxabilityReason
		total, ok := addCentsSigned(net, rl.TaxAmountCents)
		if !ok {
			return TaxApplication{}, fmt.Errorf("line %d total with tax: %w", i, domain.ErrAmountOverflow)
		}
		lineItems[i].TotalAmountCents = total
		if netSubtotalSum, err = addCents(netSubtotalSum, net); err != nil {
			return TaxApplication{}, fmt.Errorf("invoice net subtotal: %w", err)
		}
	}

	// Inclusive mode: the provider returned net line amounts; rewrite
	// subtotal/discount to net units so the invoice invariant holds.
	if inclusive && netSubtotalSum != subtotal {
		app.SubtotalCents = netSubtotalSum
		// Set the discount to netSubtotalSum + tax - subtotal, so the total
		// (netSubtotalSum - discount + tax) equals the gross subtotal the
		// customer pays. It is 0 when the provider's line taxes add up to its
		// total, as the manual provider's do. A negative result is clamped
		// to 0, and the total is then below the gross.
		netWithTax, err := addCents(netSubtotalSum, res.TotalTaxCents)
		if err != nil {
			return TaxApplication{}, fmt.Errorf("invoice net with tax: %w", err)
		}
		netDiscount, err := subCents(netWithTax, subtotal)
		if err != nil {
			return TaxApplication{}, fmt.Errorf("invoice discount: %w", err)
		}
		app.DiscountCents = max(netDiscount, 0)
	}
	// The invoice total (subtotal − discount + tax) must fit too; callers
	// work it out unchecked from these three.
	if net, ok := addCentsSigned(app.SubtotalCents, -app.DiscountCents); !ok {
		return TaxApplication{}, fmt.Errorf("invoice total: %w", domain.ErrAmountOverflow)
	} else if _, ok := addCentsSigned(net, app.TaxAmountCents); !ok {
		return TaxApplication{}, fmt.Errorf("invoice total with tax: %w", domain.ErrAmountOverflow)
	}

	if e.taxCalcStore != nil {
		if _, err := e.taxCalcStore.Record(ctx, tenantID, "", req, res); err != nil {
			// Fail when the result has a calculation id to commit. The expiry
			// check (CheckTaxCalculationUsable) reads this row; with no row it
			// passes, and a calculation too old to commit could be finalized.
			// Manual and none results have no calculation id and nothing reads
			// their row, so a failed write there is only logged.
			if res.CalculationID != "" {
				return TaxApplication{}, fmt.Errorf("persist tax calculation %s: %w", res.CalculationID, err)
			}
			slog.Warn("tax: failed to persist tax_calculations row",
				"error", err, "tenant_id", tenantID, "provider", provider.Name())
		}
	}

	return app, nil
}

// errStillDue is the failure drainDue reports for a subscription it billed
// without error in this run that came back due on a later page.
// billSubscription returns cleanly while the sub is still due only when a
// concurrent change raced it:
//   - another writer (a period close or a cancel) committed its period first,
//     twice in a row (errPeriodMoved);
//   - a cancel was rescheduled while it fired.
//
// The drain does not bill a sub twice in one run, so it reports the sub. It is
// saved as a failure that counts toward the sub's attempts (ADR-119), so the
// retry comes after the first wait in billRetryWaits, not on the next run. A
// real race costs that one 15 minute wait, and the next clean bill voids the
// record. A sub that makes no progress on any attempt is parked: no run
// attempts it again until an operator retries it or its due work changes.
var errStillDue = refuse(refusalNoProgress, errors.New("still due after a clean billing attempt: the subscription changed concurrently or made no progress"))

// dueFetch returns up to limit due subscriptions, oldest first, leaving out
// the ids in exclude.
type dueFetch func(ctx context.Context, exclude []string, limit int) ([]domain.Subscription, error)

// drainDue bills page after page of due subscriptions until a page comes back
// empty. Both billing runs use it: the scheduler tick (RunCycle) and the
// operator's POST /v1/billing/run (RunCycleForTenant).
//
// Each sub is attempted at most once per call. A sub still due after its
// attempt (it failed, or errStillDue) goes into exclude, and later pages skip
// it. Otherwise a sub that keeps failing stays first in the oldest-first
// order and comes back on every page, and the subs behind it wait.
//
// A failed attempt is also saved on the subscription (attemptSub, ADR-119).
// fetch's due query (GetDueBilling, GetDueBillingForTenant) then skips it
// until its next attempt is due, or, once it is parked (out of attempts),
// until an operator retries it or its due work changes. The exclude list
// still covers the failures that are not saved: an interrupted run, a
// transient database error, a failed save.
//
// The loop ends because every sub on a page is either attempted for the
// first time or put in exclude. A new branch must do one of the two, or the
// next page returns the same sub forever.
//
// onPage, if set, runs after every page. The scheduler records there that it
// is alive, because one tick can run for hours.
//
// The run uses the engine's invoice grace (INVOICE_GRACE_PERIOD, ADR-120)
// and passes it to billSubscription, whose checks must use the same grace as
// fetch's query.
//
// A sub whose attempt panics is handled like one that failed: attemptSub has
// saved the failure, and the sub goes into exclude and failures. The drain
// bills the rest and raises the first panic again when it returns, so the
// caller still sees it (the scheduler's tick ends as panicked; the operator's
// run answers 500). One panicking sub never stops the subs after it.
func (e *Engine) drainDue(ctx context.Context, batchSize int, fetch dueFetch, onPage func(), limit time.Duration, logArgs ...any) (int, []SubBillError) {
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
			// Stop here when ctx ends mid-page (shutdown, a lost leader lease,
			// or, for the operator's run, the end of the request). Billing the
			// rest would only fail each sub with the same ctx error.
			if err := ctx.Err(); err != nil {
				failures = append(failures, SubBillError{Err: fmt.Errorf("billing run ctx done: %w", err)})
				panics.Repanic()
				return generated, failures
			}
			// Bind this row's one instant on rowCtx (see the clock package's
			// doc). The run's ctx carries none, so each row reads the server's
			// clock once, and every write of the row that reads ctx's instant
			// uses it. The period close itself is dated at next_billing_at
			// (billOnePeriod), and a charge's result when it arrives
			// (clock.AtArrival).
			rowCtx := clock.EnsureEffectiveNow(ctx, e.clock)
			if attempted[sub.ID] {
				exclude = append(exclude, sub.ID)
				// Report the sub as still due, saved against this page's row:
				// the latest read of a sub attempted cleanly in this run.
				e.reportBillFailure(rowCtx, sub, 0, errStillDue, logArgs...)
				failures = append(failures, SubBillError{SubscriptionID: sub.ID, Err: errStillDue})
				continue
			}
			attempted[sub.ID] = true
			// errBillPanic stays when attemptSub panics: the assignment
			// below never happens.
			n, err := 0, errBillPanic
			func() {
				defer panics.Guard(append([]any{"subscription_id", sub.ID, "tenant_id", sub.TenantID}, logArgs...)...)
				n, err = e.attemptSub(rowCtx, sub, e.invoiceGrace, limit, logArgs...)
			}()
			generated += n
			if errors.Is(err, errBillingGated) {
				// Leave the sub out of the rest of the run, without a failure:
				// its saved billing failure is still waiting or parked (out of
				// attempts), so nothing was attempted. If that record is cleared while this
				// run is still draining, the next run attempts it.
				exclude = append(exclude, sub.ID)
				continue
			}
			if err != nil {
				exclude = append(exclude, sub.ID)
				failures = append(failures, SubBillError{SubscriptionID: sub.ID, Err: err})
			}
		}
		if onPage != nil {
			onPage()
		}
	}
}

// subBillErrors flattens SubBillErrors for the []error callers.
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

// SubBillError pairs a subscription that failed to bill with its cause. The
// cause is logged in full on the server. The API caller gets only its own
// subscription id in a fixed message (RunErrSubscription): raw pq constraint
// names and Stripe error text must never reach the response body.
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

// RunCycleForTenant is the operator's billing run (POST /v1/billing/run): it
// bills the due subscriptions of one tenant. GetDueBillingForTenant reads
// them in a transaction scoped to that tenant by row-level security, so the
// run can never bill or see another tenant. RunCycle, which covers every
// tenant, is for the scheduler's tick only: its due query (GetDueBilling)
// needs the billing leader's lease.
//
// A failing sub is handled as in the scheduler's run (ADR-119): a sub waiting
// for its next attempt, or parked (out of attempts), is skipped, and a failed
// attempt is saved and counted. So a scripted run cannot use up a sub's
// attempts. To retry one sub, use POST /v1/subscriptions/{id}/retry-billing.
//
// It also waits for the invoice grace, as the scheduler's run does
// (ADR-120). Without the wait, one call would close every period still
// inside its grace, and the usage still arriving would miss its invoice.
func (e *Engine) RunCycleForTenant(ctx context.Context, tenantID string, batchSize int) (int, []SubBillError) {
	ctx, span := telemetry.Tracer("billing").Start(ctx, "billing.RunCycleForTenant",
		trace.WithAttributes(
			attribute.String("tenant_id", tenantID),
			attribute.Int("batch_size", batchSize),
		),
	)
	defer span.End()

	// Anchor the whole run at one instant so a sub billed early can't re-qualify
	// under a later "now" within the same call.
	now := e.clock.Now(ctx)
	dueBy := now.Add(-e.invoiceGrace)
	fetch := func(ctx context.Context, exclude []string, limit int) ([]domain.Subscription, error) {
		return e.subs.GetDueBillingForTenant(ctx, tenantID, now, dueBy, exclude, limit)
	}
	generated, failures := e.drainDue(ctx, batchSize, fetch, nil, rowBudget, "run", "manual")

	span.SetAttributes(attribute.Int("generated", generated))
	return generated, failures
}

// RunCycle is the scheduler's billing run: it bills every sub that is due,
// across all tenants in ctx's livemode, before returning. It drains page
// after page of batchSize subs in one tick; one page per tick would leave a
// busy billing day's subs waiting days for their invoices.
//
// "Due" leaves out a sub whose billing is failing and is either waiting for
// its next attempt or parked (out of attempts; ADR-119). Those are counted by
// hardcount_billing_failing_subscriptions, not attempted here.
//
// "Due" also waits for the invoice grace (ADR-120): a period is closed once
// INVOICE_GRACE_PERIOD has passed after its end, so usage that arrives in
// that time is on its invoice. A failing sub's next attempt is still
// compared with now, not with now less the grace.
//
// onPage runs after each page; the scheduler passes its liveness stamp.
// Returns the invoices generated and the per-sub errors.
func (e *Engine) RunCycle(ctx context.Context, batchSize int, onPage func()) (int, []error) {
	return e.runCycle(ctx, batchSize, onPage, rowBudget)
}

// runCycle is RunCycle with each period's close limited to limit.
func (e *Engine) runCycle(ctx context.Context, batchSize int, onPage func(), limit time.Duration) (int, []error) {
	ctx, span := telemetry.Tracer("billing").Start(ctx, "billing.RunCycle",
		trace.WithAttributes(attribute.Int("batch_size", batchSize)),
	)
	defer span.End()

	// Read now once for the whole run, as RunCycleForTenant does, and give it
	// to every due query: a sub that falls due a few minutes into a long
	// drain waits for the next tick instead of extending this one.
	now := e.clock.Now(ctx)
	dueBy := now.Add(-e.invoiceGrace)
	fetch := func(ctx context.Context, exclude []string, limit int) ([]domain.Subscription, error) {
		return e.subs.GetDueBilling(ctx, now, dueBy, exclude, limit)
	}
	generated, failures := e.drainDue(ctx, batchSize, fetch, onPage, limit, "run", "scheduled")

	span.SetAttributes(attribute.Int("generated", generated))
	if len(failures) > 0 {
		span.SetStatus(codes.Error, "subscriptions failed to bill")
	}
	if generated > 0 || len(failures) > 0 {
		slog.Info("billing cycle complete", "generated", generated, "errors", len(failures))
	}
	return generated, subBillErrors(failures)
}

// maxPeriodsPerSubPerCall caps how many periods billSubscription
// will generate for a single sub in one call. The cap is a safety
// guard against a billOnePeriod bug that fails to advance
// next_billing_at — without it the period loop would spin forever.
//
// 10000 covers any realistic catch-up after downtime: 833 years of
// monthly billing, 27 years of daily.
const maxPeriodsPerSubPerCall = 10000

// billSubscription bills sub's ended periods, one billOnePeriod call per
// period, until next_billing_at is no longer due. A sub usually needs one
// call; after downtime it bills every missed period here.
//
// next_billing_at is due once grace has passed after it, at the instant
// bound on ctx (a run's row, a request, or dunning's escalation). grace is
// the run's invoice grace (ADR-120; 0 for the operator's one-subscription
// close). So after downtime the older periods bill at once, and the newest
// waits for its grace. The due queries (GetDueBilling, GetDueBillingForTenant)
// use the same rule.
//
// Returns the number of invoices generated (skipped periods don't count)
// and any fatal error. Invoices generated before an error stay committed:
// each billOnePeriod call commits its own transaction.
//
// progress, when non-nil, is kept current as the loop runs: the row each
// iteration read and the invoices generated so far. The caller (attemptSub)
// then knows which row a failing step planned from, and how much was already
// billed, even when this returns an error or panics.
//
// Each period is a row of its own, with limit: a catch-up over many periods has
// that for each, and a period that closed is never undone by a later one.
//
// ADR-028.
func (e *Engine) billSubscription(ctx context.Context, sub domain.Subscription, grace, limit time.Duration, progress *billProgress) (int, error) {
	count := 0
	movedRetry := false
	var closed *time.Time // the due instant of the period the last pass billed
	for i := 0; i < maxPeriodsPerSubPerCall; i++ {
		// Honour ctx deadline (the scheduler tick's ctx, or the request's).
		// Returns the partial count + err.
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
			// Plan once more from the row as it is now, which is usually caught
			// up. A second miss returns and leaves the sub to the next fetch, so
			// this call never spins against another writer.
			if movedRetry {
				return count, nil
			}
			movedRetry = true
			continue
		}
		closed = pass.closed
	}
	return count, fmt.Errorf("subscription %s: per-sub safety cap %d hit — billOnePeriod did not converge", sub.ID, maxPeriodsPerSubPerCall)
}

// periodPass is what one billNextPeriod did: nothing left to do (done), another
// writer moved the period (moved), or a period billed, due at closed.
type periodPass struct {
	done, moved, invoiced bool
	closed                *time.Time
}

// billNextPeriod bills sub's next due period within limit. closed is the due
// instant of the period the pass before it billed.
func (e *Engine) billNextPeriod(ctx context.Context, sub domain.Subscription, grace, limit time.Duration, closed *time.Time, progress *billProgress) (pass periodPass, err error) {
	job := ctx
	ctx, cancel := run.Limit(ctx, limit)
	defer cancel()
	defer func() {
		if err != nil && ctx.Err() != nil && job.Err() == nil {
			err = refuse(refusalOutOfTime, err)
		}
	}()

	// Read sub again on each pass. billOnePeriod commits each period close in
	// its own transaction, so the next pass plans from the period it advanced
	// to, or, after errPeriodMoved, from the period the other writer (a period
	// close or a cancel) committed.
	fresh, err := e.subs.Get(ctx, sub.TenantID, sub.ID)
	if err != nil {
		return pass, fmt.Errorf("refresh subscription %s: %w", sub.ID, err)
	}
	sub = fresh
	if progress != nil {
		progress.seen = fresh
	}

	// No-progress guard: the pass before returned cleanly and did not advance
	// next_billing_at, as billOnePeriod does for a subscription it skips (not
	// active, or similar). The next one would do the same forever, so stop here
	// instead of looping until the per-sub cap.
	if closed != nil && (sub.NextBillingAt == nil || !sub.NextBillingAt.After(*closed)) {
		return periodPass{done: true}, nil
	}

	// Decline the attempt (errBillingGated) when the row's saved billing
	// failure is waiting for its next attempt or parked, with no attempts left
	// (ADR-119). The due queries already skip such a sub, but its page may have
	// been fetched before another run saved the failure; without this check that
	// stale page would attempt it before the wait ends.
	if bf := sub.BillingFailure; bf != nil && (bf.NextAttemptAt == nil || bf.NextAttemptAt.After(e.clock.Now(ctx))) {
		return pass, errBillingGated
	}

	// Stop when sub is caught up: next_billing_at is unset, or later than the
	// instant bound on ctx less the run's invoice grace (ADR-120). This decides
	// only whether the period is due; the period close itself is dated at
	// next_billing_at (billOnePeriod).
	dueBy := e.clock.Now(ctx).Add(-grace)
	if sub.NextBillingAt == nil || sub.NextBillingAt.After(dueBy) {
		return periodPass{done: true}, nil
	}

	invoiced, err := e.billOnePeriod(ctx, sub)
	if errors.Is(err, errPeriodMoved) {
		// Another writer (a period close or a cancel) committed between this
		// period close's read and its write, and nothing was written (ADR-115).
		return periodPass{moved: true}, nil
	}
	if err != nil {
		return pass, err
	}
	return periodPass{invoiced: invoiced, closed: sub.NextBillingAt}, nil
}

// usageLineDescription labels a usage line "meter name (labels)", from the
// dimension_match of the price that rated it. So a meter with several prices
// (tokens priced per input, cache_read and output) shows distinct lines, not
// several identical "Tokens (tokens)" rows. A price with no dimension_match
// (the meter's catch-all price) gives "meter name (unit)".
func usageLineDescription(meter domain.Meter, price domain.PlanPrice) string {
	if len(price.DimensionMatch) == 0 {
		return fmt.Sprintf("%s (%s)", meter.Name, meter.Unit)
	}
	// Join the price's label values with " · ", in sorted key order so the
	// description is stable (for example "gpt-4 · input").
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

// applyDueScheduledPlanChange applies the plan change due at or before this
// cycle's close, before the caller reads plans, so the new cycle bills on
// the new plan. It returns sub with the plan fields read on
// ApplyDuePlanChange's transaction, or sub unchanged when nothing was due.
func (e *Engine) applyDueScheduledPlanChange(ctx context.Context, sub domain.Subscription, now time.Time) (domain.Subscription, error) {
	// Gate is CurrentBillingPeriodEnd, not now. Stripe-Billing parity: a
	// change scheduled for "next cycle" must not apply retroactively to a
	// late-billed earlier cycle just because the engine ran late. A
	// catch-up after downtime closes each missed period with the same
	// `now`, so a `now` gate would apply a mid-year change to every
	// earlier period too.
	//
	// Falls back to `now` when CurrentBillingPeriodEnd is unset (rare;
	// shouldn't happen for a finalized cycle).
	gate := now
	if sub.CurrentBillingPeriodEnd != nil {
		gate = *sub.CurrentBillingPeriodEnd
	}
	if !pendingPlanDue(sub, gate) {
		return sub, nil
	}

	// ApplyDuePlanChange selects with the same rule in SQL
	// (pending_plan_effective_at <= gate), so in-memory and DB views agree.
	// The store queues subscription.pending_change.applied in the same
	// transaction, stamped with this close's instant.
	applied, err := e.subs.ApplyDuePlanChange(ctx, sub.TenantID, sub.ID, gate, now)
	if errors.Is(err, errs.ErrNotFound) {
		return sub, nil
	}
	if err != nil {
		return sub, fmt.Errorf("apply the scheduled plan change: %w", err)
	}
	// Copy onto sub only the plan fields, as ApplyDuePlanChange read them
	// under the row lock after its write, so a change canceled after sub was
	// read is not billed. The period fields stay as sub was read: they are
	// the PeriodSnapshot this period close's write must match.
	sub.PlanID = applied.Subscription.PlanID
	sub.PendingPlanID = applied.Subscription.PendingPlanID
	sub.PendingPlanEffectiveAt = applied.Subscription.PendingPlanEffectiveAt
	if applied.OldPlanID == "" {
		return sub, nil
	}
	slog.InfoContext(ctx, "applied the scheduled plan change",
		"subscription_id", sub.ID, "old_plan_id", applied.OldPlanID, "new_plan_id", sub.PlanID)

	// The apply and its event committed; record it in the audit log.
	if e.auditLogger != nil {
		if err := e.auditLogger.Log(ctx, sub.TenantID, domain.AuditActionSubscriptionPendingChangeApplied, "subscription", sub.ID, sub.Code, map[string]any{
			"old_plan_id": applied.OldPlanID,
			"new_plan_id": sub.PlanID,
		}); err != nil {
			slog.ErrorContext(ctx, "audit row for an applied plan change not written",
				"subscription_id", sub.ID, "error", err)
		}
	}
	return sub, nil
}

// pendingPlanDue reports whether sub's scheduled plan change applies at the
// close of the period ending at gate. ApplyDuePlanChange selects with the
// same rule in SQL (pending_plan_effective_at <= gate).
func pendingPlanDue(sub domain.Subscription, gate time.Time) bool {
	return sub.PendingPlanID != "" && sub.PendingPlanEffectiveAt != nil && !sub.PendingPlanEffectiveAt.After(gate)
}

// withDuePlanChange is sub with the plan change due at gate applied in
// memory: the plan the close at gate bills, without the write.
func withDuePlanChange(sub domain.Subscription, gate time.Time) domain.Subscription {
	if pendingPlanDue(sub, gate) {
		sub.PlanID = sub.PendingPlanID
		sub.PendingPlanID = ""
		sub.PendingPlanEffectiveAt = nil
	}
	return sub
}

// invoiceCurrency resolves an invoice's currency in the ADR-100 order:
// the customer's billing profile, else planCurrency, else the tenant default
// (a dead branch since ADR-100), else "USD". A source that is NOT SET (no
// profile, an empty field) falls through to the next; a READ ERROR fails —
// guessing the next source could label the invoice in the wrong currency.
func (e *Engine) invoiceCurrency(ctx context.Context, sub domain.Subscription, planCurrency string) (string, error) {
	if e.profiles != nil {
		bp, err := e.profiles.GetBillingProfile(ctx, sub.TenantID, sub.CustomerID)
		switch {
		case err == nil && bp.Currency != "":
			return bp.Currency, nil
		case err != nil && !errors.Is(err, errs.ErrNotFound):
			return "", fmt.Errorf("read billing profile for invoice currency: %w", err)
		}
	}
	if planCurrency != "" {
		return planCurrency, nil
	}
	if e.settings != nil {
		ts, err := e.settings.Get(ctx, sub.TenantID)
		if err != nil {
			return "", fmt.Errorf("read tenant settings for invoice currency: %w", err)
		}
		if ts.DefaultCurrency != "" {
			return ts.DefaultCurrency, nil
		}
	}
	return "USD", nil
}

// resolveBillingInputs resolves sub's plan and the invoice currency for this
// period. plans holds sub's plan; buildLineItems adds the plans only a
// stretch of the period carries, and reads the usage (#1192).
func (e *Engine) resolveBillingInputs(ctx context.Context, sub domain.Subscription) (map[string]domain.Plan, string, error) {
	plan, err := e.pricing.GetPlan(ctx, sub.TenantID, sub.PlanID)
	if err != nil {
		return nil, "", fmt.Errorf("get plan %s: %w", sub.PlanID, err)
	}
	// Resolve the invoice currency (invoiceCurrency): the customer's billing
	// profile, else the plan's, else the tenant settings (never reached:
	// a plan always has a currency), else "USD". Every write that could make
	// them differ (a profile in another currency, a plan change to another
	// currency) is refused (ADR-100), so here all sources agree.
	invoiceCurrency, err := e.invoiceCurrency(ctx, sub, plan.Currency)
	if err != nil {
		return nil, "", err
	}
	return map[string]domain.Plan{plan.ID: plan}, invoiceCurrency, nil
}

// nominalRate returns the per-unit rate configured on a per_unit price, in
// decimal cents, for its usage line. The invoice then shows the rate-card
// figure (0.0003 cents, printed $0.000003). The effective rate, amount ÷
// quantity, would show a slightly higher repeating decimal
// ($0.00000333333333) once the line's amount is rounded to cents (ADR-054).
//
// price is the override-applied price (PriceSource.Price applies any
// CustomerPriceOverride), so this is the negotiated rate. Reading the price
// again by its id would give the list price: an override keeps the price id.
//
// Returns nil for graduated and package prices, which have no single rate;
// their lines show the effective rate (EffectiveUnitAmountDecimalFor).
func nominalRate(price domain.PlanPrice) *decimal.Decimal {
	// One source for the rate: the dashboard's usage panel and the public
	// cost dashboard read the same function through
	// domain.DisplayUnitAmountDecimalFor, so their unit price matches the
	// invoice's.
	return domain.NominalUnitAmountDecimal(price.PriceShape)
}

// buildLineItems returns the invoice line items and subtotal for one billing
// period: the base-fee lines (closeBaseFeeLines) and the usage lines (priced
// by rateUsageWindows, rate.go). When a scheduled cancel fires at periodEnd,
// the next period's in-advance base fee is left out.
//
// Usage left unpriced is added to unpriced, which the caller records once the
// period close commits. Usage below zero bills 0 and is added to belowZero,
// which the caller writes on the period close's transaction (net_negative.go).
func (e *Engine) buildLineItems(ctx context.Context, sub domain.Subscription, now, periodStart, periodEnd time.Time, plans map[string]domain.Plan, invoiceCurrency string, billingLoc *time.Location, unpriced unpricedUsage, belowZero netNegativeUsage) ([]domain.InvoiceLineItem, int64, error) {
	var lineItems []domain.InvoiceLineItem
	subtotal := int64(0)

	// At cycle close, check whether the scheduled cancel will fire at
	// this boundary. If yes, in_advance base lines for the UPCOMING
	// period MUST be skipped — the sub is about to terminate, the
	// customer won't consume the upcoming period, and emitting the
	// line would overcharge by one full prepayment. The cycle-close
	// invoice still bills usage from the just-elapsed period
	// (in-arrears for usage is always correct) and any in_arrears
	// base for the just-elapsed period. commitPeriodClose then fires the
	// scheduled cancel in the same tx as this invoice (ADR-115).
	// (audit finding flagged during the 2026-05-18 cancel-flow walk
	// through.)
	terminalCycleClose := shouldFireScheduledCancel(sub, periodEnd, now)

	// ADR-101: the period's plan stretches (the times in the period the
	// subscription was on one plan) come from billing_intervals. A
	// period an earlier release changed in the middle bills one base line
	// per stretch at that stretch's plan, prorated by its days; any other
	// period bills one full-period line.
	stretches, err := e.periodStretches(ctx, sub, periodStart, periodEnd)
	if err != nil {
		return nil, 0, fmt.Errorf("resolve segments: %w", err)
	}
	// Hydrate any plan referenced only by a stretch (a plan changed away
	// from in the middle of the period).
	if err := e.hydrateSegmentPlans(ctx, sub, stretches, plans); err != nil {
		return nil, 0, err
	}
	// Read every meter the invoice bills: for each plan of the period (sub's
	// plan, and any plan it left during the period), the meters it prices at
	// its pin, the instant a plan's prices are read at for the period
	// (pinsOf). A meter of a plan the subscription left during the period
	// bills only over the time it was on that plan, at that plan's prices.
	src := e.prices()
	pins := pinsOf(sub, stretches, periodStart)
	planMeters, err := planMetersAt(ctx, src, sub.TenantID, plans, pins)
	if err != nil {
		return nil, 0, err
	}
	meters, err := e.readMeters(ctx, sub.TenantID, planMeters)
	if err != nil {
		return nil, 0, err
	}

	// Append the base-fee lines and add them to the subtotal: one line per
	// stretch (time on one plan) of a plan billed in arrears, and one line
	// for the upcoming period when sub's plan bills in advance. The operator
	// preview
	// (previewCycle) calls closeBaseFeeLines too, so the estimate and the
	// invoice cannot differ.
	baseLines, err := closeBaseFeeLines(sub, stretches, plans, periodStart, periodEnd, invoiceCurrency, billingLoc, terminalCycleClose)
	if err != nil {
		return nil, 0, err
	}
	for _, bl := range baseLines {
		lineItems = append(lineItems, bl.line)
		if subtotal, err = addCents(subtotal, bl.line.AmountCents); err != nil {
			return nil, 0, fmt.Errorf("invoice subtotal: %w", err)
		}
	}

	// Build the windows each meter is billed over (a window: the span of a
	// period a plan bills a meter over): one per stretch (time on one plan)
	// whose plan prices the meter, so a meter bills only while a plan pricing
	// it was on the subscription. A window starts at its stretch's start, or
	// at the latest instant strictly inside the window at which another
	// subscription of the customer stopped billing the meter
	// (usageFloors.start). Every other reader that bills or rates a period's usage (the cancel,
	// the previews, the live credit balance) builds its windows with
	// meterUsageIntervals too, so they cannot differ.
	floors, err := e.loadUsageFloors(ctx, sub, periodStart, periodEnd)
	if err != nil {
		return nil, 0, err
	}
	meterIntervals := meterUsageIntervals(stretches, planMeters, floors)

	// Usage is read once per window (one read covers every meter for a
	// window; a meter with several prices reads its buckets per window) and
	// priced by rateUsageWindows (rate.go).
	reads := newWindowUsage(e, sub, meters)
	usageLines, usageSubtotal, err := e.rateCloseUsage(ctx, sub, src, reads, rateSite{}, meterIntervals, pins, invoiceCurrency, "", "cycle", unpriced, belowZero)
	if err != nil {
		return nil, 0, err
	}
	lineItems = append(lineItems, usageLines...)
	if subtotal, err = addCents(subtotal, usageSubtotal); err != nil {
		return nil, 0, fmt.Errorf("invoice subtotal: %w", err)
	}
	return lineItems, subtotal, nil
}

// billOnePeriod generates an invoice for ONE billing period of a
// subscription, advancing next_billing_at by one cycle. billSubscription
// loops it until the sub catches up to the instant its caller bound
// (ADR-028).
//
// Returns (true, nil) if an invoice was created, (false, nil) if
// skipped (e.g. status not active). The bool here means "invoice
// generated", NOT "next_billing_at advanced". The wrapper distinguishes
// via fresh sub-state reads.
func (e *Engine) billOnePeriod(ctx context.Context, sub domain.Subscription) (bool, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return false, err
	}
	ctx, span := telemetry.Tracer("billing").Start(ctx, "billing.BillSubscription",
		trace.WithAttributes(
			attribute.String("subscription_id", sub.ID),
			attribute.String("tenant_id", sub.TenantID),
			attribute.String("customer_id", sub.CustomerID),
		),
	)
	defer span.End()

	// Guard: only bill active subscriptions.
	if sub.Status != domain.SubscriptionActive {
		slog.Info("skipping billing (not active)", "subscription_id", sub.ID, "status", sub.Status)
		return false, nil
	}

	if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return false, refuse(refusalNoPeriod, fmt.Errorf("subscription has no billing period set"))
	}

	// Date this period close at now = sub.NextBillingAt, the period's
	// boundary, however late it runs. The one caller, billSubscription,
	// returns before calling this when it is nil, so a nil here is a fault.
	//
	// Dated at the boundary:
	//   - IssuedAt, CreatedAt and DueAt, so a call that bills several ended
	//     periods gives each invoice its own period's dates;
	//   - canceled_at of a scheduled cancel, applied_at of a scheduled plan
	//     change;
	//   - the credits applied, and PaidAt of an invoice that owes nothing
	//     after them (CollectInvoice is passed now).
	// The tax request carries no date: the provider prices it when called.
	//
	// A scheduled run comes at least the invoice grace after the boundary
	// (ADR-120), and a catch-up after downtime can come periods later, so the
	// run's own time would date invoices after their period's end.
	if sub.NextBillingAt == nil {
		return false, fmt.Errorf("bill a period of subscription %s: it has no next_billing_at", sub.ID)
	}
	now := *sub.NextBillingAt

	// Apply the scheduled plan change due at this cycle boundary before
	// reading plans (see applyDueScheduledPlanChange).
	sub, err = e.applyDueScheduledPlanChange(ctx, sub, now)
	if err != nil {
		return false, err
	}

	periodStart := *sub.CurrentBillingPeriodStart
	periodEnd := *sub.CurrentBillingPeriodEnd

	// Take the PeriodSnapshot (period start, next_billing_at, status) that
	// commitPeriodClose's first statement must still match (ADR-115). If a
	// cancel or another period close commits after sub was read, that
	// statement answers ErrPeriodMoved and nothing is written.
	expected := subscription.SnapshotOf(sub)

	// Gather pricing inputs for this period (plans, currency); buildLineItems
	// reads the usage.
	plans, invoiceCurrency, err := e.resolveBillingInputs(ctx, sub)
	if err != nil {
		return false, err
	}

	// Read the tenant's time zone once per period close, for every boundary,
	// every proration denominator and the invoice's BillingTimezone, so one
	// invoice never mixes two zones.
	billingLoc, err := e.tenantLocation(ctx, sub.TenantID)
	if err != nil {
		return false, err
	}

	// Build the invoice line items (base fees + usage) for this period.
	unpriced := unpricedUsage{}
	belowZero := netNegativeUsage{}
	lineItems, subtotal, err := e.buildLineItems(ctx, sub, now, periodStart, periodEnd, plans, invoiceCurrency, billingLoc, unpriced, belowZero)
	if err != nil {
		return false, err
	}

	// The period this close opens: domain.NextBillingPeriodEnd, so a
	// calendar-billing sub whose anchor day drifted from a prior
	// plan-interval change re-aligns to the next calendar boundary instead of
	// carrying the drifted day forward.
	nextPeriodStart := periodEnd
	nextPeriodEnd := domain.NextBillingPeriodEnd(periodEnd, sub.BillingTime, plans[sub.PlanID].BillingInterval, billingLoc, sub.BillingAnchorDay)

	// Close the period without an invoice when it has no lines. A period whose
	// lines add up to $0 (usage at a $0 price, say) still gets a $0 invoice,
	// which collection marks paid. The cancel's final invoice instead skips
	// any subtotal of zero or less. A period has no lines with:
	//   - a plan billed in advance whose scheduled cancel fires here: the
	//     upcoming period's base line is left out, and the ended period had
	//     no usage;
	//   - a plan billed in arrears with a zero base fee and no usage.
	// The period still advances (or the scheduled cancel fires), because it
	// has passed. No invoice number is used.
	if subtotal == 0 && len(lineItems) == 0 {
		out, err := e.commitPeriodClose(ctx, sub, expected, periodStart, periodEnd, nextPeriodStart, nextPeriodEnd, now, domain.Invoice{}, nil, belowZero)
		if errors.Is(err, errPeriodMoved) {
			return false, err
		}
		if err != nil {
			return false, fmt.Errorf("advance billing cycle (no-op invoice): %w", err)
		}
		// The period closed with no invoice; any unpriced usage in it is
		// now billed nowhere, so it counts here, after the commit.
		unpriced.record(live)
		if out.canceled != nil {
			e.afterScheduledCancel(ctx, sub, *out.canceled, now)
		}
		slog.Info("cycle close skipped — no billable lines",
			"subscription_id", sub.ID,
			"period_start", periodStart,
			"period_end", periodEnd,
		)
		return false, nil
	}

	// Require the settings reader, and read the tenant's net payment terms.
	// The reader also hands out invoice numbers (NextInvoiceNumberTx):
	// commitPeriodClose takes one inside the period close's transaction,
	// after the PeriodSnapshot check, from a strictly increasing per-tenant
	// sequence. So a lost race uses no number, and a rolled-back
	// invoice leaves no gap. There is no fallback number: a failed attempt is
	// retried, while a duplicate invoice number corrupts the accounts.
	if e.settings == nil {
		return false, fmt.Errorf("billing engine: settings reader is required for invoice numbering")
	}
	netDays, err := e.netPaymentTermDays(ctx, sub.TenantID)
	if err != nil {
		return false, err
	}

	// Apply tax with a zero discount: there are no coupons, and a discount is
	// given as credit instead (the credit ledger).
	var discountCents int64
	taxApp, err := e.ApplyTaxToLineItems(tax.WithCalculationScope(ctx, "cycle:"+sub.ID+":"+periodStart.Format(time.RFC3339)+":"+periodEnd.Format(time.RFC3339)), sub.TenantID, sub.CustomerID, invoiceCurrency, subtotal, discountCents, lineItems)
	if err != nil {
		// Return a tax error before anything is written: no invoice, and the
		// period does not advance. Going on would finalize an invoice with $0
		// tax and close its period for good on a brief database error. The
		// run saves the failure and retries after a wait (ADR-119).
		return false, fmt.Errorf("apply tax: %w", err)
	}
	// In tax-inclusive mode the engine back-calculates net subtotal/discount
	// from the gross inputs; in exclusive mode these pass through unchanged,
	// so the caller always reads the authoritative values off the result.
	totalWithTax := taxApp.SubtotalCents - taxApp.DiscountCents + taxApp.TaxAmountCents
	dueAt := domain.AddDaysIn(now, netDays, billingLoc)

	// Tax pending → draft; otherwise finalized
	// (domain.InvoiceFinalizationStatus, shared by every engine invoice
	// writer).
	invStatus := domain.InvoiceFinalizationStatus(taxApp.TaxStatus)

	// ADR-031: when sub's plan bills in advance, the cycle invoice covers the
	// upcoming period, whose base fee it bills; its usage lines keep the
	// elapsed period's dates. So the day-1 invoice and the cycle invoice
	// both fit the (subscription_id, period_start, period_end) unique
	// constraint: they land on different periods.
	invoicePeriodStart, invoicePeriodEnd := periodStart, periodEnd
	if plans[sub.PlanID].BaseBillTiming == domain.BillInAdvance {
		// The invoice's period is the one the subscription moves to
		// (nextPeriodStart, nextPeriodEnd above), so the two stay in step.
		invoicePeriodStart, invoicePeriodEnd = nextPeriodStart, nextPeriodEnd
	}

	// Build the invoice row. commitPeriodClose writes it in one transaction
	// with the period's PeriodSnapshot check, its invoice number and its
	// lines: all commit, or none do (ADR-115). The unique index
	// idx_invoices_billing_period_dedup (tenant_id, subscription_id,
	// billing_period_start, billing_period_end) is a backstop behind that
	// check.
	invoiceRow := domain.Invoice{
		CustomerID:      sub.CustomerID,
		SubscriptionID:  sub.ID,
		BillingTimezone: billingLoc.String(),
		Status:          invStatus,
		PaymentStatus:   domain.PaymentPending,
		Currency:        invoiceCurrency,
		SubtotalCents:   taxApp.SubtotalCents,
		DiscountCents:   taxApp.DiscountCents,
		// ONE assignment carries every tax fact (see domain/tax_facts.go).
		TaxFacts:           taxApp.TaxFacts,
		TaxInclusive:       taxApp.TaxInclusive,
		TotalAmountCents:   totalWithTax,
		AmountDueCents:     totalWithTax,
		BillingPeriodStart: invoicePeriodStart,
		BillingPeriodEnd:   invoicePeriodEnd,
		IssuedAt:           &now,
		DueAt:              &dueAt,
		// CreatedAt = now, the period's boundary, so created_at matches
		// issued_at on the dashboard's activity timeline.
		CreatedAt:          now,
		NetPaymentTermDays: netDays,
		BillingReason:      domain.BillingReasonSubscriptionCycle,
	}
	out, err := e.commitPeriodClose(ctx, sub, expected, periodStart, periodEnd, nextPeriodStart, nextPeriodEnd, now, invoiceRow, lineItems, belowZero)
	if errors.Is(err, errPeriodMoved) {
		return false, err
	}
	if err != nil {
		// Fail on every unique violation, the period's own key included. The
		// PeriodSnapshot check, the invoice and the period's advance are one
		// transaction, so a racing period close fails that check
		// (errPeriodMoved, above) before it inserts. Skipping the violation
		// would close the period with no invoice and bill nothing for it. So
		// the bill fails, the period stays, and the run saves the failure for
		// a later retry (ADR-119; see ADR-115).
		return false, fmt.Errorf("create invoice: %w", err)
	}
	inv := out.inv
	// Counted after the commit: a close that lost its CAS or rolled back
	// counted nothing, and the retry that wins counts once.
	unpriced.record(live)
	// Run the scheduled cancel's follow-up (afterScheduledCancel) when the
	// period close canceled the subscription. Everything from here runs
	// after the commit. For a finalized invoice, the period close's
	// transaction already wrote its finalize audit row (emitFinalizeAuditTx,
	// ADR-090) and queued its invoice.finalized event (the invoice store), so
	// a crash from here on loses neither.
	if out.canceled != nil {
		e.afterScheduledCancel(ctx, sub, *out.canceled, now)
	}

	// Commit the Stripe Tax calculation into a tax transaction now the
	// invoice is committed, so Stripe reports the liability. A failed commit
	// does not unwind the invoice and is logged. The tax_commit reconciler
	// (invoice.Service.RetryPendingTaxCommit) commits it on a later tick,
	// until the calculation expires.
	if inv.TaxProvider != "" && inv.TaxCalculationID != "" {
		if err := e.CommitTax(ctx, sub.TenantID, inv.ID, inv.TaxCalculationID); err != nil {
			slog.Warn("tax: commit failed after invoice creation",
				"error", err,
				"tenant_id", sub.TenantID,
				"invoice_id", inv.ID,
				"provider", inv.TaxProvider,
				"tax_calculation_id", inv.TaxCalculationID)
		}
	}

	// Collect the invoice now (processAutoCharge): apply credits, mark it
	// paid if nothing is owed, else charge the card; with no card, or no
	// Stripe, email the customer and start dunning. The finalize write
	// already queued the invoice for the auto-charge sweep
	// (RetryPendingCharges), so a crash here leaves it to the next sweep. Credits apply at now, the
	// period's boundary: the credits valid then are the ones used. A draft
	// (tax pending) is skipped here and collected when it finalizes.
	e.CollectInvoice(ctx, sub.TenantID, inv.ID, &now)

	slog.Info("invoice generated",
		"invoice_id", inv.ID,
		"subscription_id", sub.ID,
		"total_cents", totalWithTax,
		"tax_rate", taxApp.TaxRate,
		"line_items", len(lineItems),
	)

	return true, nil
}

// nextInvoiceNumber allocates an invoice number on the caller's transaction.
// The number must never come from the settings store's own connection: the
// tenant's sequence row may already be locked by this same transaction (a
// credit-note number taken earlier holds it to commit), and a second
// connection then waits on it until the request times out. A rollback also
// returns the number, so no gap is left.
func (e *Engine) nextInvoiceNumber(ctx context.Context, tx *sql.Tx, tenantID string) (string, error) {
	return e.settings.NextInvoiceNumberTx(ctx, tx, tenantID)
}

// BillOnCreateTx builds and inserts the day-1 in_advance invoice on the
// caller's tx, with its finalize audit row when it is finalized (a draft,
// tax pending, gets the row when it is finalized). The tax commit and the
// charge call outside services, so they run after the tx commits: the
// caller commits, then calls FinalizeOnCreateInvoice.
// Used by create, so the day-1 invoice commits atomically with the
// subscription write.
// Returns ok=false (nil error) for the no-op cases (a plan billed in arrears /
// zero subtotal). A unique violation is an error: the failed statement aborts
// the caller's tx.
//
// The invoice is issued at sub's started_at: the instant the create ran.
func (e *Engine) BillOnCreateTx(ctx context.Context, tx *sql.Tx, sub domain.Subscription) (domain.Invoice, bool, error) {
	ctx, span := telemetry.Tracer("billing").Start(ctx, "billing.BillOnCreateTx",
		trace.WithAttributes(
			attribute.String("subscription_id", sub.ID),
			attribute.String("tenant_id", sub.TenantID),
		),
	)
	defer span.End()

	plan, err := e.pricing.GetPlanTx(ctx, tx, sub.PlanID)
	if err != nil {
		return domain.Invoice{}, false, fmt.Errorf("get plan %s: %w", sub.PlanID, err)
	}
	inv, lineItems, ok, err := e.buildOnCreateInvoice(ctx, sub, plan)
	if err != nil {
		return domain.Invoice{}, false, err
	}
	if !ok {
		return domain.Invoice{}, false, nil
	}

	invoiceNumber, err := e.nextInvoiceNumber(ctx, tx, sub.TenantID)
	if err != nil {
		return domain.Invoice{}, false, fmt.Errorf("mint invoice number: %w", err)
	}
	inv.InvoiceNumber = invoiceNumber

	created, err := e.invoices.CreateInvoiceWithLineItemsTx(ctx, tx, sub.TenantID, inv, lineItems)
	if err != nil {
		// Return every error, a unique violation (ErrAlreadyExists) included;
		// it cannot be skipped as already done. The failed statement aborted
		// the caller's transaction, so every later statement and the commit
		// fail too. Returning it rolls the create back with this message
		// instead of an unclear commit failure. A new subscription has no
		// other invoice, so a period collision cannot happen here: an
		// ErrAlreadyExists is an invoice-number collision
		// (invoice_number_taken), and it must fail too.
		return domain.Invoice{}, false, fmt.Errorf("create first invoice (tx): %w", err)
	}
	// Write the finalize audit row on the caller's transaction (ADR-090),
	// where the invoice store also queued invoice.finalized, so both commit
	// with the subscription write. Both exist only for a finalized invoice:
	// a draft (tax pending) gets them on the transaction that finalizes it
	// (finalizeHook, finalizedTx).
	if err := e.emitFinalizeAuditTx(ctx, tx, created); err != nil {
		return domain.Invoice{}, false, fmt.Errorf("finalize audit (create tx): %w", err)
	}
	return created, true, nil
}

// buildOnCreateInvoice computes the day-1 in_advance invoice for sub on plan:
// builds the prorated base-fee line of a plan billed in advance, and applies
// tax. It writes nothing on the create's transaction and takes no
// invoice number: its caller, BillOnCreateTx, does both. Its tax step records
// the calculation in tax_calculations on a connection of its own, and a
// create that rolls back leaves that row.
// Returns ok=false (nil error) for the no-op
// cases: inactive sub, a plan billed in arrears, or zero subtotal. The returned
// invoice has no InvoiceNumber and carries IssuedAt == CreatedAt == sub's
// started_at (see BillOnCreateTx), and DueAt counts the net terms from it.
func (e *Engine) buildOnCreateInvoice(ctx context.Context, sub domain.Subscription, plan domain.Plan) (domain.Invoice, []domain.InvoiceLineItem, bool, error) {
	if sub.Status != domain.SubscriptionActive {
		return domain.Invoice{}, nil, false, nil
	}
	if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return domain.Invoice{}, nil, false, fmt.Errorf("subscription has no billing period set")
	}
	if sub.StartedAt == nil {
		return domain.Invoice{}, nil, false, fmt.Errorf("subscription has no started_at")
	}

	// The invoice is issued when the subscription started: the create's
	// instant, which its row records.
	now := *sub.StartedAt
	periodStart := *sub.CurrentBillingPeriodStart
	periodEnd := *sub.CurrentBillingPeriodEnd

	// A plan billed in arrears bills nothing on day 1; the cycle path bills
	// it at period close.
	// A zero base fee bills nothing either: no $0 invoice.
	if plan.BaseBillTiming != domain.BillInAdvance || plan.BaseAmountCents <= 0 {
		return domain.Invoice{}, nil, false, nil
	}

	// Resolve the invoice currency as the period close does
	// (invoiceCurrency, ADR-100): the customer's billing profile, else the
	// plan's, else the tenant settings (never reached: a plan always has a
	// currency), else "USD".
	invoiceCurrency, err := e.invoiceCurrency(ctx, sub, plan.Currency)
	if err != nil {
		return domain.Invoice{}, nil, false, err
	}

	// The base-fee line, prorated when the first period is a calendar stub.
	// Settings resolve before any line or tax work: a read failure fails the
	// create with nothing written (no orphan tax_calculations row).
	billingLoc, err := e.tenantLocation(ctx, sub.TenantID)
	if err != nil {
		return domain.Invoice{}, nil, false, err
	}
	netDays, err := e.netPaymentTermDays(ctx, sub.TenantID)
	if err != nil {
		return domain.Invoice{}, nil, false, err
	}
	line, err := onCreateBaseLine(sub, plan, periodStart, periodEnd, invoiceCurrency, billingLoc)
	if err != nil {
		return domain.Invoice{}, nil, false, err
	}
	if line.AmountCents <= 0 {
		// The fee prorated to zero: no $0 invoice.
		return domain.Invoice{}, nil, false, nil
	}
	lineItems := []domain.InvoiceLineItem{line}
	subtotal := line.AmountCents

	// Apply tax.
	taxApp, err := e.ApplyTaxToLineItems(tax.WithCalculationScope(ctx, "create:"+sub.ID+":"+periodStart.Format(time.RFC3339)+":"+periodEnd.Format(time.RFC3339)), sub.TenantID, sub.CustomerID, invoiceCurrency, subtotal, 0, lineItems)
	if err != nil {
		return domain.Invoice{}, nil, false, fmt.Errorf("apply tax: %w", err)
	}

	dueAt := domain.AddDaysIn(now, netDays, billingLoc)

	totalWithTax := taxApp.SubtotalCents - taxApp.DiscountCents + taxApp.TaxAmountCents

	inv := domain.Invoice{
		TenantID:        sub.TenantID,
		CustomerID:      sub.CustomerID,
		SubscriptionID:  sub.ID,
		BillingTimezone: billingLoc.String(),
		// Tax pending → draft, as for every engine invoice
		// (domain.InvoiceFinalizationStatus).
		Status:        domain.InvoiceFinalizationStatus(taxApp.TaxStatus),
		PaymentStatus: domain.PaymentPending,
		Currency:      invoiceCurrency,
		SubtotalCents: taxApp.SubtotalCents,
		DiscountCents: taxApp.DiscountCents,
		// ONE assignment carries every tax fact (see domain/tax_facts.go).
		TaxFacts:           taxApp.TaxFacts,
		TaxInclusive:       taxApp.TaxInclusive,
		TotalAmountCents:   totalWithTax,
		AmountDueCents:     totalWithTax,
		BillingPeriodStart: periodStart,
		BillingPeriodEnd:   periodEnd,
		IssuedAt:           &now,
		DueAt:              &dueAt,
		CreatedAt:          now,
		NetPaymentTermDays: netDays,
		BillingReason:      domain.BillingReasonSubscriptionCreate,
	}
	return inv, lineItems, true, nil
}

// onCreateBaseLine is the day-1 in_advance invoice's base-fee line for
// [periodStart, periodEnd], prorated when the period is shorter than a full
// plan cycle (a calendar stub).
func onCreateBaseLine(sub domain.Subscription, plan domain.Plan, periodStart, periodEnd time.Time, invoiceCurrency string, billingLoc *time.Location) (domain.InvoiceLineItem, error) {
	cycleDays := domain.CyclePeriod{
		Start: periodStart, End: periodEnd, BillingTime: sub.BillingTime,
		Interval: plan.BillingInterval, Loc: billingLoc, StoredAnchor: sub.BillingAnchorDay,
	}.CycleDays()
	return baseFeeLine(plan, baseFeeSpan{start: periodStart, end: periodEnd, days: roundDays(periodEnd.Sub(periodStart)), cycleDays: cycleDays}, invoiceCurrency)
}

// FinalizeOnCreateInvoice runs the steps after the commit for an invoice the
// engine wrote for a new subscription or a cancel:
//   - the Stripe Tax commit (CommitTax);
//   - collection (CollectInvoice): credits, then the charge, or with no card
//     or no Stripe an email to the customer and dunning.
//
// The invoice may be finalized or a draft (tax pending). A draft is left
// alone: it has no calculation to commit, and CollectInvoice skips it.
//
// These steps call outside services, are best-effort, and must run after the
// invoice has committed, never inside a database transaction. The finalize
// audit row and invoice.finalized of a finalized invoice were written on the
// transaction that created it (ADR-090, ADR-040).
func (e *Engine) FinalizeOnCreateInvoice(ctx context.Context, sub domain.Subscription, inv domain.Invoice) {
	// Commit tax if a provider produced a calculation (same pattern
	// as the cycle path; ManualProvider / NoneProvider no-op).
	if inv.TaxProvider != "" && inv.TaxCalculationID != "" {
		if err := e.CommitTax(ctx, sub.TenantID, inv.ID, inv.TaxCalculationID); err != nil {
			slog.Warn("tax: commit failed after subscription_create invoice",
				"error", err,
				"tenant_id", sub.TenantID,
				"invoice_id", inv.ID,
			)
		}
	}

	// Collect now (credits first, ADR-088). The invoice was queued in its
	// create tx, so a crash before this leaves it for the next sweep.
	e.CollectInvoice(ctx, sub.TenantID, inv.ID, nil)
}

// PlanCancelBill prices a cancel's final invoice, with no transaction open
// (ADR-139). sub is the row the cancel read; at is the cancel instant, which
// becomes canceled_at. It prices sub with status canceled and canceled_at
// set to at. It reads the lines and their usage, and calls the tax provider:
// a network call for a Stripe Tax tenant.
//
// It refuses (InvalidState, code unbilled_period) a cancel at or after
// current_period_end: that period ended unbilled, and no billing run bills a
// canceled subscription.
//
// The writer it returns writes the planned bill on the caller's
// transaction, after the caller's compare-and-set has proved the period and
// its own checks have proved the plan. It writes, in this order
// (writeFinalOnCancel):
//   - the tenant's invoice-number sequence row;
//   - the invoice and its lines;
//   - the finalize audit row, for a finalized invoice;
//   - the audit row for usage below zero (noteNetNegativeTx).
//
// Nothing it does calls a provider or reads outside tx. It takes no
// credit-note lock, so it never waits for a credit note while it holds the
// sequence row locked. inv is empty when there is nothing to bill.
//
// The write applies no credits. After commit the caller runs afterCommit,
// then FinalizeOnCreateInvoice, which collects the invoice. afterCommit
// adds the usage the invoice left unpriced to a metric
// (unpricedUsage.record), which a cancel that rolls back and runs again must
// not count twice (ADR-119).
func (e *Engine) PlanCancelBill(ctx context.Context, sub domain.Subscription, at time.Time) (subscription.BillWriter, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	ctx, span := startFinalOnCancelSpan(ctx, "billing.PlanCancelBill", sub)
	defer span.End()

	canceled := sub
	canceled.Status = domain.SubscriptionCanceled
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
		return inv, func() { unpriced.record(live) }, nil
	}, nil
}

// startFinalOnCancelSpan starts the trace span for planning a cancel's final
// invoice (PlanCancelBill).
func startFinalOnCancelSpan(ctx context.Context, name string, sub domain.Subscription) (context.Context, trace.Span) {
	return telemetry.Tracer("billing").Start(ctx, name,
		trace.WithAttributes(
			attribute.String("subscription_id", sub.ID),
			attribute.String("tenant_id", sub.TenantID),
		),
	)
}

// cancelUsageSuffix ends each usage line of a final invoice: an immediate
// cancel ended its window early.
const cancelUsageSuffix = " - canceled mid-period"

// buildCancelLineItems computes the line items and subtotal of an immediate
// cancel's final invoice, over the partial period [periodStart, canceledAt]:
//   - a base-fee line for each stretch on a plan billed in arrears (a
//     stretch: the time in a period the subscription was on one plan);
//   - the usage lines.
//
// It is the cancel's counterpart of buildLineItems, with the same stretches,
// usage windows (meterUsageIntervals) and prices; priceFinalOnCancel does
// the rest of the invoice.
// Usage left unpriced is added to unpriced, and usage below zero to
// belowZero, as in buildLineItems.
func (e *Engine) buildCancelLineItems(ctx context.Context, sub domain.Subscription, plans map[string]domain.Plan, invoiceCurrency string, periodStart, canceledAt time.Time, billingLoc *time.Location, unpriced unpricedUsage, belowZero netNegativeUsage) ([]domain.InvoiceLineItem, int64, error) {
	// Bill the base fee over [periodStart, canceledAt]: one line per stretch
	// on a plan billed in arrears, at the plan's fee × stretch days / cycle
	// days. There is more than one stretch only when a plan change from an
	// earlier release falls in the period. A stretch on a plan billed in
	// advance is skipped: BillOnCreateTx or the previous period close billed
	// its base fee at the period start, and the cancel keeps it.
	//
	// The stretches come from billing_intervals (ADR-101), as for the period
	// close, ended at the cancel instant. This read runs before the cancel's
	// transaction closes the open interval. That does not matter: the
	// stretches are cut at canceledAt either way.
	//
	// A failed read fails the cancel, as in buildLineItems, and the operator
	// cancels again. Billing without the stretches would bill a changed
	// subscription's final invoice as one line at the current plan's rate.
	stretches, err := e.periodStretches(ctx, sub, periodStart, canceledAt)
	if err != nil {
		return nil, 0, fmt.Errorf("resolve segments on cancel: %w", err)
	}
	if err := e.hydrateSegmentPlans(ctx, sub, stretches, plans); err != nil {
		return nil, 0, fmt.Errorf("on cancel: %w", err)
	}

	var lineItems []domain.InvoiceLineItem
	subtotal := int64(0)
	// The period a cancel bills is the subscription's current one; a cancel
	// does not shorten it (canceled_at ends the billing), so its end tells
	// CycleDays whether it is a short period.
	periodEnd := canceledAt
	if sub.CurrentBillingPeriodEnd != nil {
		periodEnd = *sub.CurrentBillingPeriodEnd
	}
	cancelPeriod := domain.CyclePeriod{Start: periodStart, End: periodEnd, BillingTime: sub.BillingTime, Loc: billingLoc, StoredAnchor: sub.BillingAnchorDay}
	for _, st := range stretches {
		plan, ok := plans[st.planID]
		if !ok || plan.BaseAmountCents <= 0 || plan.BaseBillTiming == domain.BillInAdvance {
			continue
		}
		if err := emitBaseSegmentLine(st, plan, cancelPeriod, invoiceCurrency, &lineItems, &subtotal); err != nil {
			return nil, 0, err
		}
	}

	// Bill usage for every meter a plan of [periodStart, canceledAt] prices,
	// reading each plan's prices at its pin (pinsOf: the instant a plan's
	// prices are read at for the period). This is the period close's read,
	// ended at the cancel. plans holds sub's plan and every plan a stretch names
	// (hydrateSegmentPlans), so a meter of a plan changed away from in the
	// period is billed too.
	src := e.prices()
	pins := pinsOf(sub, stretches, periodStart)
	planMeters, err := planMetersAt(ctx, src, sub.TenantID, plans, pins)
	if err != nil {
		return nil, 0, fmt.Errorf("cancel: %w", err)
	}
	meters, err := e.readMeters(ctx, sub.TenantID, planMeters)
	if err != nil {
		return nil, 0, fmt.Errorf("cancel: %w", err)
	}

	// Build each meter's windows over [periodStart, canceledAt] with the
	// period close's builder (meterUsageIntervals), ended at the cancel
	// instant. A window (the span of a period a plan bills a meter over)
	// starts no earlier than the instant another subscription of the customer
	// stopped billing the meter (usageFloors).
	floors, err := e.loadUsageFloors(ctx, sub, periodStart, canceledAt)
	if err != nil {
		return nil, 0, err
	}
	meterIntervals := meterUsageIntervals(stretches, planMeters, floors)

	// Read usage once per window (newWindowUsage) and price it with
	// rateCloseUsage, the rater the period close uses.
	reads := newWindowUsage(e, sub, meters)
	usageLines, usageSubtotal, err := e.rateCloseUsage(ctx, sub, src, reads, rateSite{cancel: true}, meterIntervals, pins, invoiceCurrency, cancelUsageSuffix, "cancel", unpriced, belowZero)
	if err != nil {
		return nil, 0, err
	}
	lineItems = append(lineItems, usageLines...)
	if subtotal, err = addCents(subtotal, usageSubtotal); err != nil {
		return nil, 0, fmt.Errorf("invoice subtotal: %w", err)
	}
	return lineItems, subtotal, nil
}

// finalOnCancelKind is what pricing a cancel's final invoice decided.
type finalOnCancelKind int

const (
	// finalOnCancelNone: a guard found nothing to bill (not canceled, no
	// period). Nothing is written.
	finalOnCancelNone finalOnCancelKind = iota
	// finalOnCancelZero: the subtotal is zero or less. No invoice is
	// written, only the audit row for meters whose usage was below zero and
	// billed 0 (noteNetNegativeTx), if there are any.
	finalOnCancelZero
	// finalOnCancelBill: the invoice is written.
	finalOnCancelBill
)

// finalOnCancel is a cancel's final invoice as priceFinalOnCancel priced it:
// what writeFinalOnCancel needs, with nothing written yet.
type finalOnCancel struct {
	kind            finalOnCancelKind
	periodStart     time.Time
	canceledAt      time.Time
	billingLoc      *time.Location
	netDays         int
	invoiceCurrency string
	lineItems       []domain.InvoiceLineItem
	belowZero       netNegativeUsage
	taxApp          TaxApplication
	now             time.Time
	dueAt           time.Time
}

// priceFinalOnCancel runs the guards of a cancel's final invoice and prices
// it: the lines and the tax. sub is the row as the cancel will write it
// (status canceled, canceled_at set). It takes no lock and runs on no
// transaction: PlanCancelBill calls it before the cancel opens one. Its tax
// step records the calculation in tax_calculations on a connection of its
// own, and a cancel that rolls back leaves that row. It refuses
// (InvalidState, code unbilled_period) a cancel at or after
// current_period_end.
func (e *Engine) priceFinalOnCancel(ctx context.Context, sub domain.Subscription, unpriced unpricedUsage) (finalOnCancel, error) {
	p := finalOnCancel{}

	if sub.Status != domain.SubscriptionCanceled {
		return p, nil
	}
	if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return p, nil
	}
	if sub.CanceledAt == nil {
		return p, nil
	}
	periodStart := *sub.CurrentBillingPeriodStart
	periodEnd := *sub.CurrentBillingPeriodEnd
	canceledAt := *sub.CanceledAt

	// canceled_at at or before period_start is defensive: nothing of this
	// period ran, so there is nothing to bill.
	if !canceledAt.After(periodStart) {
		return p, nil
	}

	// Refuse the cancel (unbilled_period) when canceled_at is at or after
	// period_end: that period ended and was never billed. This function bills
	// only [period_start, canceled_at) inside the period, and no billing run
	// bills a canceled subscription, so the cancel rolls back.
	// subscription.Service.Cancel bills ended periods before it gets here.
	// This refusal catches a cancel whose billing could not run: billing
	// failing, a deadline while billing several ended periods, or a period
	// end passing in between. sub is the row the cancel read; the cancel's
	// compare-and-set on the PeriodSnapshot proves its period is unchanged
	// when it writes.
	if !canceledAt.Before(periodEnd) {
		return finalOnCancel{}, errs.InvalidState(
			"this subscription has a billing period that ended and is not invoiced yet; retry billing for this subscription, then cancel again").
			WithCode("unbilled_period")
	}

	// sub's plan and the invoice currency: the in_arrears proration, the
	// currency resolution and the usage meters read them.
	plans, invoiceCurrency, err := e.resolveBillingInputs(ctx, sub)
	if err != nil {
		return finalOnCancel{}, err
	}

	// Read the tenant's settings once, before the lines and the tax: the
	// whole invoice uses one time zone, and a failed read leaves no orphan
	// tax_calculations row.
	netDays, err := e.netPaymentTermDays(ctx, sub.TenantID)
	if err != nil {
		return finalOnCancel{}, err
	}
	billingLoc, err := e.tenantLocation(ctx, sub.TenantID)
	if err != nil {
		return finalOnCancel{}, err
	}
	// The cancel's final invoice is the last one for this period, so usage
	// it leaves unpriced is billed nowhere. It is left in unpriced for the
	// caller to count after its commit, because the cancel's transaction can
	// still roll back.
	belowZero := netNegativeUsage{}
	lineItems, subtotal, err := e.buildCancelLineItems(ctx, sub, plans, invoiceCurrency, periodStart, canceledAt, billingLoc, unpriced, belowZero)
	if err != nil {
		return finalOnCancel{}, err
	}
	p.periodStart, p.canceledAt, p.belowZero = periodStart, canceledAt, belowZero
	if subtotal <= 0 {
		p.kind = finalOnCancelZero
		return p, nil
	}

	// Apply tax.
	taxApp, err := e.ApplyTaxToLineItems(tax.WithCalculationScope(ctx, "cancel:"+sub.ID+":"+canceledAt.Format(time.RFC3339Nano)), sub.TenantID, sub.CustomerID, invoiceCurrency, subtotal, 0, lineItems)
	if err != nil {
		return finalOnCancel{}, fmt.Errorf("apply tax on cancel: %w", err)
	}
	p.kind = finalOnCancelBill
	p.billingLoc, p.netDays, p.invoiceCurrency = billingLoc, netDays, invoiceCurrency
	p.lineItems, p.taxApp = lineItems, taxApp
	p.now = e.clock.Now(ctx) // the instant the cancel runs at, which its caller bound
	p.dueAt = domain.AddDaysIn(p.now, netDays, billingLoc)
	return p, nil
}

// writeFinalOnCancel writes what priceFinalOnCancel priced on tx, the
// cancel's transaction:
//   - a bill: the invoice with its number, its finalize audit row if it is
//     finalized (a draft, tax pending, gets the row when it is finalized),
//     and the usage-below-zero audit row;
//   - a zero subtotal: only the usage-below-zero row.
//
// Usage below zero is a meter's usage that came out under zero and was billed
// 0. sub is the row the cancel's compare-and-set locked. The Stripe Tax
// commit (CommitTax) and collection are left to the caller, which runs
// FinalizeOnCreateInvoice after the commit.
func (e *Engine) writeFinalOnCancel(ctx context.Context, tx *sql.Tx, sub domain.Subscription, p finalOnCancel) (domain.Invoice, error) {
	// noteBelowZero writes the usage-below-zero audit row (noteNetNegativeTx)
	// on tx, so it commits with the cancel.
	noteBelowZero := func(inv domain.Invoice) error {
		return e.noteNetNegativeTx(ctx, tx, sub, p.belowZero, domain.BillingReasonSubscriptionCancel, p.periodStart, p.canceledAt, inv)
	}
	switch p.kind {
	case finalOnCancelNone:
		return domain.Invoice{}, nil
	case finalOnCancelZero:
		// Subtotal zero or less: write no invoice, only the usage-below-zero
		// row (BillOnCreateTx skips a $0 invoice too).
		if err := noteBelowZero(domain.Invoice{}); err != nil {
			return domain.Invoice{}, fmt.Errorf("usage below zero row (cancel tx): %w", err)
		}
		return domain.Invoice{}, nil
	}

	taxApp := p.taxApp
	totalWithTax := taxApp.SubtotalCents - taxApp.DiscountCents + taxApp.TaxAmountCents
	invoiceNumber, err := e.nextInvoiceNumber(ctx, tx, sub.TenantID)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("mint invoice number on cancel: %w", err)
	}

	invToCreate := domain.Invoice{
		TenantID:        sub.TenantID,
		CustomerID:      sub.CustomerID,
		SubscriptionID:  sub.ID,
		BillingTimezone: p.billingLoc.String(),
		InvoiceNumber:   invoiceNumber,
		// Tax pending → draft, as for every engine invoice
		// (domain.InvoiceFinalizationStatus).
		Status:        domain.InvoiceFinalizationStatus(taxApp.TaxStatus),
		PaymentStatus: domain.PaymentPending,
		Currency:      p.invoiceCurrency,
		SubtotalCents: taxApp.SubtotalCents,
		DiscountCents: taxApp.DiscountCents,
		// ONE assignment carries every tax fact (see domain/tax_facts.go).
		TaxFacts:           taxApp.TaxFacts,
		TaxInclusive:       taxApp.TaxInclusive,
		TotalAmountCents:   totalWithTax,
		AmountDueCents:     totalWithTax,
		BillingPeriodStart: p.periodStart,
		BillingPeriodEnd:   p.canceledAt,
		IssuedAt:           &p.now,
		DueAt:              &p.dueAt,
		CreatedAt:          p.now,
		NetPaymentTermDays: p.netDays,
		BillingReason:      domain.BillingReasonSubscriptionCancel,
	}
	// Insert the invoice on tx, the cancel's transaction
	// (CancelAtomicWithBill), so it commits with the cancel. A finalized
	// invoice gets its finalize audit row and invoice.finalized (the invoice
	// store) on tx too; a draft (tax pending) gets both when it is finalized.
	// Every error is returned, a unique violation included: the failed
	// statement aborts tx, so the cancel rolls back, as in BillOnCreateTx.
	created, err := e.invoices.CreateInvoiceWithLineItemsTx(ctx, tx, sub.TenantID, invToCreate, p.lineItems)
	if err != nil {
		return domain.Invoice{}, err
	}
	if err := e.emitFinalizeAuditTx(ctx, tx, created); err != nil {
		return domain.Invoice{}, fmt.Errorf("finalize audit (cancel tx): %w", err)
	}
	if err := noteBelowZero(created); err != nil {
		return domain.Invoice{}, fmt.Errorf("usage below zero row (cancel tx): %w", err)
	}
	return created, nil
}

// RetryPendingCharges tries to collect every invoice queued for auto-charge,
// reading the queue pageSize at a time to its end, once per call. The
// scheduler calls it every tick. onPage runs after each page is read; the
// scheduler passes the function that stamps it as alive, because a sweep
// can outlast the interval.
//
// Invoices that stay queued on purpose (a card-less invoice waits for a card)
// do not hold back the ones behind them: the sweep reads the whole queue.
func (e *Engine) RetryPendingCharges(ctx context.Context, pageSize int, onPage func()) (int, []error) {
	return e.retryPendingCharges(ctx, pageSize, onPage, rowBudget)
}

// retryPendingCharges is RetryPendingCharges with each invoice limited to limit.
func (e *Engine) retryPendingCharges(ctx context.Context, pageSize int, onPage func(), limit time.Duration) (int, []error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return 0, []error{err}
	}
	if e.charger == nil || e.paymentSetups == nil {
		return 0, nil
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
		if len(pending) > 0 && onPage != nil {
			onPage() // stamps when a page of invoices is read, before it is worked
		}
		return pending, nil
	}
	listed, charged := 0, 0
	var errs []error
	for inv, err := range walk.Walk(ctx, "ListAutoChargePending", list, autoChargePendingKey, pageSize) {
		if err != nil {
			errs = append(errs, fmt.Errorf("auto-charge sweep: %w", err))
			break
		}
		listed++
		rowCtx, cancel := run.Limit(ctx, limit)
		n, rowErrs := e.processAutoCharge(rowCtx, inv, nil, noPMTriggerSweep)
		cancel()
		charged += n
		for _, rerr := range rowErrs {
			switch {
			case refusedClaim(rerr):
				slog.DebugContext(ctx, "auto-charge: another charge has the invoice", "invoice_id", inv.ID, "error", rerr)
			case errors.Is(rerr, domain.ErrLeftForNextRun): // a later run does it
				slog.WarnContext(ctx, "auto-charge: left for the next run", "invoice_id", inv.ID, "error", rerr)
			default:
				errs = append(errs, rerr)
			}
		}
	}
	if listed > 0 {
		slog.Info("auto-charge sweep", "livemode", live, "listed", listed,
			"charged", charged, "errors", len(errs), "duration_ms", time.Since(start).Milliseconds())
	}
	return charged, errs
}

// autoChargePendingKey is an invoice's place in the auto-charge queue, which
// the sweep reads by (created_at, id).
func autoChargePendingKey(inv domain.Invoice) walk.Key {
	return walk.Key{At: inv.CreatedAt, ID: inv.ID}
}

// failedDunningBackfillCoolOff is how long a failed invoice waits after its
// last update before EnrollFailedWithoutDunning considers it. SettleFailed
// starts dunning itself in the common case; the sweep only catches a crash,
// or a start that failed after all its retries. The payment reconciler waits
// the same way before it reads unknown and processing charges.
const failedDunningBackfillCoolOff = 10 * time.Minute

// EnrollFailedWithoutDunning starts dunning for each finalized invoice that
// has payment_status='failed', an amount due above zero, no dunning run in
// any state (a resolved run counts as one), and a last update over
// failedDunningBackfillCoolOff ago, so none stays failed for good. The
// scheduler runs it (the dunning_backfill reconciler) in ctx's livemode.
// SettleFailed starts dunning after its commit, best-effort. A crash there,
// or a StartDunning that fails after its retries, leaves the invoice failed
// with no run. A later report of the same decline would start it, but Stripe
// may send none. StartDunning is idempotent. Its rows go through
// enrollStalledForDunning, so the adapter swallows a "dunning disabled"
// answer.
func (e *Engine) EnrollFailedWithoutDunning(ctx context.Context, limit int) (int, []error) {
	// List the invoices last updated more than the cool-off ago, by the wall
	// clock: updated_at is a real write time. dunningStarter needs no nil
	// check: MustValidate refuses to boot without it.
	olderThan := time.Now().UTC().Add(-failedDunningBackfillCoolOff) //nolint:forbidigo // wall-clock: the cool-off is a real-world duration against updated_at
	pending, err := e.invoices.ListFailedWithoutDunningRun(ctx, olderThan, limit)
	if err != nil {
		return 0, []error{fmt.Errorf("list failed-without-dunning for backfill: %w", err)}
	}
	return e.enrollStalledForDunning(ctx, pending, domain.DunningCausePaymentFailed)
}

// enrollStalledForDunning starts dunning for each invoice in pending with the
// idempotent StartDunning. Each invoice gets its own instant, from which
// StartDunning counts the first retry. The adapter swallows a "dunning
// disabled" answer as a deliberate skip. Other errors are collected per
// invoice, so one bad row does not stop the loop.
func (e *Engine) enrollStalledForDunning(ctx context.Context, pending []domain.Invoice, cause domain.DunningStartCause) (int, []error) {
	swept := 0
	var errs []error
	for _, inv := range pending {
		rowCtx, cancel := run.Limit(clock.EnsureEffectiveNow(ctx, e.clock), rowBudget) // one instant for this invoice's work; the tick binds none
		err := e.dunningStarter.StartDunning(rowCtx, inv.TenantID, inv.ID, inv.CustomerID, cause)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("enroll invoice %s for dunning: %w", inv.ID, err))
			continue
		}
		swept++
	}
	return swept, errs
}

// stripeConnected reports whether the tenant has Stripe connected in ctx's
// mode (live or test). Its callers, the auto-charge sweep and
// CollectInvoice, always put a mode on ctx; a ctx with none is an error,
// never a guess.
func (e *Engine) stripeConnected(ctx context.Context, tenantID string) (bool, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return false, err
	}
	return e.stripeReady.HasFor(ctx, tenantID, live)
}

// emailInvoiceOnce emails the customer an owed invoice (PDF and hosted page
// link) when Stripe is not connected for its mode, whether or not a card is
// saved: no card can be charged or added online then. It then stamps
// invoice_emailed_at so later sweeps send nothing more. The caller holds the
// invoice's charge hold, so two runs cannot both send.
//
// The invoice is left unstamped, and the next sweep tries again, as for the
// card-setup-link email (NotifyNoPaymentMethod), when:
//   - the customer has no email address;
//   - the send fails or is refused (no SMTP on this server).
//
// A crash between the send and the stamp sends the email once more.
func (e *Engine) emailInvoiceOnce(ctx context.Context, inv domain.Invoice) {
	outcome, err := e.invoiceEmailer.EmailInvoice(ctx, inv.TenantID, inv.ID)
	switch {
	case err != nil:
		slog.Warn("auto-charge: Stripe is not connected and the invoice email was not sent; the next visit tries again",
			"invoice_id", inv.ID, "error", err)
	case outcome == domain.NotifySkippedNoEmail:
		slog.Info("auto-charge: Stripe is not connected; invoice email skipped: customer has no email on file", "invoice_id", inv.ID)
	default:
		if serr := e.invoices.SetInvoiceEmailedAt(ctx, inv.TenantID, inv.ID, e.clock.Now(ctx)); serr != nil {
			slog.Warn("auto-charge: failed to stamp the invoice-emailed marker; the next visit may email it again", "invoice_id", inv.ID, "error", serr)
		}
		slog.Info("auto-charge: Stripe is not connected; invoice email queued", "invoice_id", inv.ID)
	}
}

// processAutoCharge collects one finalized invoice: it applies credits, then
// charges the saved card, settles a zero amount due, or, with no card or no
// Stripe connected, emails the customer and starts dunning. The sweep
// (RetryPendingCharges) calls it for each queued invoice, and CollectInvoice
// once right after a finalize, so collection has one implementation.
//
// Until ChargeInvoice returns, ctx carries one instant for every write about
// this invoice; after it, AtArrival re-dates what this function writes.
//
// at is the instant credits are applied at, and the paid_at of an invoice
// that then owes nothing; nil means the instant on ctx (the sweep). trigger
// labels the no-payment-method email (finalize_no_pm from CollectInvoice,
// auto_charge_retry_no_pm from the sweep).
//
// What a charge's outcome returns:
//   - a card refusal, with a decline_code or without: no error.
//     ChargeInvoice already stamped payment_status='failed' and started
//     dunning, which takes over;
//   - credits that could not be applied, or a transient answer: a
//     chargeNotMade (domain.ErrLeftForNextRun) that says what is left. The
//     sweep logs it and a later run collects the invoice;
//   - Unknown (5xx, network drop, timeout: outcome unresolved), any other
//     refusal by Stripe (a wrong parameter), and non-Stripe errors (config,
//     infrastructure): the error, so the caller counts it. After Unknown,
//     the reconciler follows up on the PaymentIntent.
func (e *Engine) processAutoCharge(ctx context.Context, inv domain.Invoice, at *time.Time, trigger string) (int, []error) {
	// Fix one instant on ctx for every write about this invoice: the one the
	// caller already put on ctx (CollectInvoice after a finalize), else the
	// clock read once now (the sweep).
	ctx = clock.EnsureEffectiveNow(ctx, e.clock)
	charged := 0
	var errs []error
	// Claim nothing once ctx is done (a shutdown, or this replica lost the
	// scheduler's lease). This only stops the sweep: CollectInvoice passes a
	// ctx that is never canceled. No error: the sweep reports the stop once,
	// not as a failed charge for each invoice left.
	if ctx.Err() != nil {
		return charged, errs
	}
	// Claim the invoice's charge hold (ClaimAutoCharge, for 5 minutes), so
	// one run at a time charges it. The claim re-checks that the invoice can
	// still be charged, so an invoice another run charged, or a webhook
	// settled, after the list fails here: before credits are applied and the
	// invoice re-read, which could send Stripe a different idempotency key.
	//
	// The claim is also refused while a charge's result is unknown (the
	// payment reconciler asks Stripe) and while any hold is set, an expired
	// one too (ADR-127): charging now could take a second payment. The
	// stale-hold sweep clears a hold whose run is gone, from what the invoice
	// row says. It runs before this sweep in the same tick.
	hold, cerr := e.invoices.ClaimAutoCharge(ctx, inv.TenantID, inv.ID)
	if cerr != nil {
		errs = append(errs, fmt.Errorf("claim auto-charge %s: %w", inv.ID, cerr))
		return charged, errs
	}
	if !hold.Held() {
		// Refused: another charge attempt has not finished, the customer is
		// paying on the hosted page, or nothing is left to charge. chargeNotMadeFor asks the store which.
		if nerr := e.chargeNotMadeFor(ctx, inv, "another charge of it was running just then, and has since stopped", errChargeClaimRefused); nerr != nil {
			errs = append(errs, nerr)
		}
		return charged, errs
	}
	// release frees this run's charge hold, matched by the value its claim
	// wrote (hold). Every path below that sends no charge calls it; a hold
	// left set waits for the stale-hold sweep. The store runs the release
	// even after a shutdown ends ctx. Call it only before the clock.AtArrival
	// line below: release reads ctx when it runs, and that line rebinds ctx.
	release := func() {
		if err := e.invoices.ReleaseChargeHold(ctx, inv.TenantID, inv.ID, hold); err != nil {
			slog.Warn("auto-charge: releasing the charge hold failed — the invoice waits for the stale-hold sweep",
				"invoice_id", inv.ID, "error", err)
		}
	}
	// Work from the row as it is now, not the list snapshot: a rival
	// collector may have applied credits or sent the no-payment-method
	// email (and stamped no_pm_notified_at) between the list and the claim.
	fresh, err := e.invoices.GetInvoice(ctx, inv.TenantID, inv.ID)
	if err != nil {
		errs = append(errs, fmt.Errorf("reload invoice %s after claim: %w", inv.ID, err))
		release()
		return charged, errs
	}
	inv = fresh

	// settleAt is the instant credits are applied at and a zero-due invoice
	// is paid at: the caller's at when it passed one, else the instant fixed
	// on ctx at the top.
	settleAt := e.clock.Now(ctx)
	if at != nil {
		settleAt = *at
	}
	// Apply the customer's credits before charging, so the charge is never
	// for the amount before credits. ApplyToInvoiceAt is safe to re-run: it
	// takes min(amount_due, current balance), so an invoice already applied
	// or an empty balance applies nothing. If it fails, skip the invoice
	// rather than charge the full amount: auto_charge_pending stays set and a
	// later run retries.
	if e.credits != nil && inv.AmountDueCents > 0 {
		if _, err := e.credits.ApplyToInvoiceAt(ctx, inv.TenantID, inv.CustomerID, inv.ID, inv.AmountDueCents, settleAt, inv.InvoiceNumber); err != nil {
			// Nothing reached Stripe yet: release the hold so a later run
			// can claim the invoice at once.
			release()
			if nerr := e.chargeNotMadeFor(ctx, inv, "its credits could not be applied first", fmt.Errorf("apply credits: %w", err)); nerr != nil {
				errs = append(errs, nerr)
			}
			return charged, errs
		}
		// Refresh: credits may have reduced (or fully covered) amount_due.
		refreshed, err := e.invoices.GetInvoice(ctx, inv.TenantID, inv.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("refresh invoice %s after credit apply: %w", inv.ID, err))
			release() // provably pre-Stripe
			return charged, errs
		}
		inv = refreshed
	}
	if inv.AmountDueCents <= 0 {
		// Nothing owed: born $0, fully covered by credits, or reduced to
		// $0 by a credit note. Settle with no card charge (Stripe parity:
		// zero-amount invoices are marked paid with no payment attempt).
		// The claim admitted only a finalized, pending row, and MarkPaid
		// re-checks status and tax_status under FOR UPDATE, so a draft
		// can't be settled here. MarkPaid also clears the flag.
		// No charge is sent either way, so the hold is released either way.
		_, err := e.invoices.MarkPaid(ctx, inv.TenantID, inv.ID, "", settleAt)
		release()
		if err != nil {
			errs = append(errs, fmt.Errorf("settle zero-due invoice %s: %w", inv.ID, err))
			return charged, errs
		}
		// Resolve any active dunning run here: this settle did not go through
		// invoice.Service, which resolves dunning on its own paths.
		// Best-effort: dunning.processRun's check for a paid invoice is the
		// backstop.
		e.resolveDunningRecovered(ctx, inv.TenantID, inv.ID)
		charged++
		slog.Info("auto-charge: nothing owed, marked paid", "invoice_id", inv.ID)
		return charged, errs
	}

	stripeCusID, stripePMID, err := e.paymentSetups.ResolveForCharge(ctx, inv.TenantID, inv.CustomerID)
	if err != nil {
		// A failed read (a database error, or a missing
		// HARDCOUNT_ENCRYPTION_KEY that fails every customer decrypt) is not
		// "no card": an error, so the sweep logs and counts it. No card
		// resolves to ("", "", nil). Nothing was sent; the release below
		// frees the hold and the invoice stays queued.
		errs = append(errs, fmt.Errorf("resolve payment method for invoice %s: %w", inv.ID, err))
	}
	// Whether Stripe is connected for the invoice's mode (ADR-060
	// amendment 2026-10-30), read before anything is sent or charged. A
	// failed read is not "not connected": nothing is sent or charged, no
	// dunning starts, and the sweep counts the error; the invoice stays
	// queued, so the next visit reads it again.
	connected := false
	if err == nil {
		var rerr error
		if connected, rerr = e.stripeConnected(ctx, inv.TenantID); rerr != nil {
			errs = append(errs, fmt.Errorf("read the Stripe connection for invoice %s: %w", inv.ID, rerr))
			release()
			return charged, errs
		}
	}
	if err != nil || stripePMID == "" || stripeCusID == "" || !connected {
		// No card, or no Stripe to charge one with: email the customer and
		// start dunning. Without Stripe no card can be added or charged
		// online, so the email is the invoice, never a setup link, as for a
		// tenant that collects by sending invoices. That includes a card saved
		// before Stripe was disconnected: charging it fails as "Stripe not
		// configured", and the sweep would skip it on every visit with no
		// email and no dunning run.
		if err == nil && !connected && inv.InvoiceEmailedAt == nil {
			e.emailInvoiceOnce(ctx, inv)
		}
		// Send the card-setup-link email once (ADR-087) when no card was
		// found (not a failed resolve), Stripe is connected, and
		// no_pm_notified_at is unset; stamping it keeps later sweeps from
		// sending again. An invoice whose resolve failed at finalize gets its
		// email on a later sweep. A customer with no email is left unstamped,
		// so the email goes out once they have an address. The charge hold
		// keeps two runs from both sending. An invoice emailed while Stripe
		// was not connected gets the link on the first sweep after Stripe is
		// connected: its no_pm_notified_at is still unset.
		if err == nil && connected && inv.NoPMNotifiedAt == nil {
			outcome, nerr := e.noPMNotifier.NotifyNoPaymentMethod(ctx, inv.TenantID, inv, trigger)
			switch {
			case nerr != nil:
				slog.Warn("auto-charge retry: no-PM notification failed", "invoice_id", inv.ID, "error", nerr)
			case outcome == domain.NotifySkippedNoEmail:
				slog.Info("auto-charge retry: setup-link email skipped: customer has no email on file", "invoice_id", inv.ID)
			default:
				if serr := e.invoices.SetNoPMNotifiedAt(ctx, inv.TenantID, inv.ID, e.clock.Now(ctx)); serr != nil {
					slog.Warn("auto-charge retry: failed to stamp no-PM notified marker", "invoice_id", inv.ID, "error", serr)
				}
				slog.Info("auto-charge retry: setup-link email queued", "invoice_id", inv.ID)
			}
		}
		// Start no-payment dunning when the invoice is owed after credits and
		// no card was found, so it reaches a final action (cancel or
		// write-off) instead of waiting for good. It starts only here (a
		// decline's dunning starts in ChargeInvoice): only here has the
		// credit step succeeded and still left money owed, under this
		// invoice's charge hold. A job that only read the queue could start
		// dunning on an invoice whose credits were about to cover it, or
		// whose credit apply had just failed.
		// A failed resolve is not "no card", so it starts nothing.
		// StartDunning is idempotent: one run per invoice, ever. The run
		// starts with or without Stripe: without it, its reminders ask
		// the customer to pay the invoice and its retries charge nothing,
		// and it still ends in the policy's final action.
		if err == nil {
			if derr := e.dunningStarter.StartDunning(ctx, inv.TenantID, inv.ID, inv.CustomerID, domain.DunningCauseNoPaymentMethod); derr != nil {
				// Left queued: the next sweep retries the start.
				errs = append(errs, fmt.Errorf("start no-payment dunning for %s: %w", inv.ID, derr))
			}
		}
		// Nothing reached Stripe (no card to charge): release the charge
		// hold, so a card attached now is charged without waiting for the
		// hold to expire. The invoice stays queued on purpose, and the sweep visits
		// it every tick (it reads the whole queue). That visit charges it
		// once a card is attached, settles it if credits arrive, retries an
		// email that was skipped, and starts dunning once the tenant has a
		// policy.
		release()
		return charged, errs
	}

	// Nothing is sent that the run has no time to hear of and save: the card
	// would be charged and the invoice unknown until its webhook.
	if end, ok := ctx.Deadline(); ok && time.Until(end) < chargeLimit+settleRoom {
		release()
		if nerr := e.chargeNotMadeFor(ctx, inv, "too little time was left to charge it and save the result", errRunEnding); nerr != nil {
			errs = append(errs, nerr)
		}
		return charged, errs
	}

	chargeCtx, cancel := context.WithTimeout(ctx, chargeLimit)
	_, err = e.charger.ChargeInvoice(chargeCtx, inv.TenantID, inv, hold, stripeCusID, stripePMID)
	cancel()
	ctx = clock.AtArrival(ctx, e.clock) // Stripe's answer is in: see the doc comment
	if err != nil {
		// Below Stripe's minimum charge: not a decline and not an error of
		// this sweep. The charger recorded it (the invoice stays pending,
		// out of this queue, with the operator's notice) and ended any
		// payment recovery on it; nothing else is owed here.
		if errors.Is(err, domain.ErrBelowMinimumCharge) {
			slog.Info("auto-charge: Stripe refused the amount as below its minimum charge; left for the operator",
				"invoice_id", inv.ID)
			return charged, errs
		}
		// A definite failure (a decline, or Stripe refused the charge
		// outright): ChargeInvoice recorded payment_status='failed' and
		// started dunning:
		//   - a decline through SettleFailed, which its
		//     payment_intent.payment_failed webhook also runs;
		//   - a failure with no PaymentIntent through
		//     stampFailedWithoutPayment.
		// EnrollFailedWithoutDunning starts a run whose start was lost.
		// Clear auto_charge_pending: dunning's retry schedule drives every
		// later attempt, so the sweep never retries it too (ADR-116).
		//
		// Cleared even if the charger could not record 'failed' (it logs
		// CRITICAL then). Keeping the invoice queued would re-charge it
		// under the same idempotency key with rebuilt parameters (amount
		// after credits, a swapped card), which
		// Stripe rejects as an idempotency conflict, and that parks the
		// invoice as unknown for good. Dunning's run, which retries under
		// its own key, and the payment_failed webhook take it from here: the
		// charge call wrote its attempt row before reporting, so the webhook
		// records the decline as the invoice's newest attempt.
		var pe *payment.PaymentError
		if errors.As(err, &pe) && !pe.Unknown {
			if err := e.invoices.SetAutoChargePending(ctx, inv.TenantID, inv.ID, false); err != nil {
				// Log and go on: a flag left set does no harm once the
				// charger recorded 'failed', as the sweep lists and claims
				// only invoices whose payment is pending.
				slog.Warn("failed to clear auto_charge_pending", "invoice_id", inv.ID, "error", err)
			}
			// Log a refused card at INFO or WARN: dunning retries it. Return
			// any other refusal (a wrong parameter, a customer or payment
			// method Stripe does not know), so the sweep counts it as an
			// error.
			if level := pe.LogLevel(); level < slog.LevelError {
				slog.LogAttrs(ctx, level, "auto-charge declined; dunning will retry on schedule",
					slog.String("invoice_id", inv.ID), slog.String("decline_code", pe.DeclineCode), slog.Any("error", err))
			} else {
				errs = append(errs, fmt.Errorf("charge invoice %s refused: %w", inv.ID, err))
			}
			return charged, errs
		}
		// Transient (an open breaker, a rate limit, unreadable credentials,
		// a refused Stripe key, an unclear answer before the confirm): no
		// payment was confirmed and dunning is not bumped. Whether a later
		// run can claim the invoice depends on what the charger did with its
		// hold, so chargeNotMadeFor reads the invoice as stored.
		if errors.Is(err, payment.ErrPaymentTransient) {
			if nerr := e.chargeNotMadeFor(ctx, inv, "Stripe could not take the charge just then", err); nerr != nil {
				errs = append(errs, nerr)
			}
			return charged, errs
		}
		// Everything else (Unknown PaymentError or non-Stripe
		// error) escalates, so the sweep counts it.
		errs = append(errs, fmt.Errorf("charge invoice %s: %w", inv.ID, err))
		return charged, errs
	}

	if err := e.invoices.SetAutoChargePending(ctx, inv.TenantID, inv.ID, false); err != nil {
		// Log and go on: a flag left set does no harm once the charger
		// recorded the outcome, as the sweep lists and claims only invoices
		// whose payment is pending.
		slog.Warn("failed to clear auto_charge_pending", "invoice_id", inv.ID, "error", err)
	}
	charged++
	slog.Info("auto-charge retry succeeded", "invoice_id", inv.ID)
	return charged, errs
}

// RetryTaxForInvoice recomputes the tax of a draft invoice and writes the
// new decision atomically. It backs invoice.Service.RetryTax: the operator's
// "Retry tax" action, the tax_retry sweep (RetryPendingTax), and the retries
// started after a Stripe connect or a billing-profile save.
//
// It rewrites the per-line and invoice-level tax fields, so a second call is
// safe; a retry of a pending tax counts in tax_retry_count. A retry that
// succeeds clears TaxPendingReason and TaxErrorCode and lets the draft
// finalize. A retry that fails again writes the new error code, so the
// dashboard banner shows at once whether the fix worked.
//
// It refuses unless:
//   - the invoice is a draft. UpdateTaxAtomic re-checks this under FOR
//     UPDATE: tax can change only on a draft;
//   - tax_status is pending, or the draft's tax calculation has expired (see
//     the body). Only this function checks it: ComputeTaxForInvoice computes
//     tax on a draft whose tax_status is still 'ok'.
//
// then, the caller's step, runs on the tax write's transaction
// (UpdateTaxAtomic): the invoice service finalizes the draft there, so the
// tax and the finalize commit together (ADR-017). An error from then rolls
// the tax write back. The try is still counted when the tax was pending
// (computeAndPersistInvoiceTax).
func (e *Engine) RetryTaxForInvoice(ctx context.Context, tenantID, invoiceID string,
	then func(ctx context.Context, tx *sql.Tx, taxed domain.Invoice) error,
) (domain.Invoice, error) {
	inv, err := e.invoices.GetInvoice(ctx, tenantID, invoiceID)
	if err != nil {
		return domain.Invoice{}, err
	}
	if inv.Status != domain.InvoiceDraft {
		return domain.Invoice{}, errs.InvalidState(fmt.Sprintf(
			"tax retry only valid on draft invoices (current: %s)", inv.Status))
	}
	// Admit two kinds of draft:
	//   - tax_status pending: the usual retry;
	//   - tax_status ok with a calculation that has expired at the provider
	//     (a Stripe Tax calculation lasts 90 days). Finalize refuses such a
	//     draft with "retry tax to refresh, then finalize", so the refresh
	//     must be possible. Recomputing a draft's tax is safe: its totals are
	//     not issued yet.
	//
	// The refresh is narrow; each condition was found against live Stripe:
	//   - no TaxTransactionID: once a transaction is committed, a refresh
	//     makes a second calculation beside it, and the commit's idempotency
	//     key (at most one tax transaction per invoice) then refuses every
	//     later commit;
	//   - proven expired (CheckTaxCalculationUsable, the rule finalize uses):
	//     a calculation still valid has nothing to refresh, and refreshing it
	//     would make a second calculation for nothing.
	okWithExpiredCalc := false
	if inv.TaxStatus == domain.InvoiceTaxOK && inv.TaxCalculationID != "" && inv.TaxTransactionID == "" {
		// PROVEN expired only — a guard that could not read its inputs is not
		// proof, and treating it as such would mint a second calculation.
		if err := e.CheckTaxCalculationUsable(ctx, tenantID, invoiceID, inv.TaxCalculationID); err != nil {
			if errs.Code(err) != "tax_calculation_expired" {
				return domain.Invoice{}, fmt.Errorf("check the draft's tax calculation: %w", err)
			}
			okWithExpiredCalc = true
		}
	}
	if inv.TaxStatus != domain.InvoiceTaxPending && !okWithExpiredCalc {
		return domain.Invoice{}, errs.InvalidState(fmt.Sprintf(
			"tax retry only valid when tax_status is pending, or to refresh a draft's EXPIRED uncommitted calculation (current: %s)", inv.TaxStatus))
	}
	return e.computeAndPersistInvoiceTax(ctx, tenantID, invoiceID, inv, then)
}

// ComputeTaxForInvoice computes (or recomputes) tax for a draft invoice and
// writes it atomically, whatever its tax_status.
//
// The invoice service calls it at finalize for an invoice an operator made
// (domain.Invoice.OperatorComposed: BillingReason "" or manual). An invoice
// billing builds carries its tax from the start. An operator's draft takes
// its lines one at a time and has no tax until it is finalized, as in
// Stripe, which computes tax at finalize.
//
// It shares computeAndPersistInvoiceTax with RetryTaxForInvoice; only the
// check before it differs. RetryTaxForInvoice requires tax_status pending
// (or an expired calculation), because it retries a stuck invoice
// (invoice.Service.RetryTax). This one runs on a fresh draft whose
// tax_status is still the create-time default ('ok'), so it checks only
// that the invoice is a draft.
func (e *Engine) ComputeTaxForInvoice(ctx context.Context, tenantID, invoiceID string) (domain.Invoice, error) {
	inv, err := e.invoices.GetInvoice(ctx, tenantID, invoiceID)
	if err != nil {
		return domain.Invoice{}, err
	}
	if inv.Status != domain.InvoiceDraft {
		return domain.Invoice{}, errs.InvalidState(fmt.Sprintf(
			"tax compute only valid on draft invoices (current: %s)", inv.Status))
	}
	return e.computeAndPersistInvoiceTax(ctx, tenantID, invoiceID, inv, nil)
}

// computeAndPersistInvoiceTax recomputes tax on the invoice's current line
// items and writes the decision atomically with UpdateTaxAtomic. It serves
// RetryTaxForInvoice and ComputeTaxForInvoice, which check the draft and its
// tax_status first. inv is the invoice the caller loaded for that check,
// passed in to save a second read.
//
// The calculation taxes each line's price, not what the line stores
// (storedTaxBasis): with tax-inclusive prices, a line taxed at build stores
// its net, and taxing that net again would take the tax out twice.
//
// The calculation runs on the caller's ctx. The write runs on a ctx the
// caller cannot cancel, for commitBudget, or until the caller's run ends if
// that is earlier (the post-connect retry's last invoice). pgx commits on the
// transaction's ctx, so an end while the commit is in flight can apply it and
// still return an error; the sweeps then do the steps after it. A caller
// canceled during the calculation writes nothing (the ctx.Err check).
//
// When then fails, the write is rolled back and the error returned. The
// failed retry is still counted, on its own ctx (RecordTaxRetryAttempt), and
// given the next retry time the row's last tax error code sets, so the retry
// cap and the backoff still apply. The store counts it only on a draft whose
// tax is still pending: refreshing an expired calculation (tax ok) counts
// nothing. The row keeps its last tax error code.
func (e *Engine) computeAndPersistInvoiceTax(ctx context.Context, tenantID, invoiceID string, inv domain.Invoice,
	then func(ctx context.Context, tx *sql.Tx, taxed domain.Invoice) error,
) (domain.Invoice, error) {
	items, err := e.invoices.ListLineItems(ctx, tenantID, invoiceID)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("list line items: %w", err)
	}

	taxCtx, ts, err := e.loadTaxSettings(ctx, tenantID)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("recompute tax: %w", err)
	}
	// A stored invoice's tax is worked out in the terms it was priced in, not
	// the tenant's setting now: a switch applies to invoices priced after it.
	basis, subtotal, err := storedTaxBasis(inv, items)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("recompute tax: %w", err)
	}
	taxApp, err := e.applyTax(taxCtx, ts, inv.TaxInclusive, tenantID, inv.CustomerID, inv.Currency, subtotal, basis)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("recompute tax: %w", err)
	}
	keepEnteredAmounts(inv, basis, items)

	// Read the net subtotal/discount OFF the taxApp result, mirroring the
	// cycle build path (billOnePeriod). In tax-INCLUSIVE mode the
	// calculation carves tax OUT of the line prices, so
	// taxApp.SubtotalCents is the net and taxApp.TaxAmountCents is the
	// portion already embedded in the prices — adding it onto the prices
	// would double-count tax and overstate the total by ~one tax amount. In
	// tax-EXCLUSIVE mode (the common case) taxApp.SubtotalCents passes
	// through unchanged (== inv.SubtotalCents) and the discount is 0.
	// Persisting the net subtotal/discount keeps subtotal − discount + tax
	// == gross, the same invariant the cycle path maintains.
	totalWithTax := taxApp.SubtotalCents - taxApp.DiscountCents + taxApp.TaxAmountCents
	if totalWithTax < 0 {
		totalWithTax = 0
	}

	update := domain.InvoiceTaxRetryUpdate{
		SubtotalCents: taxApp.SubtotalCents,
		DiscountCents: taxApp.DiscountCents,
		// Copy every tax fact in one struct assignment (domain.TaxFacts), so
		// none is dropped on the way to the row.
		TaxFacts:         taxApp.TaxFacts,
		TotalAmountCents: totalWithTax,
		TaxNextRetryAt:   nextTaxRetry(ctx, taxApp.TaxStatus, taxApp.TaxErrorCode, inv.TaxRetryCount),
		// Count no retry unless tax_status was pending before this
		// computation. On a fresh draft (still the create-time 'ok') this is
		// the first attempt, the finalize-time compute of an operator's
		// invoice; counting it would show "Tax retries: 1" on every healthy
		// one-off invoice. The invoice's prior state decides, not the caller:
		//   - RetryTaxForInvoice on a pending draft counts;
		//   - finalizing again a draft whose first compute failed (now
		//     pending) counts too: that compute is a retry.
		// An invoice billing builds is not computed here when it is built,
		// so the counter means "attempts after the first computation" for
		// both kinds of invoice.
		InitialAttempt: inv.TaxStatus != domain.InvoiceTaxPending,
		// Send the subtotal and discount this computation read.
		// UpdateTaxAtomic refuses the write (invoice_lines_changed) if a line
		// added since changed them.
		BasisSubtotalCents: inv.SubtotalCents,
		BasisDiscountCents: inv.DiscountCents,
	}

	if err := ctx.Err(); err != nil {
		return domain.Invoice{}, fmt.Errorf("recompute tax: %w", err)
	}
	writeCtx, cancel := run.Detach(ctx, commitBudget)
	defer cancel()
	var hookErr error
	var hook func(ctx context.Context, tx *sql.Tx, taxed domain.Invoice) error
	if then != nil {
		hook = func(ctx context.Context, tx *sql.Tx, taxed domain.Invoice) error {
			hookErr = then(ctx, tx, taxed)
			return hookErr
		}
	}
	out, err := e.invoices.UpdateTaxAtomic(writeCtx, tenantID, invoiceID, update, basis, hook)
	if err != nil && hookErr != nil {
		// Count the failed retry, also when the write's budget is what ran out
		// (a lock wait in the finalize).
		countCtx, countCancel := run.Record(ctx)
		defer countCancel()
		next := nextTaxRetry(countCtx, domain.InvoiceTaxPending, inv.TaxErrorCode, inv.TaxRetryCount)
		if rerr := e.invoices.RecordTaxRetryAttempt(countCtx, tenantID, invoiceID, next); rerr != nil {
			slog.ErrorContext(ctx, "tax retry: could not count a try whose finalize failed",
				"tenant_id", tenantID, "invoice_id", invoiceID, "error", rerr)
		}
	}
	return out, err
}

// nextTaxRetry decides whether the reconciler should pick this row
// up again, and when. Three outcomes encoded as a return:
//
//   - ok / exempt: nil → "ready now" (the row leaves the retryable
//     filter anyway because tax_status flips out of pending,
//     so the value doesn't matter; nil keeps the column tidy).
//   - retryable failure (provider_outage / unknown) under cap:
//     now + taxRetryBackoff(attempts). The next reconciler
//     tick that crosses this timestamp picks it up.
//   - non-retryable failure (auth / customer_data / jurisdiction /
//     provider_not_configured): nil. The reconciler skips because
//     the code is outside taxRetryableCodes; nil keeps the row out
//     of any future retry timing logic.
//   - retryable but at-or-over cap: nil. The cap-check in
//     ListPendingTaxRetry stops fetching this row; nil is correct
//     because there's no next retry to schedule.
//
// `attempts` is the number of retries the row has already had
// (i.e. inv.TaxRetryCount BEFORE this retry runs). UpdateTaxAtomic
// increments it server-side.
//
// now is clock.Now(ctx), the instant bound on ctx, so the retry time
// starts from the same instant as the row's other timestamps.
func nextTaxRetry(ctx context.Context, status domain.InvoiceTaxStatus, errCode string, attempts int) *time.Time {
	if status == domain.InvoiceTaxOK {
		return nil
	}
	retryable := false
	for _, c := range taxRetryableCodes() {
		if c == errCode {
			retryable = true
			break
		}
	}
	if !retryable {
		return nil
	}
	// Schedule no next retry when this was the last allowed attempt.
	// attempts is the count before UpdateTaxAtomic adds this one, so it is
	// also this attempt's index in taxRetryBackoff's 0-based schedule.
	if attempts >= maxTaxRetryAttempts-1 {
		return nil
	}
	t := clock.Now(ctx).Add(taxRetryBackoff(attempts))
	return &t
}

// TenantLocation exposes the tenant's billing timezone, the zone the engine's
// period boundaries are computed in (ADR-058), so the subscription handler
// shows a period in it. Wired via subH.SetTenantLocator(engine).
func (e *Engine) TenantLocation(ctx context.Context, tenantID string) (*time.Location, error) {
	return e.tenantLocation(ctx, tenantID)
}

// netPaymentTermDays reads the tenant's net payment terms for an invoice the
// engine writes. 0 is a real setting ("Due on receipt": due_at ==
// issued_at), not "unset": the column is NOT NULL DEFAULT 30, so unset never
// reads as 0. A failed settings read is an error, never a Net 30 guess: a
// wrong due date moves reminders and dunning by up to a year. The caller
// fails instead, and a failed period close is retried (ADR-119). A negative
// value is refused.
func (e *Engine) netPaymentTermDays(ctx context.Context, tenantID string) (int, error) {
	if e.settings == nil {
		return 30, nil // test seam; production always wires settings
	}
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return 0, fmt.Errorf("read tenant net payment terms: %w", err)
	}
	if ts.NetPaymentTerms < 0 {
		return 0, refuse(refusalNetTerms, fmt.Errorf("tenant net payment terms is negative (%d)", ts.NetPaymentTerms))
	}
	return ts.NetPaymentTerms, nil
}

// tenantLocation reads the tenant's billing timezone (the one org-level
// timezone, ADR-077). Every month and year calendar step is computed in it
// (period boundaries and proration denominators, ADR-058), so billing dates
// never depend on the host's time.Local or a time value's own Location.
//
// It returns UTC only when the setting is UTC or unset. A failed settings
// read is an error, never UTC:
//   - a boundary computed in the wrong zone moves hours of usage onto the
//     next or previous month's invoice;
//   - one failed read among several in a period close would mix two zones
//     on one invoice.
//
// An unknown zone name is refused.
func (e *Engine) tenantLocation(ctx context.Context, tenantID string) (*time.Location, error) {
	if e.settings == nil {
		return time.UTC, nil // test seam; production always wires settings
	}
	ts, err := e.settings.Get(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("read tenant timezone: %w", err)
	}
	if ts.Timezone == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(ts.Timezone)
	if err != nil {
		return nil, refuse(refusalTimezone, fmt.Errorf("load tenant timezone %q: %w", ts.Timezone, err))
	}
	return loc, nil
}
