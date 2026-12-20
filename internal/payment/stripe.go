package payment

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/gethardcount/hardcount/internal/audit"
	hardcountauth "github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/payment/breaker"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

// CardDetails holds card info fetched from Stripe for display.
type CardDetails struct {
	PaymentMethodID string
	Brand           string
	Last4           string
	ExpMonth        int
	ExpYear         int
}

// CardFetcher fetches card details from Stripe.
//
// FetchCardDetails returns the NEWEST card saved on the Stripe customer
// (by created time), not Stripe's or Hardcount's default. RecordCheckoutCard
// uses it to find the card a finished Checkout session just saved; it
// reads only and never changes Stripe's default.
//
// FetchCardForPaymentIntent returns the card actually charged on a
// specific PaymentIntent. Used by the payment-succeeded webhook
// handler to stamp the invoice's `payment_card_brand` /
// `payment_card_last4` columns (ADR-020). Works for one-off
// Checkout cards too — the customer doesn't have to save the PM
// for the timeline to show what was charged.
type CardFetcher interface {
	FetchCardDetails(ctx context.Context, stripeCustomerID string) (CardDetails, error)
	FetchCardForPaymentIntent(ctx context.Context, paymentIntentID string) (CardDetails, error)
}

// EmailReceipt sends payment receipt emails. ctx carries livemode so
// the enqueue/brand lookup runs against the right tenant_settings row.
type EmailReceipt interface {
	// SendPaymentReceiptTx enqueues on the settle transaction so the receipt
	// commits with the paid-flip (ADR-040 amendment).
	// credit is set for a top-up: the receipt says what credit was added.
	SendPaymentReceiptTx(ctx context.Context, tx *sql.Tx, tenantID, to string, cc []string, customerName, invoiceNumber string, amountCents int64, currency, publicToken string, credit *domain.TopupCredit) error
}

// CustomerEmailResolver resolves customer contact info for email notifications.
type CustomerEmailResolver interface {
	GetCustomerEmail(ctx context.Context, tenantID, customerID string) (email, displayName string, additionalEmails []string, err error)
}

// EmailPaymentFailed sends "your charge was declined" emails. Hits
// after a Stripe charge attempt actually went through and was
// declined — distinct from EmailPaymentSetup which fires when there's
// no PM on file at finalize (no charge was ever attempted).
type EmailPaymentFailed interface {
	// SendPaymentFailedTx enqueues on the settle transaction (ADR-040
	// amendment). ask selects the copy (domain.DeclineAskOf the decline
	// code): DeclineAskConfirm is the "confirm your payment" email, sent when
	// the bank wants the customer to confirm the payment.
	SendPaymentFailedTx(ctx context.Context, tx *sql.Tx, tenantID, to string, cc []string, customerName, invoiceNumber, reason, publicToken string, ask domain.DeclineAsk) error
}

// Stripe is the payment adapter. It creates PaymentIntents for finalized invoices
// and processes webhook events to update invoice payment status.
//
// This is NOT an abstract "payment provider" interface. Hardcount is Stripe-native.
// If we ever support another provider, we'll refactor — not speculate now.
type Stripe struct {
	client             StripeClient
	invoices           InvoiceUpdater
	webhooks           WebhookStore
	paymentSetups      PaymentSetupStore
	cardFetcher        CardFetcher
	emailReceipt       EmailReceipt
	customerEmail      CustomerEmailResolver
	emailPaymentFailed EmailPaymentFailed
	breaker            *breaker.Breaker // optional; nil = no breaker
	pmAttacher         PaymentMethodAttacher
	customerResolver   CustomerByStripeIDResolver // optional; resolves SetupIntent.customer → hardcount id
	refundUpdater      RefundStatusUpdater        // required; applies async refund-webhook status to a CN (MustHandleRefunds)
	disputes           DisputeRecorder            // required; records charge.dispute.* against the invoice (#979, MustHandleDisputes)
	externalRefunds    ExternalRefundRecorder     // required; records refunds made in Stripe outside Hardcount (ADR-134, MustHandleRefunds)
	clock              clock.Clock                // the server's clock: an event's instant, and a result's time (clock.AtArrival)
	anomalies          PaymentAnomalyRecorder     // required; writes the anomaly marker (ADR-068) and queues its webhook event (MustHaveAnomalyRecorder)
	checkoutSessions   *CheckoutSessionStore      // optional; claim-ledger truth-sync + settle-time expire (ADR-068)
	sessionClients     *StripeClients             // optional; raw mode-keyed clients for session expire calls
	audit              AuditEmitter               // optional; ADR-090 in-tx emission for the checkout-completed PM flip
	keyHealth          StripeKeyHealth            // optional; marks a refused key on the Settings → Payments card
}

// errNothingConfirmed: the charge stopped before its confirm was sent, so no
// money can have moved for this attempt.
var errNothingConfirmed = errors.New("charge stopped before its confirm: nothing charged")

// errStampFailed marks an errNothingConfirmed whose cause is the stamp: the
// PaymentIntent could not be put on the invoice, so it was not confirmed.
var errStampFailed = errors.New("could not put the PaymentIntent on the invoice")

// StripeKeyHealth records that Stripe refused a tenant's key for one mode, so
// Settings → Payments shows it, and clears that notice once a charge goes
// through with the key. Implemented by *tenantstripe.Service; wired via
// SetKeyHealth in wire.go.
type StripeKeyHealth interface {
	MarkKeyRejected(ctx context.Context, tenantID string, livemode bool, stripeMessage string) error
	ClearKeyRejected(ctx context.Context, tenantID string, livemode bool) error
}

// SetKeyHealth wires the Settings mark for a refused key. Optional: nil
// leaves only the metric and the log line.
func (s *Stripe) SetKeyHealth(k StripeKeyHealth) { s.keyHealth = k }

// AuditEmitter is the narrow in-tx audit seam (ADR-090).
type AuditEmitter interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// SetAuditLogger wires in-tx audit emission for the
// checkout.session.completed payment-setup flip — previously that webhook's
// only durable mutation left no audit trail (and payment-mode+save-card had
// no sibling record at all).
func (s *Stripe) SetAuditLogger(a AuditEmitter) { s.audit = a }

// PaymentAnomalyRecorder persists the durable payment-anomaly marker the
// dashboard attention classifier reads (ADR-068), and queues the anomaly's
// webhook event (kind) with data in the same transaction, once per kind and
// charge: it returns false, having written nothing, when the marker already
// names this kind and PaymentIntent. Implemented by *invoice.PostgresStore;
// wired via SetAnomalyRecorder in wire.go.
type PaymentAnomalyRecorder interface {
	RecordPaymentAnomaly(ctx context.Context, tenantID, invoiceID, kind, paymentIntentID string, capturedCents int64, data map[string]any) (bool, error)
}

// SetAnomalyRecorder wires the store that writes each payment anomaly's
// marker and queues its webhook event. Required: without it, every anomaly
// fails its webhook (escalatePaymentAnomaly), and MustHaveAnomalyRecorder
// refuses to boot.
func (s *Stripe) SetAnomalyRecorder(r PaymentAnomalyRecorder) {
	s.anomalies = r
}

// MustHaveAnomalyRecorder panics unless SetAnomalyRecorder was called. The
// recorder is the only path a duplicate charge, a charge in another
// currency or a payment on a voided invoice takes to its marker and its
// webhook event, and anomalies are rare: a dropped wiring line would
// otherwise boot and go unnoticed until the first one failed its webhook.
// The composition root calls it after the wiring, as it does
// webhook.MustWiredOutbox.
func (s *Stripe) MustHaveAnomalyRecorder() {
	if s.anomalies == nil {
		panic("payment.Stripe: no payment anomaly recorder is wired (SetAnomalyRecorder), so no payment anomaly would record its marker or send its webhook event")
	}
}

// SetCheckoutSessionStore wires the claim ledger for webhook truth-sync and
// the settle-time best-effort Stripe expire (ADR-068). clients resolves the
// mode-keyed raw Stripe client for the expire calls (the narrow
// StripeClient interface deliberately has no session surface).
func (s *Stripe) SetCheckoutSessionStore(cs *CheckoutSessionStore, clients *StripeClients) {
	s.checkoutSessions = cs
	s.sessionClients = clients
}

// SetClock wires the server's clock. An event the restore catch-up applies
// binds its instant from it (bindEvent), and a settle reads the result's time
// from it (clock.AtArrival). The router passes the clock the server bills by; the
// default is the machine's.
func (s *Stripe) SetClock(c clock.Clock) {
	s.clock = c
}

// StripeClient is the interface for Stripe API calls.
// In production this wraps stripe-go; in tests it's a mock.
//
// A charge is two calls (sendCharge): CreateUnconfirmedPaymentIntent, which
// moves no money, then ConfirmPaymentIntent on the id Hardcount saved in
// between. So Hardcount knows every PaymentIntent it could have charged, and
// finds out what one did by reading it by id: it never searches Stripe.
type StripeClient interface {
	CreateUnconfirmedPaymentIntent(ctx context.Context, params PaymentIntentParams) (PaymentIntentResult, error)
	ConfirmPaymentIntent(ctx context.Context, paymentIntentID string, params PaymentIntentParams) (PaymentIntentResult, error)
	CancelPaymentIntent(ctx context.Context, paymentIntentID string) error
	GetPaymentIntent(ctx context.Context, paymentIntentID string) (PaymentIntentResult, error)
}

type PaymentIntentParams struct {
	AmountCents int64
	Currency    string
	CustomerID  string // Stripe customer ID
	// PaymentMethodID is the Stripe PaymentMethod to charge, resolved by
	// the caller from Hardcount's payment_methods table (the single source of
	// truth for the customer's default card). Required: the client charges
	// this exact PM and never asks Stripe to pick one. Empty → loud failure.
	PaymentMethodID string
	Description     string
	IdempotencyKey  string
	Metadata        map[string]string
}

type PaymentIntentResult struct {
	ID           string
	Status       string
	ClientSecret string
	// CreatedAt is the PI's Stripe-side creation instant (unix seconds).
	// Populated by the read. Zero when unset.
	CreatedAt int64
	// Purpose is the hardcount_purpose PI metadata (e.g. "topup",
	// "hosted_invoice_pay"). Populated by GetPaymentIntent so the reconciler
	// routes a recovered failure as the webhook does: a hosted Checkout
	// attempt never moves the invoice (ADR-049 Phase 2). Empty for the create
	// response / when unset.
	Purpose string
	// AmountReceivedCents is the amount Stripe actually captured. Populated
	// by GetPaymentIntent so the reconciler's SettleSucceeded carries the
	// real captured figure — it passed a literal 0 pre-2026-07-06, which
	// structurally disabled the ADR-068 payment.amount_mismatch alarm on
	// the webhook-drop backstop path (the settle skips the truth-check
	// when capturedCents == 0).
	AmountReceivedCents int64
	// DeclineCode and PaymentMethodID are the PaymentIntent's
	// last_payment_error decline code (declineCodeOf) and payment_method.id,
	// populated by GetPaymentIntent. The reconciler passes them on when it records a
	// failure, as the webhook does, so a hard decline it is the first to
	// learn of still stops Collect from charging that card (#966).
	DeclineCode     string
	PaymentMethodID string
	// CardMessage is last_payment_error's message when it is a card error
	// (cardErrorMessage), for the customer's payment-failed email.
	CardMessage string
	// InvoiceID is the hardcount_invoice_id metadata every Hardcount PaymentIntent
	// carries (the off-session charge and the hosted page alike). Populated
	// by the read paths.
	InvoiceID string
	// TenantID is the hardcount_tenant_id metadata, which every Hardcount
	// PaymentIntent carries beside InvoiceID. Populated by the read paths.
	// A refund of another tenant's payment on a shared Stripe account is
	// told apart by it (unmatchedRefund).
	TenantID string
	// Charged is set when the PaymentIntent has a charge (latest_charge): some
	// confirm reached the card network, whatever its result. A canceled
	// PaymentIntent without one never asked a bank for money, so ending it
	// is not a failed payment and tells the customer nothing.
	Charged bool
}

// InvoiceUpdater updates invoice payment status.
type InvoiceUpdater interface {
	StampChargeOutcome(ctx context.Context, tenantID, id string, attemptSeq int64, paymentStatus domain.InvoicePaymentStatus, stripePaymentIntentID, lastPaymentError string) (domain.Invoice, bool, error)
	// StampBelowMinimum records Stripe's "below the minimum charge" refusal
	// (domain.ErrBelowMinimumCharge): payment_status 'pending', the
	// auto-charge queue cleared, below_minimum_at and Stripe's sentence, under
	// the same seq CAS as StampChargeOutcome.
	StampBelowMinimum(ctx context.Context, tenantID, id string, attemptSeq int64, lastPaymentError string) (domain.Invoice, bool, error)
	// MarkPaidCardSettlementTransition marks the invoice paid by a card and
	// enqueues payment.succeeded in the same tx as the paid-flip, so that event
	// (the only one bearing the Stripe payment_intent_id) is crash-safe.
	// transitioned is true only when this call moved the invoice into paid:
	// SettleSucceeded gates its post-paid side-effects on it, so a concurrent
	// redelivery of the same charge doesn't fire the receipt email twice.
	// capturedCents is the amount Stripe captured (0 = unknown): when it
	// differs from the amount due, the same transaction records the anomaly
	// and queues payment.amount_mismatch (ADR-068).
	MarkPaidCardSettlementTransition(ctx context.Context, tenantID, id string, stripePaymentIntentID string, paidAt time.Time, capturedCents int64, then func(tx *sql.Tx, fresh domain.Invoice) error) (domain.Invoice, bool, error)
	// MarkPaymentFailedReportingTransition records one report that a
	// PaymentIntent failed. It moves the invoice only for the attempt the
	// invoice is waiting on, and reports whether this was the first notice
	// for that PaymentIntent, so the charge response, a webhook redelivery
	// and the reconciler notify once between them.
	MarkPaymentFailedReportingTransition(ctx context.Context, tenantID, id string, report domain.PaymentFailureReport, then func(tx *sql.Tx, fresh domain.Invoice) error) (domain.Invoice, domain.PaymentFailureResult, error)
	// SetPaymentCard stamps the card brand + last4 used to settle
	// an invoice. Optional — empty values render no sub-line in
	// the timeline. Called by SettleSucceeded after
	// MarkPaidCardSettlementTransition commits. ADR-020.
	SetPaymentCard(ctx context.Context, tenantID, id, brand, last4 string) error
	GetByStripePaymentIntentID(ctx context.Context, tenantID, stripePaymentIntentID string) (domain.Invoice, error)
	Get(ctx context.Context, tenantID, id string) (domain.Invoice, error)
	// ListLineItems reads an unpaid top-up's line for its receipt.
	ListLineItems(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceLineItem, error)
	// StampPendingConfirm puts the charge's PaymentIntent on the invoice as
	// an unknown outcome and records the attempt, only while hold is still
	// the charger's; the charge confirms only if it applied (ADR-137).
	StampPendingConfirm(ctx context.Context, tenantID string, a domain.InvoiceChargeAttempt, hold domain.ChargeHold, attemptSeq int64) (domain.Invoice, bool, error)
	// RecordChargeAttempt writes/upserts one charge-attempt fact
	// (ADR-102): inserted at PI-create time by the charge chokepoint,
	// outcome-resolved by the settle paths keyed on the PI. Best-effort
	// at every call site — the timeline's precedence chain falls back
	// to the webhook row when the attempt row is absent, so a lost
	// write degrades display, never money.
	RecordChargeAttempt(ctx context.Context, tenantID string, a domain.InvoiceChargeAttempt) error
	// ReleaseChargeHold frees the charge hold the caller's claim took,
	// comparing its token (ADR-127). The chokepoint calls it on a decline —
	// Stripe answered, so no charge is in flight and holding it adds no
	// protection — and when the charge can have taken no money: its re-check refused,
	// the breaker was open, the credentials could not be read, or the create
	// got a 429 or a refused key. An unclear outcome of the confirm (unknown
	// / timeout / still-processing / 429) never releases: the confirm may be
	// running at Stripe, and the unknown sweep leaves the invoice alone until
	// the hold has ended. A settle needs no call: its paid write clears the
	// hold.
	ReleaseChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold) error
	// EndUnstampedAttempt ends an attempt that put no PaymentIntent on the
	// invoice. While the hold is the caller's and the counter is the one it
	// read, one compare-and-set clears the hold and moves the counter, so the
	// next charge sends a fresh key; otherwise it only clears the caller's
	// own hold (ADR-137). When its write fails it returns the error and the
	// hold stays.
	EndUnstampedAttempt(ctx context.Context, tenantID, id string, hold domain.ChargeHold, attemptSeq int64) error
	// ConfirmChargeHold is the re-check right before a charge is sent: the
	// caller's hold is still its own with domain.ChargeSendMargin left, and
	// the charge counter is unchanged (ADR-127, ADR-137).
	ConfirmChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold, attemptSeq int64) (bool, error)
}

// WebhookStore persists and queries Stripe webhook events.
//
// Dedup is split across two calls so the dedup marker can be written
// AFTER the business side-effect commits, not before. WasProcessed is
// the read-only pre-check; IngestEvent is the write that both records
// the audit row and claims the dedup slot (ON CONFLICT DO NOTHING).
// HandleWebhook calls IngestEvent only once processing has succeeded
// (or failed permanently) — a transient processing failure persists no
// row, so Stripe's redelivery re-runs the handler instead of being
// short-circuited as a duplicate.
type WebhookStore interface {
	// WasProcessed reports whether an event with this stripe_event_id has
	// already been ingested for the tenant+livemode. Read-only; used as the
	// idempotency pre-check before running side-effects.
	WasProcessed(ctx context.Context, tenantID, stripeEventID string) (bool, error)
	IngestEvent(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) (domain.StripeWebhookEvent, bool, error)
}

func NewStripe(client StripeClient, invoices InvoiceUpdater, webhooks WebhookStore, paymentSetups PaymentSetupStore) *Stripe {
	return &Stripe{client: client, invoices: invoices, webhooks: webhooks, paymentSetups: paymentSetups, clock: clock.Real()}
}

// SetCardFetcher configures card detail fetching from Stripe.
func (s *Stripe) SetCardFetcher(cf CardFetcher) {
	s.cardFetcher = cf
}

// SetEmailReceipt configures payment receipt email sending.
func (s *Stripe) SetEmailReceipt(receipt EmailReceipt, customerEmail CustomerEmailResolver) {
	s.emailReceipt = receipt
	s.customerEmail = customerEmail
}

// SetEmailPaymentFailed configures the post-decline email sender. It
// points the customer at the hosted invoice URL where they can update PM
// and retry. The customer-email
// resolver is shared with the receipt path.
func (s *Stripe) SetEmailPaymentFailed(sender EmailPaymentFailed, customerEmail CustomerEmailResolver) {
	s.emailPaymentFailed = sender
	if s.customerEmail == nil {
		s.customerEmail = customerEmail
	}
}

// SetBreaker wires a global circuit breaker around Stripe calls. When
// set, ChargeInvoice short-circuits with breaker.ErrOpen if the breaker
// is rejecting — the Stripe call is not made, the charge hold is released,
// and the invoice state is left untouched, so the caller tries again later.
func (s *Stripe) SetBreaker(b *breaker.Breaker) {
	s.breaker = b
}

// PaymentMethodAttacher persists a PM row after a Stripe setup_intent
// succeeds. Optional — if nil, setup_intent.succeeded events are logged
// and ack'd but no payment_methods row is created. In practice the
// router always wires paymentmethods.Service here.
//
// makeDefault makes the card the customer's default, the card Hardcount charges
// next: set for a card saved through a Hardcount setup flow (ADR-021). Without
// it the store's rule decides (the first card, or one replacing a default
// the bank refused for good, becomes the default; any other is added beside).
//
// The method name is AttachForWebhook (not AttachFromSetupIntent) so
// paymentmethods.Service can keep its richer AttachFromSetupIntent
// method — returning (PaymentMethod, error) — for tests and direct
// callers, while this package imports nothing from paymentmethods. It
// returns the card as the API shows it, or nil when the card was already
// removed and stays removed (a late event).
//
// eventType is the payment_method.* event the attach reports, with extra
// beside the card. The attacher queues it in the attach's transaction, and
// only when the attach changed the card, so a redelivery sends nothing a
// second time; a removed card sends nothing.
type PaymentMethodAttacher interface {
	AttachForWebhook(ctx context.Context, tenantID, customerID, stripePaymentMethodID string, makeDefault bool, eventType string, extra map[string]any) (*domain.PaymentMethodView, error)
}

// SetPaymentMethodAttacher configures the handler that processes
// setup_intent.succeeded events.
func (s *Stripe) SetPaymentMethodAttacher(a PaymentMethodAttacher) {
	s.pmAttacher = a
}

// CustomerByStripeIDResolver maps a Stripe Customer ID back to the Hardcount
// customer ID. Optional fallback for setup_intent.succeeded: a Checkout
// session in setup mode only carries hardcount_customer_id on the SetupIntent
// when its creator set setup_intent_data.metadata — and not every call site
// does. Rather than depend on that discipline at every session-creation
// site, the webhook resolves the customer from the SetupIntent's `customer`
// field, which Stripe always populates for our customer-scoped setup flows.
// This makes PM persistence authoritative-by-construction instead of
// best-effort-by-metadata.
type CustomerByStripeIDResolver interface {
	CustomerIDByStripeID(ctx context.Context, tenantID, stripeCustomerID string) (string, error)
}

// SetCustomerResolver wires the Stripe-customer → hardcount-customer resolver
// used as the setup_intent.succeeded fallback. Optional: nil leaves the
// handler dependent on SetupIntent metadata alone (test default).
func (s *Stripe) SetCustomerResolver(r CustomerByStripeIDResolver) {
	s.customerResolver = r
}

// RefundStatusUpdater applies an async refund-webhook status (already mapped to a
// Hardcount refund_status) to the credit note carrying stripeRefundID, monotonically.
// Returns errs.ErrNotFound when no credit note matches (foreign/dashboard refund,
// or the row hasn't committed yet).
// payment imports nothing from creditnote; creditnote.Service satisfies this.
type RefundStatusUpdater interface {
	// failureReason is Stripe's failure_reason enum (empty unless failed) —
	// persisted with the transition so refund-failure forensics survive
	// beyond process logs.
	ApplyRefundWebhook(ctx context.Context, tenantID, stripeRefundID string, status domain.RefundStatus, failureReason string) error
}

// SetRefundStatusUpdater wires the async refund-status reconciler used by the
// refund.* / charge.refund.updated webhook handlers. Required:
// MustHandleRefunds refuses to boot without it.
func (s *Stripe) SetRefundStatusUpdater(u RefundStatusUpdater) {
	s.refundUpdater = u
}

// DisputeRecorder records a card dispute snapshot against the invoice whose
// payment was disputed (#979), queuing payment.dispute_opened / .closed in
// the same transaction. Returns errs.ErrNotFound when no Hardcount invoice holds
// the disputed PaymentIntent (a charge the tenant made outside Hardcount).
// payment imports nothing from invoice; *invoice.PostgresStore satisfies it.
type DisputeRecorder interface {
	RecordStripeDispute(ctx context.Context, tenantID string, snap domain.DisputeSnapshot) (domain.DisputeRecordResult, error)
}

// SetDisputeRecorder wires the charge.dispute.* handler's store. Required:
// MustHandleDisputes refuses to boot without it.
func (s *Stripe) SetDisputeRecorder(r DisputeRecorder) {
	s.disputes = r
}

// MustHandleDisputes panics unless SetDisputeRecorder was called. Without it
// every dispute webhook fails its delivery (handleDispute), so a dropped
// wiring line would boot and leave disputes and lost disputes unrecorded
// until someone read Stripe's webhook page. The composition root calls it
// after the wiring, as it does MustHandleRefunds.
func (s *Stripe) MustHandleDisputes() {
	if s.disputes == nil {
		panic("payment.Stripe: dispute webhooks are not wired (SetDisputeRecorder), so no dispute would be recorded against its invoice")
	}
}

// ExternalRefundRecorder records a refund made in Stripe outside Hardcount
// on a Hardcount payment (ADR-134): as an issued credit note whose refund is
// already done, or flagged for the operator, with payment.refunded_in_stripe
// queued in the same transaction. It also moves the refund status of a
// credit note that already holds the refund id. Returns errs.ErrNotFound when
// no Hardcount invoice holds the refund's PaymentIntent (a charge the tenant
// made outside Hardcount); any other error is transient. payment imports
// nothing from creditnote; creditnote.Service satisfies it.
type ExternalRefundRecorder interface {
	RecordStripeRefund(ctx context.Context, tenantID string, snap domain.StripeRefundSnapshot) (domain.StripeRefundRecordResult, error)
}

// SetExternalRefundRecorder wires the recorder for refunds that carry no
// hardcount_cn_id. Required: MustHandleRefunds refuses to boot without it.
func (s *Stripe) SetExternalRefundRecorder(r ExternalRefundRecorder) {
	s.externalRefunds = r
}

// MustHandleRefunds panics unless both refund setters were called. Without
// them every refund webhook fails its delivery (handleRefundUpdated), so a
// dropped wiring line would boot and leave refund statuses unmoved until
// someone read Stripe's webhook page. The composition root calls it after
// the wiring, as it does MustHaveAnomalyRecorder.
func (s *Stripe) MustHandleRefunds() {
	if s.refundUpdater == nil || s.externalRefunds == nil {
		panic("payment.Stripe: refund webhooks are not wired (SetRefundStatusUpdater, SetExternalRefundRecorder), so no refund event would move a credit note or record a refund made in Stripe")
	}
}

// IsUnknownPaymentFailure classifies an error returned from ChargeInvoice
// as a Stripe-side unknown outcome (5xx, timeout, network) — the failure
// category that should feed the circuit breaker. Explicit card declines
// and validation errors return false. Exported so the breaker factory can
// reuse the exact same classification used at the charge site.
func IsUnknownPaymentFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrPaymentTransient) {
		return false // nothing reached Stripe: not an incident signal
	}
	var bm *BelowMinimumError
	if errors.As(err, &bm) {
		return false // Stripe answered at once: the amount, not an outage
	}
	var pe *PaymentError
	if errors.Is(err, errNothingConfirmed) {
		// Stopped before the confirm: only Stripe's own unclear answer to the
		// create is an incident signal, not Hardcount's save failing or its
		// hold having moved on.
		return errors.As(err, &pe) && pe.Unknown
	}
	if errors.As(err, &pe) {
		return pe.Unknown
	}
	// Plain error with no classification — assume unknown to be conservative.
	// A wrapped non-PaymentError from our own code shouldn't happen; if it
	// does we'd rather trip the breaker than miss a real incident.
	return true
}

// ChargeInvoice creates a Stripe PaymentIntent for a finalized invoice.
// The invoice must have a customer with a Stripe customer ID already set up.
// hold is the charge hold the caller's claim returned (ADR-127): the charge
// re-checks it right before sending and sends nothing when it no longer
// holds.
func (s *Stripe) ChargeInvoice(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, stripeCustomerID, stripePaymentMethodID string) (domain.Invoice, error) {
	return s.chargeInvoice(ctx, tenantID, inv, hold, stripeCustomerID, stripePaymentMethodID, "", domain.ChargeTriggerAutoCharge)
}

// ChargeInvoiceNow is the charge someone asked for: "Charge now" in the
// dashboard, or POST /v1/invoices/{id}/collect. It charges exactly as
// ChargeInvoice does: the same PaymentIntent metadata and the same
// idempotency key, so Stripe sees no difference. Only the attempt row's
// trigger differs (charge_now, ADR-128 PR 6): it answers "why was this
// charged?", and the row's actor says who asked.
func (s *Stripe) ChargeInvoiceNow(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, stripeCustomerID, stripePaymentMethodID string) (domain.Invoice, error) {
	return s.chargeInvoice(ctx, tenantID, inv, hold, stripeCustomerID, stripePaymentMethodID, "", domain.ChargeTriggerChargeNow)
}

// ChargeIdempotencyKey is the SINGLE SOURCE for an invoice charge's Stripe
// idempotency key. Exported so tests derive the key from this function instead
// of re-typing the format — a test that hardcodes the shape keeps passing when
// the real key changes, which is the divergence class §3.6 of
// docs/dev/manual-test-strategy.md exists to catch.
//
// The key answers exactly one question: is this call the SAME charge attempt as
// before, or a new one? It must move exactly when an attempt's outcome is
// recorded:
//
//   - a RECORDED decline must get a FRESH key, so a retry after the customer
//     fixes their card isn't handed the declined PI forever (no liveness sink);
//   - a charge whose result was lost (a crash, a shutdown) does NOT
//     rely on the key to avoid a second charge. The key only dedupes the same
//     invoice, counter, card and amount within Stripe's 24 hours; another
//     charge kind, a changed card, a pruned key or the hosted page all go
//     around it (#976). The invoice names the charge's PaymentIntent before
//     the confirm (ADR-137), so no claim admits it until the unknown sweep has
//     read that PaymentIntent. A charge that stopped before then confirmed
//     nothing. After an unclear create or a stamp that did not apply, the
//     charger moves the seq (after a crash, the claim that takes the ended
//     hold does), so the next charge gets a fresh key and is not handed a
//     500 Stripe saved under the old one. A 429 or unreadable credentials
//     keep the seq.
//
// charge_attempt_seq is that signal directly. Three kinds of write move it:
//   - every write of stripe_payment_intent_id, including one that sets it to
//     none;
//   - ending an attempt that took no payment (EndUnstampedAttempt,
//     EndAttemptWithoutPayment);
//   - a claim that takes an ended hold.
//
// Nothing else moves it (migration 0165, ADR-105 amendments, CI-enforced by
// TestChargeAttemptSeqBumpedByEveryPIStamp).
//
// It replaced inv.UpdatedAt, which was a PROXY for the same question and
// answered a much broader one — "did anything at all touch this row?" — making
// every unrelated writer an accidental participant in the payment protocol. A
// tax-commit stamp or a credit application landing in the crash window
// re-seeded the key and minted a second PaymentIntent for an invoice already
// being charged (observed in #677; fixed in #678).
//
// The purpose suffix keeps charges with different PI metadata distinct even
// at the same seq: Stripe answers "same key, different parameters" with a
// 409.
func ChargeIdempotencyKey(invoiceID string, chargeAttemptSeq int64, purpose string) string {
	key := fmt.Sprintf("hardcount_inv_%s_%d", invoiceID, chargeAttemptSeq)
	if purpose != "" {
		key += "_" + purpose
	}
	return key
}

// SentIdempotencyKey is the Idempotency-Key a charge sends to Stripe: the
// charge key plus the card, so charging a different card is a new request.
// Logs name this value, not the bare charge key: it is the one Stripe's
// dashboard finds the request by.
func SentIdempotencyKey(chargeKey, paymentMethodID string) string {
	return chargeKey + "_" + paymentMethodID
}

// chargeSent is what sendCharge hands back: Stripe's answer to the confirm,
// and the invoice as StampPendingConfirm left it (unknown on the charge's
// PaymentIntent, its counter moved).
type chargeSent struct {
	Result  PaymentIntentResult
	Stamped domain.Invoice
}

// confirmError is a confirm that did not succeed, after the invoice was
// stamped unknown on the charge's PaymentIntent (Stamped).
type confirmError struct {
	Stamped domain.Invoice
	Err     error
}

func (e *confirmError) Error() string { return e.Err.Error() }
func (e *confirmError) Unwrap() error { return e.Err }

// sendCharge sends one charge attempt to Stripe in three steps, so the
// invoice names the PaymentIntent before any money can move (ADR-137):
//
//  1. create the PaymentIntent unconfirmed under the attempt's key (no money);
//  2. put it on the invoice as an unknown outcome and record the attempt
//     (StampPendingConfirm: one compare-and-set on the invoice row, which
//     applies only while hold is still this charger's);
//  3. confirm it (money moves).
//
// A failure before step 3 is the create's own refusal (a refused key, below
// Stripe's minimum, an invalid request), or errNothingConfirmed wrapping
// anything else: nothing was charged, and the invoice is as the claim left
// it. A failure of step 3 is a *confirmError: the invoice already says
// "unknown on this PaymentIntent", which holds whatever the confirm did, so
// nothing needs saving afterwards and the unknown sweep reads the
// PaymentIntent by id.
func (s *Stripe) sendCharge(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, trigger domain.ChargeAttemptTrigger, params PaymentIntentParams) (chargeSent, error) {
	created, err := s.client.CreateUnconfirmedPaymentIntent(ctx, params)
	if err != nil {
		var pe *PaymentError
		var ke *StripeKeyError
		var bm *BelowMinimumError
		if errors.As(err, &ke) || errors.As(err, &bm) || (errors.As(err, &pe) && !pe.Unknown) {
			return chargeSent{}, err
		}
		return chargeSent{}, fmt.Errorf("%w: create: %w", errNothingConfirmed, err)
	}
	stamped, ok, err := s.invoices.StampPendingConfirm(ctx, tenantID, domain.InvoiceChargeAttempt{
		InvoiceID:             inv.ID,
		StripePaymentIntentID: created.ID,
		Trigger:               trigger,
		Outcome:               domain.ChargeAttemptPending,
		StripePaymentMethodID: params.PaymentMethodID,
		AmountCents:           params.AmountCents,
		OccurredAt:            time.Now().UTC(),
	}, hold, inv.ChargeAttemptSeq)
	if err != nil {
		return chargeSent{}, fmt.Errorf("%w: %w %s: %w", errNothingConfirmed, errStampFailed, created.ID, err)
	}
	if !ok {
		return chargeSent{}, fmt.Errorf("%w: %w %s: the hold is no longer this charger's, or the invoice changed", errNothingConfirmed, errStampFailed, created.ID)
	}
	res, err := s.client.ConfirmPaymentIntent(ctx, created.ID, params)
	if err != nil {
		return chargeSent{Stamped: stamped}, &confirmError{Stamped: stamped, Err: err}
	}
	return chargeSent{Result: res, Stamped: stamped}, nil
}

// chargeInvoice is the one charge path. purpose is the PaymentIntent's
// hardcount_purpose metadata, which Stripe sees and the idempotency key carries;
// trigger is the attempt row's trigger_source, which only Hardcount sees.
func (s *Stripe) chargeInvoice(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, stripeCustomerID, stripePaymentMethodID, purpose string, trigger domain.ChargeAttemptTrigger) (domain.Invoice, error) {
	// notSent frees the hold and returns err, for a refusal before anything
	// is sent to Stripe.
	notSent := func(why string, err error) (domain.Invoice, error) {
		s.releaseUnsentHold(ctx, tenantID, inv.ID, hold, why)
		return domain.Invoice{}, err
	}
	// Finalized, or an unpaid top-up (ADR-113: nothing
	// initiates money against a written-off or voided invoice). This belt gate is not redundant with
	// the claims: every claim reads BEFORE the handler re-reads the invoice,
	// and a void refuses only while the charge hold is live (#975), so a void
	// that lands after the hold lapsed (a charger stalled past five minutes)
	// arrives here.
	if !inv.OpenForPayment() {
		return notSent("invoice not open", errs.InvalidState(fmt.Sprintf("can only charge a finalized invoice, current status: %s", inv.Status)).WithCode("not_payable"))
	}
	// Nor a top-up past its pay window: the charge would start after it.
	if inv.TopupTooOld(s.clock.Now(ctx)) {
		return notSent("top-up too old", domain.ErrTopupTooOld)
	}
	description := fmt.Sprintf("Invoice %s", inv.InvoiceNumber)
	if inv.UnpaidTopup() {
		purpose, description = piPurposeTopup, "Prepaid credit"
	}
	if inv.AmountDueCents <= 0 {
		return notSent("no amount due", fmt.Errorf("invoice has no amount due"))
	}
	// The exact card to charge is resolved upstream from Hardcount's
	// payment_methods table and passed in explicitly — the charge never
	// defers PM selection to Stripe. A missing PM id is a caller bug
	// (the charge gates require a default PM before reaching here); fail
	// loud rather than letting Stripe pick a card.
	if stripePaymentMethodID == "" {
		return notSent("no payment method", fmt.Errorf("stripe payment method ID is required"))
	}
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return notSent("no mode", err)
	}

	// Seed tenantID on ctx so the per-tenant Stripe client resolver
	// (payment.StripeClients) can look it up. Scheduler / billing-engine
	// driven charges arrive on background ctx without tenant stamped.
	// Livemode is already carried on ctx: authenticated callers set it from
	// the key, and background workers per row or per mode.
	ctx = hardcountauth.WithTenantID(ctx, tenantID)

	// Stable business metadata only — nothing per-HTTP-request. The
	// idempotency key + metadata together form Stripe's dedup contract:
	// same key + same params → cached response; different params → 409
	// conflict. Putting hardcount_request_id (per-call chi ID) in metadata
	// would make every retry attempt see "same key, different params"
	// and 409. Log correlation goes through stripe_payment_intent_id
	// (recorded back on the invoice) instead.
	metadata := map[string]string{
		"hardcount_invoice_id":  inv.ID,
		"hardcount_tenant_id":   tenantID,
		"hardcount_customer_id": inv.CustomerID,
	}
	if inv.InvoiceNumber != "" {
		metadata["hardcount_invoice_number"] = inv.InvoiceNumber
	}
	if purpose != "" {
		metadata["hardcount_purpose"] = purpose
	}
	// Per-attempt idempotency key, built by ChargeIdempotencyKey, which
	// lists the writes that move inv.ChargeAttemptSeq. Each retry after a
	// recorded outcome gets a fresh key, so Stripe creates a new PI rather
	// than returning the cached declined one. The key does not keep two
	// callers (the scheduler and an operator's Collect) from charging one
	// invoice at once. The charge hold does: only the caller holding it may
	// call StampPendingConfirm and then confirm.
	//
	// The `purpose` suffix keeps two charges with different metadata apart
	// when they read the same seq (see ChargeIdempotencyKey).
	idempotencyKey := ChargeIdempotencyKey(inv.ID, inv.ChargeAttemptSeq, purpose)
	params := PaymentIntentParams{
		AmountCents:     inv.AmountDueCents,
		Currency:        inv.Currency,
		CustomerID:      stripeCustomerID,
		PaymentMethodID: stripePaymentMethodID,
		Description:     description,
		IdempotencyKey:  idempotencyKey,
		Metadata:        metadata,
	}
	// Every log line below names the key as Stripe received it.
	sentKey := SentIdempotencyKey(idempotencyKey, stripePaymentMethodID)

	// The re-check right before sending (ADR-127): the hold is still this
	// charger's own with at least ChargeSendMargin left, and the counter its
	// key was built from is unchanged. A charger that stalled past its hold
	// may find another owner took the ended hold and is charging. One whose
	// invoice a webhook settled meanwhile finds the hold cleared or the
	// counter moved (ADR-137). Either way it sends nothing. A failed read is the same answer: nothing has been sent,
	// so the hold is released and the next tick retries.
	ok, cerr := s.invoices.ConfirmChargeHold(ctx, tenantID, inv.ID, hold, inv.ChargeAttemptSeq)
	if cerr != nil || !ok {
		s.releaseUnsentHold(ctx, tenantID, inv.ID, hold, "re-check refused")
		slog.InfoContext(ctx, "charge not sent: this charger no longer holds the invoice, or the invoice changed since it was read",
			"invoice_id", inv.ID, "charge_attempt_seq", inv.ChargeAttemptSeq, "error", cerr)
		if cerr != nil {
			return domain.Invoice{}, &notSentError{cause: "the charge hold could not be read", err: cerr}
		}
		return domain.Invoice{}, &notSentError{cause: "the charge hold was gone, or the invoice had changed"}
	}
	// The send budget: the Stripe call (stripe-go's request and its resends)
	// ends within ChargeSendBudget, which is at most the margin the re-check
	// required. So no request for this attempt can start after its hold ends,
	// and the unknown sweep, which waits for the hold to end, never reads a
	// PaymentIntent whose confirm has yet to be sent. The
	// callers' own deadlines are shorter and still win: auto-charge 30 s, and
	// Collect payment 30 s (the /v1 routes' request timeout, router.go).
	sendCtx, cancelSend := context.WithTimeout(ctx, domain.ChargeSendBudget)
	defer cancelSend()

	var sent chargeSent
	if s.breaker != nil {
		var out any
		out, err = s.breaker.Execute(sendCtx, func(ctx context.Context) (any, error) {
			return s.sendCharge(ctx, tenantID, inv, hold, trigger, params)
		})
		if errors.Is(err, breaker.ErrOpen) {
			// The breaker stopped the charge before any request: nothing was
			// sent, so the hold is released at once.
			s.releaseUnsentHold(ctx, tenantID, inv.ID, hold, "breaker open")
			return domain.Invoice{}, &notSentError{cause: "the circuit breaker is open"}
		}
		if out != nil {
			sent = out.(chargeSent)
		}
	} else {
		sent, err = s.sendCharge(sendCtx, tenantID, inv, hold, trigger, params)
	}
	var ce *confirmError
	if errors.As(err, &ce) {
		return domain.Invoice{}, s.afterConfirmError(ctx, tenantID, ce, hold, purpose, trigger, stripePaymentMethodID, sentKey, live)
	}
	if err != nil {
		return domain.Invoice{}, s.beforeConfirmError(ctx, tenantID, inv, hold, err, trigger, stripePaymentMethodID, sentKey, live)
	}
	s.clearRejectedKey(ctx, tenantID, live)
	result, stamped := sent.Result, sent.Stamped

	slog.Info("payment intent confirmed",
		"invoice_id", inv.ID,
		"payment_intent_id", result.ID,
		"amount_cents", inv.AmountDueCents,
		"request_id", chimw.GetReqID(ctx),
	)
	recordPaymentCharge("succeeded")

	// If already succeeded (the common off-session case), settle through the
	// settlement primitive NOW, without waiting for the webhook. The paid
	// write frees the charge hold. If this write fails the invoice stays
	// unknown on the PaymentIntent, and its webhook or the unknown sweep
	// settles it.
	if result.Status == "succeeded" {
		if serr := s.SettleSucceeded(ctx, tenantID, stamped, result.ID, inv.AmountDueCents, SourceChargeResponse); serr != nil {
			return domain.Invoice{}, &ChargedNotSavedError{PaymentIntentID: result.ID, Cause: serr}
		}
		settled, gerr := s.invoices.Get(ctx, tenantID, inv.ID)
		if gerr != nil {
			inv.PaymentStatus = domain.PaymentSucceeded
			inv.Status = domain.InvoicePaid
			inv.StripePaymentIntentID = result.ID
			return inv, nil
		}
		return settled, nil
	}

	// Stripe is still processing the payment: the invoice follows it as
	// processing, through the same compare-and-set on the counter (P13). On a
	// context detached from the caller unless the caller was cancelled: the
	// deadline can pass while this is written. If the write is lost the
	// invoice stays unknown on the PaymentIntent, which the unknown sweep
	// reads. "Processing" is Stripe's answer, so it is dated when it arrived,
	// as a settle is.
	stampCtx := clock.AtArrival(ctx, s.clock)
	if !errors.Is(ctx.Err(), context.Canceled) {
		var cancelStamp context.CancelFunc
		stampCtx, cancelStamp = run.Record(stampCtx)
		defer cancelStamp()
	}
	current, applied, err := s.invoices.StampChargeOutcome(stampCtx, tenantID, inv.ID, stamped.ChargeAttemptSeq,
		domain.PaymentProcessing, result.ID, "")
	if err != nil {
		return domain.Invoice{}, err
	}
	if !applied {
		logRefusedChargeOutcome(ctx, current, domain.PaymentProcessing, result.ID, sentKey)
		paid := current.Status == domain.InvoicePaid || current.PaymentStatus == domain.PaymentSucceeded
		if !paid && current.StripePaymentIntentID != "" && current.StripePaymentIntentID != result.ID {
			// The invoice names another attempt's PaymentIntent. This
			// payment's failure was settled while the stamp was on its way
			// (by its webhook, which frees the hold), and a later attempt has
			// since put its own PaymentIntent on the invoice: in flight, or
			// already failed. Either way the row describes that attempt, not
			// this charge, so it is not returned as this charge's outcome. A
			// paid row is returned: the invoice is settled.
			//
			// The error is not a decline. This payment's failure was recorded,
			// and its customer told, by the settle that won.
			return domain.Invoice{}, fmt.Errorf("charge of invoice %s: payment %s was settled by another writer during the call, and the invoice now names %s (%s)",
				inv.ID, result.ID, current.StripePaymentIntentID, current.PaymentStatus)
		}
	}
	return current, nil
}

// beforeConfirmError ends a charge that stopped before its confirm: no money
// can have moved, and the invoice is as the claim left it.
func (s *Stripe) beforeConfirmError(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, err error, trigger domain.ChargeAttemptTrigger, stripePaymentMethodID, sentKey string, live bool) error {
	if errors.Is(err, errNothingConfirmed) {
		// No money moved: this charge sent no confirm, and only a
		// PaymentIntent stamped on the invoice is ever confirmed. Both
		// returns in this branch match domain.ErrChargeNotConfirmed, which
		// Collect answers 503.
		//
		// Unreadable credentials or a 429 release the hold and keep the
		// counter (charge_attempt_seq, which the idempotency key is built
		// from), so the next charge sends the same idempotency key. A 429
		// can answer a create that stripe-go resent while Stripe was still
		// running the first send. The same key then hands the next charge
		// that PaymentIntent, not a second one.
		if errors.Is(err, ErrPaymentTransient) {
			s.releaseUnsentHold(ctx, tenantID, inv.ID, hold, "nothing confirmed")
			slog.InfoContext(ctx, "charge stopped before its confirm; nothing was charged", "invoice_id", inv.ID, "error", err)
			return &notConfirmedError{err: err} // its text names the cause
		}
		// Any other error ends the attempt: an unclear answer to the create
		// (a 5xx, a 409, a timeout, a network error), or a stamp that did not
		// apply. EndUnstampedAttempt clears the hold and moves the counter in
		// one write, so the next charge sends a new idempotency key. Under the
		// old key, Stripe could answer with the 500 it saved for it. Nothing
		// confirms a PaymentIntent this create made: this charge stops here,
		// and a charge confirms only the PaymentIntent it created and
		// stamped. So it takes no money.
		//
		// If EndUnstampedAttempt fails, the hold may stay until it ends, at
		// most 5 minutes after the claim. The claim that then takes the ended hold
		// moves the counter itself, so the next charge still sends a new key.
		if eerr := s.invoices.EndUnstampedAttempt(ctx, tenantID, inv.ID, hold, inv.ChargeAttemptSeq); eerr != nil {
			slog.WarnContext(ctx, "could not end a charge attempt that confirmed nothing — the next charge takes the invoice once its hold ends, within 5 minutes",
				"invoice_id", inv.ID, "error", eerr)
		}
		if errors.Is(err, errStampFailed) {
			// The stamp is required before any confirm: one failing on every
			// attempt would leave the invoice uncharged, so it is a warning.
			slog.WarnContext(ctx, "charge stopped before its confirm: the PaymentIntent could not be put on the invoice; nothing was charged",
				"invoice_id", inv.ID, "error", err)
		} else {
			slog.InfoContext(ctx, "charge stopped before its confirm; nothing was charged", "invoice_id", inv.ID, "error", err)
		}
		// Its text says what stopped the charge. It matches ErrPaymentTransient
		// and domain.ErrChargeNotConfirmed only, not what err matched, so no
		// caller reads it as a decline.
		return &notConfirmedError{err: errors.New(errs.Scrub(err.Error()))}
	}
	// Stripe refused the key, or none is connected: the charge is paused, not
	// failed, until a person fixes the key. The error goes back as it is so
	// Collect can say what to fix; errors.Is still finds ErrPaymentTransient.
	var ke *StripeKeyError
	if errors.As(err, &ke) {
		s.releaseUnsentHold(ctx, tenantID, inv.ID, hold, "stripe key unusable")
		s.reportUnusableKey(ctx, tenantID, live, inv.ID, ke)
		return err
	}
	var bm *BelowMinimumError
	if errors.As(err, &bm) {
		return s.recordBelowMinimum(ctx, tenantID, inv, hold, bm, trigger, stripePaymentMethodID)
	}
	// Stripe refused the create itself (an invalid request): a definite
	// failure with no PaymentIntent. Nothing for a webhook to match and
	// nothing to tell the customer, so it is stamped.
	var pe *PaymentError
	if !errors.As(err, &pe) {
		pe = &PaymentError{Message: errs.Scrub(err.Error())}
	}
	recordChargeAttempt(ctx, s.invoices, tenantID, inv, "", trigger, domain.ChargeAttemptFailed, pe.Message,
		chargedCard{paymentMethodID: stripePaymentMethodID, declineCode: pe.DeclineCode})
	s.stampFailedWithoutPayment(ctx, tenantID, inv, pe.Message, sentKey)
	recordPaymentCharge("failed")
	s.releaseAfterAnswer(ctx, tenantID, inv.ID, hold)
	return fmt.Errorf("payment failed: %w", pe)
}

// afterConfirmError ends a charge whose confirm did not succeed. The invoice
// (ce.Stamped) already says unknown on the charge's PaymentIntent.
//
//   - A decline: Stripe answered, so it is reported through SettleFailed, the
//     primitive its webhook and the reconciler also report through, which
//     records it and notifies once between them. The hold is released.
//   - Stripe refused the confirm request itself (an invalid request, not a
//     bank's answer; ConfirmPaymentIntent names the PaymentIntent only on a
//     card error): a definite failure nothing will report, so the invoice is
//     stamped failed with no PaymentIntent, as for a refused create, and the
//     unconfirmed PaymentIntent is canceled.
//   - Anything else (a timeout, a 500, a 409, a 429, a refused key, a caller
//     cancelled): no answer about the payment. Nothing is written: the invoice
//     already says so, the hold stays until it ends, and the unknown sweep
//     then reads the PaymentIntent by id.
func (s *Stripe) afterConfirmError(ctx context.Context, tenantID string, ce *confirmError, hold domain.ChargeHold, purpose string, trigger domain.ChargeAttemptTrigger, stripePaymentMethodID, sentKey string, live bool) error {
	inv := ce.Stamped
	pi := inv.StripePaymentIntentID
	var pe *PaymentError
	if errors.As(ce.Err, &pe) && !pe.Unknown {
		recordChargeAttempt(ctx, s.invoices, tenantID, inv, pi, trigger, domain.ChargeAttemptFailed, pe.Message,
			chargedCard{paymentMethodID: stripePaymentMethodID, declineCode: pe.DeclineCode})
		// ConfirmPaymentIntent names the PaymentIntent only on a card error:
		// set, the bank declined; empty, Stripe refused the request itself.
		if pe.PaymentIntentID != "" {
			seq := inv.ChargeAttemptSeq
			current, res, serr := s.settleDeclineWithRetry(ctx, tenantID, inv, PaymentFailure{
				PaymentIntentID: pi,
				Message:         pe.Message,
				Purpose:         purpose,
				ChargedAtSeq:    &seq,
				DeclineCode:     pe.DeclineCode,
				PaymentMethodID: stripePaymentMethodID,
				CardMessage:     pe.CardMessage,
			})
			switch {
			case serr != nil:
				slog.Error("could not record a declined charge — its webhook or the unknown sweep records it",
					"invoice_id", inv.ID, "stripe_payment_intent_id", pi, "error", serr)
			case !res.Recorded:
				logRefusedChargeOutcome(ctx, current, domain.PaymentFailed, pi, sentKey)
			}
		} else {
			s.stampFailedWithoutPayment(ctx, tenantID, inv, pe.Message, sentKey)
			if cerr := s.client.CancelPaymentIntent(ctx, pi); cerr != nil {
				slog.WarnContext(ctx, "could not cancel the PaymentIntent of a confirm Stripe refused; it stays unconfirmed at Stripe and takes no money",
					"invoice_id", inv.ID, "stripe_payment_intent_id", pi, "error", cerr)
			}
		}
		recordPaymentCharge("failed")
		s.releaseAfterAnswer(ctx, tenantID, inv.ID, hold)
		return fmt.Errorf("payment failed: %w", pe)
	}

	var ke *StripeKeyError
	if errors.As(ce.Err, &ke) {
		s.reportUnusableKey(ctx, tenantID, live, inv.ID, ke)
	}
	unknown := &PaymentError{Message: errs.Scrub(ce.Err.Error()), Unknown: true, PaymentIntentID: pi}
	if pe != nil {
		unknown.Message = pe.Message
	}
	slog.Warn("payment intent outcome unknown — the unknown sweep reads it once the charge hold ends",
		"invoice_id", inv.ID, "stripe_payment_intent_id", pi, "idempotency_key", sentKey, "error", unknown.Message)
	// The timeline's note of what Stripe said, best-effort and detached from
	// a caller whose deadline passed; the invoice itself needs no write.
	noteCtx := ctx
	if !errors.Is(ctx.Err(), context.Canceled) {
		var cancelNote context.CancelFunc
		noteCtx, cancelNote = run.Record(ctx)
		defer cancelNote()
	}
	recordChargeAttempt(noteCtx, s.invoices, tenantID, inv, pi, trigger, domain.ChargeAttemptUnknown, unknown.Message,
		chargedCard{paymentMethodID: stripePaymentMethodID})
	recordPaymentCharge("failed")
	if ke != nil {
		// Still the key error (it must not count as a Stripe failure in the
		// breaker every tenant shares), but one that says the invoice is no
		// longer as it was: it is unknown on the PaymentIntent, and
		// collecting again is refused until the payment has been read.
		return &StripeKeyError{Reason: ke.Reason, Message: ke.Message, AtConfirm: true}
	}
	return fmt.Errorf("payment state unknown: %w", unknown)
}

// releaseAfterAnswer releases the hold once Stripe has answered definitely:
// nothing is in flight. Best-effort: a hold it leaves behind ends on its own.
func (s *Stripe) releaseAfterAnswer(ctx context.Context, tenantID, invoiceID string, hold domain.ChargeHold) {
	if rerr := s.invoices.ReleaseChargeHold(ctx, tenantID, invoiceID, hold); rerr != nil {
		slog.Warn("release charge hold after a definite answer failed — the hold ends on its own within 5 minutes",
			"invoice_id", invoiceID, "error", rerr)
	}
}

// recordBelowMinimum handles Stripe's "below the minimum charge" refusal
// (domain.ErrBelowMinimumCharge), whichever charge got it: auto-charge or
// Collect payment. Stripe made no PaymentIntent, so nothing was charged and
// no webhook or reconciler will report anything. Unlike a decline it marks
// nothing failed and sends no email:
//   - the attempt row records the try and Stripe's sentence (ADR-102), with
//     outcome below_minimum, which the timeline shows as a refusal, not a
//     failed payment;
//   - markBelowMinimum stamps the invoice, and then the charge hold is
//     released: the answer is final.
//
// It returns the refusal for the caller (Collect answers 409
// amount_below_minimum).
func (s *Stripe) recordBelowMinimum(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, bm *BelowMinimumError, trigger domain.ChargeAttemptTrigger, stripePaymentMethodID string) error {
	recordChargeAttempt(ctx, s.invoices, tenantID, inv, "", trigger, domain.ChargeAttemptBelowMinimum, bm.Message,
		chargedCard{paymentMethodID: stripePaymentMethodID})
	// Stamped before the hold is released, so the sweep cannot claim the
	// still-queued invoice in between and ask Stripe again.
	s.markBelowMinimum(ctx, tenantID, inv, bm)
	if rerr := s.invoices.ReleaseChargeHold(ctx, tenantID, inv.ID, hold); rerr != nil {
		slog.WarnContext(ctx, "release charge hold after a below-minimum refusal failed — the hold ends on its own within 5 minutes",
			"invoice_id", inv.ID, "error", rerr)
	}
	return bm
}

// RecordCheckoutBelowMinimum records Stripe refusing the hosted page's
// Checkout Session because the amount is below its minimum charge. For a
// customer with no card it is the first time Hardcount learns this, so it is
// recorded as a charge's refusal is: the invoice is stamped (no Pay button,
// the operator's notice, out of the auto-charge queue). No charge attempt row:
// no charge was made. inv is the invoice as read for the Pay click; its
// charge_attempt_seq is the CAS.
func (s *Stripe) RecordCheckoutBelowMinimum(ctx context.Context, tenantID string, inv domain.Invoice, bm *BelowMinimumError) {
	s.markBelowMinimum(ctx, tenantID, inv, bm)
}

// markBelowMinimum is StampBelowMinimum at the time Stripe's refusal arrived.
func (s *Stripe) markBelowMinimum(ctx context.Context, tenantID string, inv domain.Invoice, bm *BelowMinimumError) {
	ctx = clock.AtArrival(ctx, s.clock) // Stripe's refusal is a result: see SettleFailed
	current, applied, serr := stampBelowMinimumWithRetry(ctx, s.invoices, tenantID, inv, bm.Message)
	switch {
	case serr != nil:
		// Nothing was charged, but the invoice does not say so. A queued
		// invoice stays queued, and the auto-charge sweep's next charge gets
		// the same answer and records it. An invoice out of the queue
		// (Collect on a failed invoice, a card-less invoice's Pay click)
		// keeps its earlier state until it is charged or paid for again;
		// this line is the record.
		slog.ErrorContext(ctx, "could not record that Stripe refused a charge as below its minimum; the invoice keeps its earlier payment state until it is charged again",
			"invoice_id", inv.ID, "tenant_id", tenantID, "error", serr)
		return
	case !applied:
		slog.InfoContext(ctx, "below-minimum refusal not recorded: another outcome was recorded on this invoice during the call, or it is no longer finalized",
			"invoice_id", inv.ID, "payment_status", current.PaymentStatus, "status", current.Status)
		return
	}
	slog.WarnContext(ctx, "Stripe refused to charge this invoice because the amount is below its minimum charge; it stays open and unpaid, with no customer email, until the operator voids it or records a payment",
		"invoice_id", inv.ID, "tenant_id", tenantID, "invoice_number", inv.InvoiceNumber,
		"amount_due_cents", inv.AmountDueCents, "currency", inv.Currency, "stripe_message", bm.Message)

}

// stampBelowMinimumWithRetry is StampBelowMinimum with the bounded retry of
// persistChargeOutcomeWithRetry. A retry after a commit-ambiguous error is
// refused by the first attempt's own seq bump; a refused retry whose row
// carries this stamp at seq+1 is that first attempt, and counts as applied.
// One case fools the check: an earlier refusal left below_minimum_at set, and
// a claim that took this attempt's ended hold moved the seq. A retry that did
// not apply then counts as applied; only the log line differs.
func stampBelowMinimumWithRetry(ctx context.Context, invoices InvoiceUpdater, tenantID string, inv domain.Invoice, message string) (domain.Invoice, bool, error) {
	delays := []time.Duration{0, 100 * time.Millisecond, 500 * time.Millisecond}
	var lastErr error
	for i, d := range delays {
		if d > 0 {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return domain.Invoice{}, false, fmt.Errorf("ctx canceled recording a below-minimum refusal (attempt %d): %w", i+1, ctx.Err())
			}
		}
		current, applied, err := invoices.StampBelowMinimum(ctx, tenantID, inv.ID, inv.ChargeAttemptSeq, message)
		if err != nil {
			lastErr = err
			continue
		}
		if !applied && i > 0 && current.ChargeAttemptSeq == inv.ChargeAttemptSeq+1 && current.BelowMinimumAt != nil &&
			current.PaymentStatus == domain.PaymentPending {
			applied = true
		}
		return current, applied, nil
	}
	return domain.Invoice{}, false, fmt.Errorf("record below-minimum refusal failed after %d attempts: %w", len(delays), lastErr)
}

// releaseUnsentHold frees the hold of a charge that cannot have taken any
// money, so the next charge need not wait for it to end. It keeps
// charge_attempt_seq, so that charge sends the same key. The store runs the
// release even after the caller's context has ended. If the release fails,
// the claim that takes the ended hold moves the seq, and that charge sends
// a new key.
func (s *Stripe) releaseUnsentHold(ctx context.Context, tenantID, invoiceID string, hold domain.ChargeHold, why string) {
	if err := s.invoices.ReleaseChargeHold(ctx, tenantID, invoiceID, hold); err != nil {
		slog.WarnContext(ctx, "release charge hold of a charge that took no money failed — the invoice waits until its hold ends, within 5 minutes",
			"invoice_id", invoiceID, "reason", why, "error", err)
	}
}

// reportUnusableKey tells the operator that charges for this tenant and mode
// are paused until the Stripe key is fixed: a metric, an ERROR line, and, for
// a key Stripe refused, the Settings → Payments notice (the same row a failed
// Connect check writes; reconnecting, or a charge that goes through, clears
// it). A key that is not connected
// has no row to mark. A lost mark is written again by the next charge.
func (s *Stripe) reportUnusableKey(ctx context.Context, tenantID string, livemode bool, invoiceID string, ke *StripeKeyError) {
	recordStripeKeyUnusable(ke.Reason)
	slog.ErrorContext(ctx, "charge not sent: Stripe refused this tenant's API key, or none is connected for this mode. Charges for this tenant and mode are paused (not failed) until the key is fixed under Settings → Payments",
		"tenant_id", tenantID, "livemode", livemode, "invoice_id", invoiceID,
		"reason", ke.Reason, "stripe_message", ke.Message)
	if ke.Reason != StripeKeyRejected || s.keyHealth == nil {
		return
	}
	markCtx, cancel := run.Record(ctx)
	defer cancel()
	msg := ke.Message
	if msg == "" {
		msg = "Stripe refused this API key."
	}
	if err := s.keyHealth.MarkKeyRejected(markCtx, tenantID, livemode, msg); err != nil {
		slog.WarnContext(ctx, "could not show the refused Stripe key in Settings; the next charge tries again",
			"tenant_id", tenantID, "livemode", livemode, "error", err)
	}
}

// clearRejectedKey removes the Settings → Payments refused-key notice after
// Stripe created a PaymentIntent with the stored key, which proves the key
// works. Without it the notice outlived the fix when the key itself did not
// change (a restricted key granted the permission in Stripe), or when a
// charge still running on a rolled key got its 401 after the new key was
// connected. Only a "rejected" mark is cleared; a row without one matches
// nothing. A failed clear is logged; the next charge that goes through
// clears it.
func (s *Stripe) clearRejectedKey(ctx context.Context, tenantID string, livemode bool) {
	if s.keyHealth == nil {
		return
	}
	clearCtx, cancel := run.Record(ctx)
	defer cancel()
	if err := s.keyHealth.ClearKeyRejected(clearCtx, tenantID, livemode); err != nil {
		slog.WarnContext(ctx, "could not clear the refused Stripe key notice in Settings; the next charge that goes through tries again",
			"tenant_id", tenantID, "livemode", livemode, "error", err)
	}
}

// logRefusedChargeOutcome names a charge whose outcome stamp was refused
// because another outcome was recorded while it was in flight (P13). If the
// row now records this attempt's own PaymentIntent, its webhook simply got
// there first. Otherwise this attempt's PaymentIntent is recorded nowhere on
// the invoice: if it captures, its webhook resolves the invoice by metadata —
// a paid invoice then raises payment.duplicate_charge — but if that webhook
// is lost, this line and the charge-attempt row are the only record. An empty
// attemptPI is an attempt whose outcome is unknown and unnamed.
func logRefusedChargeOutcome(ctx context.Context, current domain.Invoice, attempted domain.InvoicePaymentStatus, attemptPI, sentKey string) {
	if attemptPI != "" && current.StripePaymentIntentID == attemptPI {
		slog.InfoContext(ctx, "charge outcome already recorded by its webhook; stamp skipped",
			"invoice_id", current.ID, "payment_intent_id", attemptPI,
			"recorded_payment_status", current.PaymentStatus)
		return
	}
	slog.WarnContext(ctx, "another payment outcome was recorded on this invoice while this charge was in flight; this charge's result was not written over it. If this charge also captured, its webhook raises payment.duplicate_charge on a paid invoice; if no webhook follows, look the charge up in the Stripe dashboard by idempotency key",
		"invoice_id", current.ID,
		"attempted_payment_status", attempted,
		"attempt_payment_intent_id", attemptPI,
		"recorded_payment_status", current.PaymentStatus,
		"recorded_payment_intent_id", current.StripePaymentIntentID,
		"paid_out_of_band", current.PaidOutOfBand,
		"invoice_status", current.Status,
		"idempotency_key", sentKey,
	)
}

// piPurposeTopup tags a saved-card charge of an unpaid top-up. Its decline
// sends the customer no payment-failed email, because the email is sent only
// for a finalized invoice: no bill is owed, and the operator sees the decline
// on the draft.
const piPurposeTopup = "topup"

// PurposeHostedInvoicePay tags a PaymentIntent created by the hosted invoice
// page's Stripe Checkout session. Hardcount never waits on such an attempt — the
// customer drives it while Hardcount's own charges carry on — so its failure is
// recorded on its attempt row and never moves the invoice (SettleFailed).
const PurposeHostedInvoicePay = "hosted_invoice_pay"

// stampFailedWithoutPayment records a definite failure that no PaymentIntent
// reports: Stripe refused the create, or refused the confirm request itself.
// There is nothing for a webhook to match and nothing to tell the customer,
// so the invoice is stamped failed with no PaymentIntent through the counter
// compare-and-set (P13).
func (s *Stripe) stampFailedWithoutPayment(ctx context.Context, tenantID string, inv domain.Invoice, message, sentKey string) {
	ctx = clock.AtArrival(ctx, s.clock) // Stripe's refusal is a result: see SettleFailed
	// The write is refused if another outcome was recorded during the call
	// (P13); fresh is the invoice as it then stands.
	if fresh, applied, perr := persistChargeOutcomeWithRetry(ctx, s.invoices, tenantID, inv, domain.PaymentFailed, "", message); perr == nil {
		if !applied {
			logRefusedChargeOutcome(ctx, fresh, domain.PaymentFailed, "", sentKey)
		}
	} else {
		// Nothing was charged, but the failure is not on the invoice.
		slog.Error("CRITICAL: could not persist a failed charge on the invoice",
			"invoice_id", inv.ID, "idempotency_key", sentKey, "error", perr)
	}
}

// settleDeclineWithRetry reports the charge call's own decline through
// settleFailed with a bounded retry on a store error, mirroring
// persistChargeOutcomeWithRetry: losing this write leaves the decline off the
// invoice until a webhook or the next attempt records it. A retry after a
// commit-ambiguous error is safe — the first attempt's commit left the
// invoice holding this PaymentIntent, so the retry only confirms the notice
// went out once.
func (s *Stripe) settleDeclineWithRetry(ctx context.Context, tenantID string, inv domain.Invoice, f PaymentFailure) (domain.Invoice, domain.PaymentFailureResult, error) {
	delays := []time.Duration{0, 100 * time.Millisecond, 500 * time.Millisecond}
	var lastErr error
	for i, d := range delays {
		if d > 0 {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return domain.Invoice{}, domain.PaymentFailureResult{}, fmt.Errorf("ctx canceled reporting a declined charge (attempt %d): %w", i+1, ctx.Err())
			}
		}
		current, res, err := s.settleFailed(ctx, tenantID, inv, f, SourceChargeResponse)
		if err != nil {
			lastErr = err
			continue
		}
		return current, res, nil
	}
	return domain.Invoice{}, domain.PaymentFailureResult{}, fmt.Errorf("report declined charge failed after %d attempts: %w", len(delays), lastErr)
}

// persistChargeOutcomeWithRetry records a definite failure with no
// PaymentIntent (stampFailedWithoutPayment) with a bounded retry, mirroring
// settleDeclineWithRetry. The caller fails loud if every attempt fails.
//
// The stamp is guarded by the attempt's charge_attempt_seq (P13): applied is
// false, with a nil error, when another outcome was recorded during the call,
// and the returned row is the invoice as it now stands. A retry after a
// commit-ambiguous error is refused by the first attempt's own seq bump; a
// refused retry whose row holds exactly this outcome at seq+1 is that first
// attempt, and counts as applied. One case fools the check: the row already
// held this outcome, and a claim that took this attempt's ended hold moved
// the seq. Only the log line differs.
//
// It writes on the ctx it is handed. An unclear outcome needs no save here:
// StampPendingConfirm, the one writer of payment_status 'unknown', stamped
// the invoice unknown on the PaymentIntent before the confirm (ADR-137).
func persistChargeOutcomeWithRetry(ctx context.Context, invoices InvoiceUpdater, tenantID string, inv domain.Invoice, status domain.InvoicePaymentStatus, piID, message string) (domain.Invoice, bool, error) {
	delays := []time.Duration{0, 100 * time.Millisecond, 500 * time.Millisecond}
	var lastErr error
	for i, d := range delays {
		if d > 0 {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return domain.Invoice{}, false, fmt.Errorf("ctx canceled persisting charge outcome (attempt %d): %w", i+1, ctx.Err())
			}
		}
		current, applied, err := invoices.StampChargeOutcome(ctx, tenantID, inv.ID, inv.ChargeAttemptSeq, status, piID, message)
		if err != nil {
			lastErr = err
			continue
		}
		if !applied && i > 0 && current.ChargeAttemptSeq == inv.ChargeAttemptSeq+1 &&
			current.PaymentStatus == status && current.StripePaymentIntentID == piID {
			applied = true
		}
		return current, applied, nil
	}
	return domain.Invoice{}, false, fmt.Errorf("persist charge outcome failed after %d attempts: %w", len(delays), lastErr)
}

// chargedCard is what the charge call knows about the card on an attempt: the
// card it charged and, for a decline, the bank's decline code (#966).
type chargedCard struct {
	paymentMethodID string
	declineCode     string
}

// recordChargeAttempt best-effort writes the ADR-102 attempt fact, dated by
// the store at ctx's instant: the charge's action. An attempt row is dated
// when the attempt began; its result's time is on the invoice. Best-effort:
// the timeline shows payments only from attempt rows (ADR-103), so a lost
// write leaves this outcome off it. It changes no money.
func recordChargeAttempt(ctx context.Context, invoices InvoiceUpdater, tenantID string, inv domain.Invoice, piID string, trigger domain.ChargeAttemptTrigger, outcome domain.ChargeAttemptOutcome, reason string, card chargedCard) {
	a := domain.InvoiceChargeAttempt{
		InvoiceID:             inv.ID,
		StripePaymentIntentID: piID,
		Trigger:               trigger,
		Outcome:               outcome,
		ProviderReason:        reason,
		DeclineCode:           card.declineCode,
		StripePaymentMethodID: card.paymentMethodID,
		AmountCents:           inv.AmountDueCents,
		OccurredAt:            time.Now().UTC(),
	}
	if err := invoices.RecordChargeAttempt(ctx, tenantID, a); err != nil {
		slog.Warn("record charge attempt failed — the invoice timeline will not show this outcome",
			"invoice_id", inv.ID, "payment_intent_id", piID, "error", err)
	}
}

// HandleWebhook processes a Stripe webhook event and updates the
// corresponding invoice.
//
// Dedup ordering (the fix): the dedup marker is written AFTER the
// business side-effect commits, not before. The pre-2026-06 flow
// committed the dedup row first (IngestEvent's own tx) and then ran the
// handler — so a transient handler failure left a committed dedup row,
// the HTTP layer ack'd 200, and Stripe's redelivery short-circuited as
// a duplicate. The event was silently and permanently dropped.
//
// Now:
//  1. WasProcessed is a read-only idempotency pre-check.
//  2. processEvent runs the side-effect (SettleSucceeded, the
//     failed-payment email, and the rest).
//  3. On a TRANSIENT failure we persist NO row and return the error —
//     the HTTP handler turns that into a 5xx so Stripe redelivers and
//     the handler re-runs. "dedup row exists" now strictly implies
//     "side-effect committed."
//  4. On success OR a PERMANENT failure (the event references an entity
//     that isn't in our DB and never will be — errs.ErrNotFound) we
//     IngestEvent to persist the audit row + claim the dedup slot, then
//     ack. Acking a permanent failure is deliberate: redelivering it
//     forever achieves nothing.
//
// Business side-effects on these paths are idempotent (SettleSucceeded is a
// no-op on an already-paid invoice; the failure notice is sent once per
// PaymentIntent),
// so a redelivery that races a slow first delivery and double-processes
// converges to the same state — the ON CONFLICT DO NOTHING in
// IngestEvent collapses the duplicate audit row.
func (s *Stripe) HandleWebhook(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) error {
	seen, err := s.webhooks.WasProcessed(ctx, tenantID, event.StripeEventID)
	if err != nil {
		return fmt.Errorf("webhook dedup pre-check: %w", err)
	}
	if seen {
		slog.Info("duplicate webhook event, skipping", "stripe_event_id", event.StripeEventID)
		return nil
	}

	if procErr := s.processEvent(ctx, tenantID, event); procErr != nil {
		if isTransientWebhookError(procErr) {
			// No dedup row written — return the error so the HTTP layer
			// responds 5xx and Stripe redelivers the event.
			return procErr
		}
		// Permanent: record the audit row (and claim the dedup slot) so the
		// event shows up in history with its outcome, then ack.
		slog.Warn("webhook permanently unprocessable — acking without retry",
			"stripe_event_id", event.StripeEventID,
			"event_type", event.EventType,
			"error", procErr)
	}

	// Side-effect committed (or permanently un-processable) — claim the
	// dedup slot + persist the audit row.
	if _, _, err := s.webhooks.IngestEvent(ctx, tenantID, event); err != nil {
		return fmt.Errorf("ingest webhook event: %w", err)
	}
	return nil
}

// processEvent runs the side-effect for one webhook event. Returns nil on
// success (including no-op event types). A non-nil error is classified by
// HandleWebhook as transient (redeliver) or permanent (ack) via
// isTransientWebhookError.
func (s *Stripe) processEvent(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) error {
	switch event.EventType {
	case "payment_intent.succeeded":
		return s.handlePaymentSucceeded(ctx, tenantID, event)
	case "payment_intent.payment_failed":
		return s.handlePaymentFailed(ctx, tenantID, event)
	case "checkout.session.completed":
		return s.handleCheckoutCompleted(ctx, tenantID, event)
	case "setup_intent.succeeded":
		return s.handleSetupIntentSucceeded(ctx, tenantID, event)
	case "setup_intent.setup_failed":
		// We don't persist anything for setup_failed — Stripe Elements
		// already surfaced the error to the customer browser. Just log
		// so operators can tell this happened from event history.
		slog.Info("setup_intent.setup_failed",
			"stripe_event_id", event.StripeEventID,
			"failure_message", event.FailureMessage)
		return nil
	case "refund.created", "charge.refund.updated", "refund.updated", "refund.failed":
		// One status-driven handler for all four: each carries a Refund object;
		// the source event is irrelevant once we read Refund.status.
		return s.handleRefundUpdated(ctx, tenantID, event)
	case "charge.dispute.created", "charge.dispute.updated", "charge.dispute.closed":
		// One status-driven handler for all three, like refunds: each event
		// carries the whole Dispute object as it stood when the event was
		// created.
		return s.handleDispute(ctx, tenantID, event)
	default:
		slog.Debug("unhandled webhook event type", "type", event.EventType)
		return nil
	}
}

// bindEvent binds one read of the server's clock for an event that carries
// no instant, so every action the event runs reads one instant. A webhook
// delivery keeps its request's instant; the restore catch-up
// (CatchUp) works through many events and binds none, so each binds here.
func (s *Stripe) bindEvent(ctx context.Context) context.Context {
	return clock.EnsureEffectiveNow(ctx, s.clock)
}

// isTransientWebhookError reports whether a webhook processing error is
// worth a Stripe redelivery. A missing target entity (recordAbsent)
// is permanent — the event references an invoice/customer that isn't in
// our DB, and redelivering won't conjure it — so we ack it. Everything
// else (DB write failure, contention, a downstream timeout) is treated
// as transient: return it, respond 5xx, let Stripe redeliver.
func isTransientWebhookError(err error) bool {
	return !recordAbsent(err)
}

// recordAbsent reports whether err says the record an event names is not
// there: a not-found.
func recordAbsent(err error) bool {
	return errors.Is(err, errs.ErrNotFound)
}

// handleSetupIntentSucceeded re-parses the raw payload to pull out the
// hardcount_customer_id + payment_method fields, then delegates to the
// PaymentMethodAttacher. Re-parsing (instead of adding fields to
// StripeWebhookEvent) keeps the event struct narrow — other consumers
// of the event don't need to know about setup-intent-specific fields.
func (s *Stripe) handleSetupIntentSucceeded(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) error {
	if s.pmAttacher == nil {
		slog.Debug("setup_intent.succeeded: no PaymentMethodAttacher wired, skipping")
		return nil
	}

	raw, ok := event.Payload["raw"].(string)
	if !ok {
		return fmt.Errorf("setup_intent.succeeded: missing raw payload")
	}
	var parsed struct {
		Data struct {
			Object struct {
				ID            string            `json:"id"`
				PaymentMethod string            `json:"payment_method"`
				Customer      string            `json:"customer"`
				Metadata      map[string]string `json:"metadata"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return fmt.Errorf("setup_intent.succeeded: parse payload: %w", err)
	}

	customerID := parsed.Data.Object.Metadata["hardcount_customer_id"]
	pmID := parsed.Data.Object.PaymentMethod
	// A SetupIntent Hardcount created (its Checkout setup sessions stamp
	// hardcount_customer_id in setup_intent_data.metadata: the operator's Add
	// payment method link, and the card-update link before it was removed)
	// saved a card to be charged: it becomes the default (ADR-021). Read before the resolver fallback below, which also
	// lets in SetupIntents Hardcount did not create; their card is added beside.
	fromHardcountSetup := customerID != ""

	// Metadata is best-effort: Stripe Checkout doesn't copy a session's
	// metadata onto the underlying SetupIntent unless the creator set
	// setup_intent_data.metadata. Hardcount's setup sessions do; a SetupIntent
	// Hardcount did not create, or one from a session made before that stamp
	// shipped, carries none. Fall back to the SetupIntent's
	// authoritative `customer` field — always set for our customer-scoped
	// setup flows — so a saved card lands in payment_methods regardless of
	// which flow created the session. A non-NotFound resolver error is
	// transient (return → Stripe redelivers); NotFound (the Stripe customer
	// isn't ours) leaves customerID empty and falls through to the skip below.
	if customerID == "" && s.customerResolver != nil {
		if stripeCustomerID := parsed.Data.Object.Customer; stripeCustomerID != "" {
			resolved, rerr := s.customerResolver.CustomerIDByStripeID(ctx, tenantID, stripeCustomerID)
			if rerr != nil && !errors.Is(rerr, errs.ErrNotFound) {
				return fmt.Errorf("resolve customer by stripe id %s: %w", stripeCustomerID, rerr)
			}
			customerID = resolved
		}
	}

	if pmID == "" {
		// No payment method on the SetupIntent — nothing to attach. Ack.
		slog.Warn("setup_intent.succeeded with no payment_method — skipping",
			"stripe_event_id", event.StripeEventID)
		return nil
	}
	if customerID == "" {
		// The card was saved at Stripe but we can't yet resolve which Hardcount
		// customer it belongs to (no hardcount_customer_id in metadata AND the
		// SetupIntent.customer isn't linked locally yet — a race against the
		// customer↔Stripe-id link-write, or a session created before the
		// setup_intent_data.metadata stamp shipped). Return a NON-ErrNotFound
		// error so HandleWebhook treats it as TRANSIENT: no dedup row is
		// written, the HTTP layer returns 5xx, and Stripe REDELIVERS — by
		// which point the link (or a sibling checkout.session.completed) has
		// resolved the customer. Pre-fix this returned nil → the event was
		// dedup-marked → the saved card was permanently dropped (the invoice
		// then looped in auto-charge retry forever). Stripe bounds redelivery
		// to ~3 days, so a genuinely-foreign event can't redeliver unbounded.
		return fmt.Errorf("setup_intent.succeeded: customer not yet resolvable for stripe customer %q (pm %s) — retry",
			parsed.Data.Object.Customer, pmID)
	}
	ctx = s.bindEvent(ctx)

	// payment_method.attached is queued in the attach's transaction, with the
	// card as it commits, when the attach changed the card (ADR-040, ADR-131).
	pm, err := s.pmAttacher.AttachForWebhook(ctx, tenantID, customerID, pmID, fromHardcountSetup,
		domain.EventPaymentMethodAttached, map[string]any{"stripe_payment_method_id": pmID})
	if errors.Is(err, domain.ErrCardOfAnotherCustomer) {
		// The SetupIntent names this customer for a card another customer
		// owns, which only a SetupIntent made outside Hardcount can do.
		// Nothing was written, and a redelivery would be refused the same
		// way, so the event is acknowledged.
		slog.WarnContext(ctx, "setup_intent.succeeded: the card is saved under another customer, not attached — acking event",
			"stripe_event_id", event.StripeEventID, "customer_id", customerID, "stripe_pm_id", pmID, "error", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("attach payment method: %w", err)
	}

	if pm == nil {
		// The operator removed this card before the event arrived. It stays
		// removed, so nothing was attached and no event names it.
		slog.InfoContext(ctx, "setup_intent.succeeded for a removed card: left removed, no payment_method.attached",
			"stripe_event_id", event.StripeEventID, "customer_id", customerID, "stripe_pm_id", pmID)
		return nil
	}

	slog.Info("payment method attached via setup_intent",
		"stripe_event_id", event.StripeEventID,
		"customer_id", customerID,
		"stripe_pm_id", pmID,
	)
	return nil
}

// refundWebhookRaceWindow bounds redelivery for a refund webhook that arrives
// before its credit note's stripe_refund_id row commits. The create→persist is
// synchronous (the first refund leg, RetryRefund) and beats the async webhook, so this is rare;
// the window just has to comfortably exceed Stripe's first redelivery backoff
// while keeping a genuinely-foreign refund from looping for days.
const refundWebhookRaceWindow = 15 * time.Minute

// disputeWebhookRaceWindow bounds redelivery for a dispute webhook that
// arrives before Hardcount has recorded the payment it disputes (handleDispute).
// Same reasoning and value as refundWebhookRaceWindow: longer than Stripe's
// first redelivery backoff, short enough that a dispute on a payment made
// outside Hardcount does not loop for days.
const disputeWebhookRaceWindow = refundWebhookRaceWindow

// handleRefundUpdated reconciles a refund from its webhook: refund.created,
// refund.updated, refund.failed and charge.refund.updated each carry the
// whole Refund object (https://docs.stripe.com/api/refunds/object), so the
// event type does not matter once Refund.status is read. Re-parses the raw
// payload (data.object is a Refund, NOT the PI-shaped struct HandleWebhook
// pre-parses).
//
// Which refund it is decides the path (ADR-134):
//
//   - metadata hardcount_cn_id is set: Hardcount made it (every refund since
//     the ADR-063 amendment, 2026-08-04, carries it). Its status moves on the
//     credit note holding its id, monotonically. No note holds it yet (the
//     refund call runs after the note's issue commits, so its webhook can
//     arrive first): a young refund asks Stripe to deliver it again, an old
//     one is acknowledged, and Retry refund adopts the refund by its
//     metadata. It is never recorded as a refund made outside Hardcount;
//   - no metadata, with a PaymentIntent: ExternalRefundRecorder records it.
//     That also moves the status of a note that already holds the id (a
//     Hardcount refund from before the metadata, or one this recorded). No
//     invoice holds the PaymentIntent: young asks for redelivery. Old is
//     acknowledged when the PaymentIntent has no Hardcount metadata (a charge
//     made outside Hardcount on the same account); with it, Stripe is asked
//     to deliver it again (unmatchedRefund);
//   - no metadata and no PaymentIntent: as the first case, by refund id
//     only. Hardcount charges only through PaymentIntents (ADR-001), so such
//     a refund is not of a Hardcount payment.
//
// Wall clock against Stripe's clock decides young (refundWebhookRaceWindow):
// the refund's age is real time. An unknown age counts as young. Without the
// two refund setters the delivery fails, so Stripe sends it again; boot
// refuses that wiring (MustHandleRefunds).
func (s *Stripe) handleRefundUpdated(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) error {
	if s.refundUpdater == nil || s.externalRefunds == nil {
		return fmt.Errorf("%s: refund webhooks are not wired (SetRefundStatusUpdater, SetExternalRefundRecorder)", event.EventType)
	}
	raw, ok := event.Payload["raw"].(string)
	if !ok {
		return fmt.Errorf("%s: missing raw payload", event.EventType)
	}
	var parsed struct {
		Data struct {
			Object struct {
				ID            string          `json:"id"`
				Object        string          `json:"object"`
				Status        string          `json:"status"`
				Created       int64           `json:"created"`
				Amount        int64           `json:"amount"`
				Currency      string          `json:"currency"`
				Charge        json.RawMessage `json:"charge"`
				PaymentIntent json.RawMessage `json:"payment_intent"`
				Reason        *string         `json:"reason"`
				// FailureReason is Stripe's reason a refund failed
				// (lost_or_stolen_card, expired_or_canceled_card, …),
				// kept in the audit row.
				FailureReason string            `json:"failure_reason"`
				Metadata      map[string]string `json:"metadata"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return fmt.Errorf("%s: parse payload: %w", event.EventType, err)
	}
	rf := parsed.Data.Object
	if rf.ID == "" {
		return fmt.Errorf("%s: refund payload missing id", event.EventType)
	}
	young := rf.Created == 0 || time.Now().Unix()-rf.Created < int64(refundWebhookRaceWindow.Seconds())
	ownCN := rf.Metadata["hardcount_cn_id"]
	pi := stripeObjectID(rf.PaymentIntent)

	if ownCN == "" && pi != "" {
		snap := domain.StripeRefundSnapshot{
			StripeEventID:         event.StripeEventID,
			EventAt:               event.OccurredAt,
			StripeRefundID:        rf.ID,
			StripePaymentIntentID: pi,
			StripeChargeID:        stripeObjectID(rf.Charge),
			AmountCents:           rf.Amount,
			Currency:              rf.Currency,
			Status:                domain.StripeRefundStatus(rf.Status),
			FailureReason:         rf.FailureReason,
			Young:                 young,
		}
		if rf.Reason != nil {
			snap.Reason = *rf.Reason
		}
		if rf.Created > 0 {
			snap.CreatedAt = time.Unix(rf.Created, 0).UTC()
		}
		return s.recordExternalRefund(ctx, tenantID, event, snap)
	}

	status := domain.StripeRefundStatus(rf.Status).CreditNoteRefundStatus()
	err := s.refundUpdater.ApplyRefundWebhook(ctx, tenantID, rf.ID, status, rf.FailureReason)
	if recordAbsent(err) {
		// No credit note carries this refund id. For Hardcount's own refund
		// (hardcount_cn_id) the note's id has not been saved yet: a young
		// refund gets a bounded redelivery so it can land, and an old one is
		// acknowledged, because Retry refund adopts it by its metadata. Fail
		// toward redelivery when the age is unknown (Created==0, a
		// malformed or partial payload).
		if young {
			return fmt.Errorf("refund %s: no matching credit note yet (recent — retry)", rf.ID)
		}
		if ownCN != "" {
			slog.WarnContext(ctx, "refund webhook for a Hardcount refund whose credit note never saved its id — acknowledged; Retry refund on the credit note adopts it",
				"refund_id", rf.ID, "credit_note_id", ownCN, "stripe_status", rf.Status, "type", event.EventType)
			return nil
		}
		slog.InfoContext(ctx, "refund webhook acknowledged, no matching credit note (not a refund of a Hardcount payment)",
			"refund_id", rf.ID, "stripe_status", rf.Status, "type", event.EventType)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: apply refund status: %w", event.EventType, err)
	}
	slog.InfoContext(ctx, "refund status reconciled from webhook",
		"refund_id", rf.ID, "stripe_status", rf.Status, "hardcount_status", status, "type", event.EventType)
	return nil
}

// unmatchedRefund decides what an old refund whose PaymentIntent no invoice
// holds does. A payment Hardcount made for this tenant carries
// hardcount_invoice_id on its PaymentIntent, and its record can still be on
// its way (a hosted-page payment whose settle has not landed): the delivery
// fails, so Stripe sends it again for up to three days, instead of the
// refund being dropped for good. A PaymentIntent with no Hardcount metadata
// is a charge the tenant made outside Hardcount on the same Stripe account,
// and one whose hardcount_tenant_id names another tenant is that tenant's
// payment on a Stripe account the two share: both are acknowledged. When
// Stripe cannot be asked, the delivery fails too. Logged at Warn either way.
func (s *Stripe) unmatchedRefund(ctx context.Context, tenantID string, event domain.StripeWebhookEvent, refundID, pi, status string) error {
	if s.client == nil {
		slog.WarnContext(ctx, "refund webhook names a payment no Hardcount invoice holds, and Stripe cannot be asked whose it is — Stripe will send it again",
			"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "stripe_payment_intent_id", pi, "status", status)
		return fmt.Errorf("%s: refund %s: payment %s: no Stripe client to ask whose payment it is (retry)", event.EventType, refundID, pi)
	}
	got, err := s.client.GetPaymentIntent(ctx, pi)
	if err != nil {
		slog.WarnContext(ctx, "refund webhook names a payment no Hardcount invoice holds, and reading the payment from Stripe failed — Stripe will send it again",
			"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "stripe_payment_intent_id", pi, "error", err)
		return fmt.Errorf("%s: refund %s: read payment %s: %w", event.EventType, refundID, pi, err)
	}
	if got.TenantID != "" && got.TenantID != tenantID {
		slog.WarnContext(ctx, "refund webhook names another tenant's Hardcount payment on a shared Stripe account — acknowledged",
			"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "stripe_payment_intent_id", pi,
			"payment_tenant_id", got.TenantID, "status", status)
		return nil
	}
	if got.InvoiceID != "" {
		slog.WarnContext(ctx, "refund webhook names a Hardcount payment no invoice holds yet — Stripe will send it again; if it keeps failing, find invoice hardcount_invoice_id and its payment",
			"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "stripe_payment_intent_id", pi,
			"hardcount_invoice_id", got.InvoiceID, "status", status)
		return fmt.Errorf("%s: refund %s: payment %s carries hardcount_invoice_id %s but no invoice holds it yet (retry)",
			event.EventType, refundID, pi, got.InvoiceID)
	}
	slog.WarnContext(ctx, "refund webhook names a payment no Hardcount invoice holds — acknowledged",
		"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "stripe_payment_intent_id", pi, "status", status)
	return nil
}

// recordExternalRefund hands a refund with no hardcount_cn_id to the
// ExternalRefundRecorder (ADR-134). A status Hardcount does not know (Stripe
// added one) fails the delivery so Stripe sends it again, which shows on
// Stripe's webhook page, instead of the refund being dropped; the domain and
// the column's CHECK are extended together. The recorder refuses a refund
// with no amount or no currency, which fails the delivery too.
func (s *Stripe) recordExternalRefund(ctx context.Context, tenantID string, event domain.StripeWebhookEvent, snap domain.StripeRefundSnapshot) error {
	refundID, status := snap.StripeRefundID, string(snap.Status)
	if !snap.Status.Valid() {
		slog.ErrorContext(ctx, "refund webhook carries a status Hardcount does not know — failing the delivery so Stripe redelivers it; add the status to domain.StripeRefundStatus and the invoice_stripe_refunds CHECK",
			"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "status", status)
		return fmt.Errorf("%s: refund %s has unknown status %q", event.EventType, refundID, status)
	}
	res, err := s.externalRefunds.RecordStripeRefund(ctx, tenantID, snap)
	if recordAbsent(err) {
		if snap.Young {
			return fmt.Errorf("%s: refund %s: no invoice holds payment %s yet (recent refund — retry)", event.EventType, refundID, snap.StripePaymentIntentID)
		}
		return s.unmatchedRefund(ctx, tenantID, event, refundID, snap.StripePaymentIntentID, status)
	}
	if err != nil {
		return fmt.Errorf("%s: record refund %s: %w", event.EventType, refundID, err)
	}
	attrs := []any{"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "status", status,
		"recorded", res.Recorded, "applied", res.Applied, "credit_note_id", res.CreditNoteID}
	if res.Refund != nil {
		attrs = append(attrs, "invoice_id", res.Refund.InvoiceID, "outcome", string(res.Refund.Outcome),
			"review_reason", string(res.Refund.ReviewReason))
	}
	slog.InfoContext(ctx, "refund made in Stripe recorded from webhook", attrs...)
	return nil
}

// handleDispute records a charge.dispute.* event against the Hardcount invoice
// whose payment was disputed (#979). It records and reports; it never changes
// the invoice's payment status and never moves money. Re-parses the raw
// payload: data.object is a Dispute (https://docs.stripe.com/api/disputes/object),
// whose own metadata is empty, so the event arrives without hardcount_tenant_id
// and the handler admits it on the endpoint's tenant (endpointAuthoritativeEvent).
//
// Outcomes:
//   - recorded, or already recorded (a redelivery, or an older event arriving
//     after a newer one): nil, and HandleWebhook writes the dedup row;
//   - no Hardcount invoice holds the disputed PaymentIntent, and the dispute is
//     older than disputeWebhookRaceWindow: an ErrNotFound error, which
//     HandleWebhook acknowledges with its audit row. The tenant can charge
//     cards outside Hardcount on the same Stripe account;
//   - the same, but the dispute is younger (Hardcount may not have recorded its
//     own payment yet): an error, so Stripe redelivers it;
//   - a status Hardcount does not know (Stripe added one) or a body it cannot
//     read: an error, so the delivery fails and Stripe redelivers it, which
//     shows on Stripe's webhook page, instead of the dispute being dropped;
//   - a store error: an error, so Stripe redelivers.
//
// Without a dispute recorder the delivery fails, so Stripe sends it again;
// boot refuses that wiring (MustHandleDisputes).
func (s *Stripe) handleDispute(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) error {
	if s.disputes == nil {
		return fmt.Errorf("%s: dispute webhooks are not wired (SetDisputeRecorder)", event.EventType)
	}
	raw, ok := event.Payload["raw"].(string)
	if !ok {
		return fmt.Errorf("%s: missing raw payload", event.EventType)
	}
	var parsed struct {
		Data struct {
			Object struct {
				ID              string          `json:"id"`
				Object          string          `json:"object"`
				Amount          int64           `json:"amount"`
				Currency        string          `json:"currency"`
				Charge          json.RawMessage `json:"charge"`
				PaymentIntent   json.RawMessage `json:"payment_intent"`
				Reason          string          `json:"reason"`
				Status          string          `json:"status"`
				Created         int64           `json:"created"`
				EvidenceDetails *struct {
					DueBy *int64 `json:"due_by"`
				} `json:"evidence_details"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return fmt.Errorf("%s: parse payload: %w", event.EventType, err)
	}
	dp := parsed.Data.Object
	if dp.ID == "" || dp.Object != "dispute" {
		return fmt.Errorf("%s: data.object is not a dispute (object %q, id %q)", event.EventType, dp.Object, dp.ID)
	}
	status := domain.DisputeStatus(dp.Status)
	if !status.Valid() {
		slog.ErrorContext(ctx, "dispute webhook carries a status Hardcount does not know — failing the delivery so Stripe redelivers it; add the status to domain.DisputeStatus and the invoice_disputes CHECK",
			"stripe_event_id", event.StripeEventID, "stripe_dispute_id", dp.ID, "status", dp.Status)
		return fmt.Errorf("%s: dispute %s has unknown status %q", event.EventType, dp.ID, dp.Status)
	}
	if dp.Currency == "" || dp.Amount < 0 {
		return fmt.Errorf("%s: dispute %s has no currency or a negative amount", event.EventType, dp.ID)
	}
	pi := stripeObjectID(dp.PaymentIntent)
	if pi == "" {
		// Hardcount charges only through PaymentIntents (ADR-001), so a dispute
		// on a charge without one is not on a Hardcount payment.
		return fmt.Errorf("%s: dispute %s names no payment intent: %w", event.EventType, dp.ID, errs.ErrNotFound)
	}
	snap := domain.DisputeSnapshot{
		StripeEventID:         event.StripeEventID,
		EventAt:               event.OccurredAt,
		StripeDisputeID:       dp.ID,
		StripeChargeID:        stripeObjectID(dp.Charge),
		StripePaymentIntentID: pi,
		Status:                status,
		Reason:                dp.Reason,
		AmountCents:           dp.Amount,
		Currency:              dp.Currency,
		OpenedAt:              time.Unix(dp.Created, 0).UTC(),
	}
	if dp.EvidenceDetails != nil && dp.EvidenceDetails.DueBy != nil && *dp.EvidenceDetails.DueBy > 0 {
		due := time.Unix(*dp.EvidenceDetails.DueBy, 0).UTC()
		snap.EvidenceDueBy = &due
	}

	res, err := s.disputes.RecordStripeDispute(ctx, tenantID, snap)
	if recordAbsent(err) {
		// No invoice holds the payment yet. It can be a Hardcount payment whose
		// record has not committed: a hosted-page payment before its settle,
		// an off-session charge before its attempt row (written after Stripe
		// answers). Stripe's test dispute cards open the dispute right after
		// the charge. So a dispute younger than the race window, or of unknown
		// age, fails the delivery and Stripe sends it again, as a young refund
		// does (handleRefundUpdated); an older one is acknowledged as not
		// Hardcount's, with its audit row.
		// Wall clock against Stripe's clock: the dispute's age is real time.
		if dp.Created == 0 || time.Now().Unix()-dp.Created < int64(disputeWebhookRaceWindow.Seconds()) {
			return fmt.Errorf("%s: dispute %s: no invoice holds payment %s yet (recent dispute — retry)", event.EventType, dp.ID, pi)
		}
		slog.WarnContext(ctx, "dispute webhook names a payment no Hardcount invoice holds — acknowledged; if it is a Hardcount charge, find the invoice by this payment intent",
			"stripe_event_id", event.StripeEventID, "stripe_dispute_id", dp.ID,
			"stripe_payment_intent_id", pi, "status", dp.Status)
		return fmt.Errorf("%s: dispute %s: %w", event.EventType, dp.ID, err)
	}
	if err != nil {
		return fmt.Errorf("%s: record dispute %s: %w", event.EventType, dp.ID, err)
	}
	slog.InfoContext(ctx, "dispute recorded from webhook",
		"stripe_event_id", event.StripeEventID, "stripe_dispute_id", dp.ID,
		"invoice_id", res.Dispute.InvoiceID, "status", res.Dispute.Status,
		"applied", res.Applied, "opened", res.Opened, "closed", res.Closed)
	return nil
}

func (s *Stripe) handlePaymentSucceeded(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) error {
	if event.PaymentIntentID == "" {
		return fmt.Errorf("payment_intent.succeeded event missing payment_intent_id")
	}

	inv, err := s.invoices.GetByStripePaymentIntentID(ctx, tenantID, event.PaymentIntentID)
	if err != nil && event.InvoiceID != "" {
		inv, err = s.invoices.Get(ctx, tenantID, event.InvoiceID)
	}
	if err != nil {
		return fmt.Errorf("find invoice for PI %s: %w", event.PaymentIntentID, err)
	}
	ctx = s.bindEvent(ctx)

	// Webhook is one of the discover-then-settle entry points (ADR-049): it
	// resolves the invoice, then hands the terminal outcome to the shared
	// settlement primitive so the side-effects (mark paid, card stamp,
	// payment.succeeded event, receipt email) are identical to every other
	// settler.
	var captured int64
	if event.AmountCents != nil {
		captured = *event.AmountCents
	}
	// Currency truth-check (ADR-100): the webhook is the ONE settle entry
	// point carrying Stripe's independently-reported charge currency, so
	// compare it against the invoice header here — case-folded (Stripe
	// reports lowercase). Hardcount creates the PaymentIntent FROM the header,
	// so a mismatch means the charge was made under a different currency
	// than the invoice now claims — report-only tripwire via the standard
	// anomaly channel; the settle itself proceeds (the money already moved,
	// absorbing silently is the one wrong option).
	// The event names the charge's currency in upper case, as Hardcount writes
	// every currency; the invoice beside it carries its own.
	// A failed anomaly write fails the webhook, before the settle, so Stripe
	// delivers it again and the redelivery records both.
	if event.Currency != "" && !strings.EqualFold(event.Currency, inv.Currency) {
		chargeCurrency := strings.ToUpper(event.Currency)
		if err := s.escalatePaymentAnomaly(ctx, tenantID, inv, domain.EventPaymentCurrencyMismatch, event.PaymentIntentID, captured,
			map[string]any{"charge_currency": chargeCurrency},
			fmt.Sprintf("charge settled in %s but the invoice is labeled %s", chargeCurrency, strings.ToUpper(inv.Currency))); err != nil {
			return err
		}
	}
	return s.SettleSucceeded(ctx, tenantID, inv, event.PaymentIntentID, captured, SourceWebhook)
}

func (s *Stripe) handlePaymentFailed(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) error {
	if event.PaymentIntentID == "" {
		return fmt.Errorf("payment_intent.payment_failed event missing payment_intent_id")
	}

	// Try to find invoice by PI ID first, fall back to invoice ID from metadata
	inv, err := s.invoices.GetByStripePaymentIntentID(ctx, tenantID, event.PaymentIntentID)
	if err != nil && event.InvoiceID != "" {
		inv, err = s.invoices.Get(ctx, tenantID, event.InvoiceID)
	}
	if err != nil {
		return fmt.Errorf("find invoice for PI %s: %w", event.PaymentIntentID, err)
	}
	ctx = s.bindEvent(ctx)

	// Discover-then-settle (ADR-049): hand the report to the shared primitive,
	// which decides whether it moves the invoice (only for the attempt the
	// invoice is waiting on) and fires payment.failed and the customer email
	// once per PaymentIntent. The purpose marks a hosted Checkout attempt,
	// which never moves the invoice. An undecodable body is not "no purpose":
	// guessing could fail the invoice on a hosted attempt. Fail so Stripe
	// redelivers.
	md, err := piMetadata(event.Payload)
	if err != nil {
		return fmt.Errorf("decode payment_intent.payment_failed metadata: %w", err)
	}
	d := declineFromEventPayload(event.Payload)
	return s.SettleFailed(ctx, tenantID, inv, PaymentFailure{
		PaymentIntentID: event.PaymentIntentID,
		Message:         event.FailureMessage,
		Purpose:         md["hardcount_purpose"],
		DeclineCode:     d.code,
		PaymentMethodID: d.paymentMethodID,
		CardMessage:     d.cardMessage,
	}, SourceWebhook)
}

// eventDecline is what declineFromEventPayload reads.
type eventDecline struct {
	code, paymentMethodID, cardMessage string
}

// declineFromEventPayload reads the bank's decline code, the declined card
// and the customer-safe message from data.object.last_payment_error of a
// payment_intent.payment_failed body (decline_code, payment_method.id,
// message — Stripe's PaymentIntent object; the code and type too, for a
// hard decline Stripe sends as the error code, see declineCodeOf, and for
// the message, which only a card error's is, see cardErrorMessage). The
// code and card matter only to a later Collect and the attention notice
// (#966), the message only to the customer's email, so anything unreadable
// yields empty values rather than an error: a decline the webhook could not
// label reads as an ordinary one, and the settlement itself must not wait on
// it. payment_method is an object in the PaymentIntent API; a bare
// id string is accepted too.
func declineFromEventPayload(payload map[string]any) eventDecline {
	rawStr, ok := payload["raw"].(string)
	if !ok {
		return eventDecline{}
	}
	var parsed struct {
		Data struct {
			Object struct {
				LastPaymentError *struct {
					Type          string          `json:"type"`
					Code          string          `json:"code"`
					DeclineCode   string          `json:"decline_code"`
					Message       string          `json:"message"`
					PaymentMethod json.RawMessage `json:"payment_method"`
				} `json:"last_payment_error"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(rawStr), &parsed); err != nil || parsed.Data.Object.LastPaymentError == nil {
		return eventDecline{}
	}
	lpe := parsed.Data.Object.LastPaymentError
	return eventDecline{
		code:            declineCodeOf(lpe.Type, lpe.Code, lpe.DeclineCode),
		paymentMethodID: stripeObjectID(lpe.PaymentMethod),
		cardMessage:     cardErrorMessage(lpe.Type, lpe.Message),
	}
}

// stripeObjectID returns the id of a Stripe field that is either an expanded
// object ({"id": "pm_…", …}) or a bare id string, and "" for null or anything
// else.
func stripeObjectID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return id
	}
	var obj struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return obj.ID
	}
	return ""
}

// piMetadata parses data.object.metadata out of the event body in
// payload["raw"] (the JSON body of the Stripe event; the parse stays narrow
// so unrelated schema drift doesn't break it). No body or no metadata is
// (nil, nil); a body that does not decode is an error.
func piMetadata(payload map[string]any) (map[string]string, error) {
	rawStr, ok := payload["raw"].(string)
	if !ok {
		return nil, nil
	}
	var parsed struct {
		Data struct {
			Object struct {
				Metadata map[string]string `json:"metadata"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(rawStr), &parsed); err != nil {
		return nil, err
	}
	return parsed.Data.Object.Metadata, nil
}

func (s *Stripe) handleCheckoutCompleted(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) error {
	// Extract hardcount_customer_id from metadata (set during checkout session creation)
	customerID := ""
	sessionID := ""
	hardcountPurpose := ""
	if payload, ok := event.Payload["raw"]; ok {
		var raw struct {
			Data struct {
				Object struct {
					ID       string            `json:"id"`
					Customer string            `json:"customer"`
					Metadata map[string]string `json:"metadata"`
				} `json:"object"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(payload.(string)), &raw); err != nil {
			// A verified Stripe payload that does not decode is not "no
			// customer": acking it would drop the card and the claim's
			// completion for good. Fail so Stripe redelivers.
			return fmt.Errorf("decode checkout.session.completed: %w", err)
		}
		customerID = raw.Data.Object.Metadata["hardcount_customer_id"]
		sessionID = raw.Data.Object.ID
		hardcountPurpose = raw.Data.Object.Metadata["hardcount_purpose"]
		if event.CustomerExternalID == "" {
			event.CustomerExternalID = raw.Data.Object.Customer
		}
	}
	// Truth-sync the claim ledger (ADR-068): the session finished at Stripe.
	// Without this, a dropped payment_intent.succeeded past Stripe's retry
	// horizon leaves the row 'open' and the reuse path serves a completed
	// session's URL (fail-safe but dead) until the TTL. Best-effort.
	if sessionID != "" && s.checkoutSessions != nil {
		if err := s.checkoutSessions.MarkCompleted(ctx, sessionID); err != nil {
			slog.WarnContext(ctx, "checkout claim truth-sync failed", "session_id", sessionID, "error", err)
		}
	}

	if customerID == "" {
		slog.Debug("checkout.session.completed missing hardcount_customer_id, skipping")
		return nil
	}
	ctx = s.bindEvent(ctx)

	err := s.RecordCheckoutCard(ctx, tenantID, customerID, event.CustomerExternalID, hardcountPurpose)
	if errors.Is(err, domain.ErrCardOfAnotherCustomer) {
		// The session names this customer, but its Stripe customer's card is
		// another customer's: a session made outside Hardcount. Nothing was
		// written, and a redelivery would be refused the same way, so the
		// event is acknowledged.
		slog.WarnContext(ctx, "checkout.session.completed: the card is saved under another customer, not recorded — acking event",
			"stripe_event_id", event.StripeEventID, "customer_id", customerID,
			"stripe_customer_id", event.CustomerExternalID, "error", err)
		return nil
	}
	return err
}

// RecordCheckoutCard records the card a finished Checkout session saved to the
// customer's Stripe customer (setup_future_usage, ADR-021) as the customer's
// payment method. Two callers: the checkout.session.completed webhook, and
// the reconciler's hosted sweep for a paid session whose webhooks were lost —
// without the sweep's call, Hardcount recorded the payment but showed "no payment
// method" and asked the customer, on the next invoice, for a card they had
// just given. A default card already on file with the same
// Stripe payment method is left alone, so a webhook and the sweep both
// reporting one session write one audit row. payment_method.updated is
// queued in the attach's transaction, and only when the attach changed the
// card, so a card both report sends one event, the default or not.
func (s *Stripe) RecordCheckoutCard(ctx context.Context, tenantID, customerID, stripeCustomerID, purpose string) error {
	if s.paymentSetups == nil {
		slog.Warn("payment setup store not configured, cannot update payment status")
		return nil
	}

	// A checkout.session.completed event fires for BOTH save-PM and
	// no-save-PM flows. We only want to mark the customer's setup
	// as 'ready' when a PM was actually attached to the Stripe
	// customer (= can be auto-charged for future invoices).
	// FetchCardDetails lists PMs attached to the customer; success
	// confirms attachment, failure means no PM saved (a one-off
	// hosted-invoice payment without ticking "save card").
	//
	// Pre-fix the upsert ran unconditionally with status='ready'
	// + empty card details on no-save flows — operator-reported
	// inconsistency: dashboard showed "Payment method active" with
	// no card on file. Now no-save flows leave the setup row at
	// its prior state.
	if s.cardFetcher == nil || stripeCustomerID == "" {
		slog.Info("checkout.session.completed: no cardFetcher or stripe customer — skipping setup update",
			"customer_id", customerID)
		return nil
	}
	card, err := s.cardFetcher.FetchCardDetails(ctx, stripeCustomerID)
	if err != nil && !errors.Is(err, ErrNoSavedCard) {
		// A failed lookup (Stripe 5xx, rate limit, unreadable credentials)
		// is not "no card saved": returning nil acked the webhook and let the
		// hosted sweep mark the session done, so the card the customer just
		// saved was never recorded. Fail; the webhook redelivers and the
		// sweep retries.
		return fmt.Errorf("look up the card saved by checkout: %w", err)
	}
	if err != nil {
		// No PM attached to the Stripe customer — the customer chose
		// not to save. The PI on this checkout session still
		// succeeded (payment_intent.succeeded handles invoice
		// state); we just don't update the customer's PM record.
		slog.Info("checkout.session.completed: no saved PM (one-off payment) — leaving customer setup unchanged",
			"customer_id", customerID,
			"stripe_customer_id", stripeCustomerID,
			"reason", err.Error())
		return nil
	}

	if cur, err := s.paymentSetups.GetPaymentSetup(ctx, tenantID, customerID); err == nil &&
		cur.SetupStatus == domain.PaymentSetupReady && cur.StripePaymentMethodID == card.PaymentMethodID {
		return nil // already recorded (the webhook and the hosted sweep can both report a session)
	}

	// Record the card itself as a payment method. Since migration 0097 the
	// setup upsert below writes only the customer↔Stripe mapping, and cards
	// live in payment_methods, written by the attach path — which only
	// setup_intent.succeeded called. A hosted payment confirms a
	// PaymentIntent (setup_future_usage, ADR-021), so no SetupIntent event
	// ever came, and the card the customer paid with was never recorded:
	// Hardcount kept charging its old card, or none (found 2026-10-11: Stripe
	// held two saved 4242 cards for a customer whose Hardcount record had only
	// the declining 0341). The attach follows the store's default rule
	// (makeDefault false): the customer's first card becomes the default, a
	// card replacing a default the bank refused for good does too, and any
	// other is added beside the working default. The card here is a guess,
	// the newest on the Stripe customer, so it never takes the default by
	// itself: for a setup-mode session, setup_intent.succeeded carries the
	// exact card and is the one writer that makes it the default.
	//
	// payment_method.updated rides the attach's transaction, with the card as
	// it commits (ADR-040, ADR-131). A card the operator removed before this
	// event arrived stays removed and sends nothing: the API does not list it.
	var recorded *domain.PaymentMethodView
	cardRemoved := false
	if s.pmAttacher != nil && card.PaymentMethodID != "" {
		pm, err := s.pmAttacher.AttachForWebhook(ctx, tenantID, customerID, card.PaymentMethodID, false,
			domain.EventPaymentMethodUpdated, map[string]any{"stripe_customer_id": stripeCustomerID})
		if err != nil {
			return fmt.Errorf("record the checkout's card: %w", err)
		}
		recorded, cardRemoved = pm, pm == nil
	}

	now := time.Now().UTC()
	setup := domain.CustomerPaymentSetup{
		CustomerID:                  customerID,
		TenantID:                    tenantID,
		SetupStatus:                 domain.PaymentSetupReady,
		DefaultPaymentMethodPresent: true,
		StripeCustomerID:            stripeCustomerID,
		LastVerifiedAt:              &now,
		UpdatedAt:                   now,
		CardBrand:                   card.Brand,
		CardLast4:                   card.Last4,
		CardExpMonth:                card.ExpMonth,
		CardExpYear:                 card.ExpYear,
		StripePaymentMethodID:       card.PaymentMethodID,
	}

	// Attribute a completion on the hosted invoice page to the CUSTOMER
	// actor; an operator-driven or purposeless session stays
	// system-attributed.
	auditCtx := ctx
	if purpose == PurposeHostedInvoicePay {
		auditCtx = hardcountauth.WithCustomerActor(ctx, customerID)
	}
	var emit func(tx *sql.Tx) error
	if s.audit != nil {
		emit = func(tx *sql.Tx) error {
			return s.audit.LogInTx(auditCtx, tx, audit.Entry{
				Action:       domain.AuditActionUpdate,
				ResourceType: "customer",
				ResourceID:   customerID,
				Metadata: map[string]any{
					"action":             "payment_setup_completed",
					"card_brand":         setup.CardBrand,
					"card_last4":         setup.CardLast4,
					"stripe_customer_id": stripeCustomerID,
					"hardcount_purpose":  purpose,
				},
			})
		}
	}
	if _, err := s.paymentSetups.UpsertPaymentSetupAudited(ctx, tenantID, setup, emit); err != nil {
		// The customer isn't there to map: an unknown id, or on the other
		// livemode plane than this webhook. There is nothing to record and
		// nothing a retry would fix, so ACK the event: returning an error here
		// would loop Stripe's redelivery for days against a customer
		// Hardcount does not have.
		if errors.Is(err, errs.ErrNotFound) {
			slog.WarnContext(ctx, "checkout.session.completed: customer not found for payment-setup mapping — acking event",
				"customer_id", customerID, "stripe_customer_id", stripeCustomerID)
			return nil
		}
		// The customer is already linked to a different Stripe customer, and
		// that link is never replaced (customer.SetStripeCustomerID says why).
		// A retry cannot change it, so ACK, loudly. The card above is recorded
		// all the same, and the store's rule can make it the default (the
		// customer's first card, or one replacing a refused default). It is on
		// the other Stripe customer, so a charge of it would fail at Stripe.
		// Every session Hardcount makes today is on the stored Stripe customer
		// (EnsureStripeCustomer), so only a session made another way reaches
		// this.
		if errors.Is(err, errs.ErrInvalidState) {
			slog.ErrorContext(ctx, "checkout.session.completed: the customer is already linked to a different Stripe customer; this session's Stripe customer was not recorded — acking event",
				"customer_id", customerID, "stripe_customer_id", stripeCustomerID, "error", err)
			return nil
		}
		return fmt.Errorf("update payment setup: %w", err)
	}

	slog.Info("payment method setup completed",
		"customer_id", customerID,
		"stripe_customer_id", stripeCustomerID,
		"card_brand", setup.CardBrand,
		"card_last4", setup.CardLast4,
	)

	// Every production wiring records the card: the attacher is always wired,
	// and Stripe names the card it lists. Without a recorded card the attach
	// queued no payment_method.updated, so say so, loudly.
	if cardRemoved {
		slog.InfoContext(ctx, "payment_method.updated not sent: the checkout's card was removed and stays removed",
			"customer_id", customerID, "stripe_customer_id", stripeCustomerID, "stripe_pm_id", card.PaymentMethodID)
		return nil
	}
	if recorded == nil {
		slog.ErrorContext(ctx, "payment_method.updated not sent: the checkout's card was not recorded as a payment method",
			"customer_id", customerID, "stripe_customer_id", stripeCustomerID, "attacher_wired", s.pmAttacher != nil)
	}
	return nil
}
