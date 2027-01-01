// Package payment charges invoices through Stripe and records what Stripe says
// of each payment. It makes the charge and the customer's payment page, takes
// Stripe's webhooks, and asks Stripe about a payment whose result is not known
// (Reconciler). It also makes refunds.
//
// A charge saves Stripe's payment ID on the invoice before money can move
// (chargeInvoice), so Hardcount can always ask what became of it. Every
// result, whoever reports it, is recorded by SettleSucceeded or SettleFailed.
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

	"github.com/gethardcount/hardcount/internal/audit"
	hardcountauth "github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

// CardDetails holds card info fetched from Stripe for display.
type CardDetails struct {
	StripePaymentMethodID string
	Brand                 string
	Last4                 string
	ExpMonth              int
	ExpYear               int
}

// CardFetcher reads cards from Stripe. *LiveStripeClient implements it.
//
// FetchCardDetails returns the newest card of the Stripe customer, which need
// not be the default. RecordCheckoutCard finds the card a payment page has
// just saved with it.
//
// FetchCardForPaymentIntent returns the card a payment was made with, also one
// the customer did not save. The invoice's timeline shows it (ADR-020).
type CardFetcher interface {
	FetchCardDetails(ctx context.Context, stripeCustomerID string) (CardDetails, error)
	FetchCardForPaymentIntent(ctx context.Context, paymentIntentID string) (CardDetails, error)
}

// EmailReceipt queues the receipt of a payment. ctx must carry the mode, by
// which the tenant's brand is found.
type EmailReceipt interface {
	// SendPaymentReceiptTx queues the receipt in the transaction that marks
	// the invoice paid (ADR-040). credit is set for a top-up, and the receipt
	// then says what credit was added.
	SendPaymentReceiptTx(ctx context.Context, tx *sql.Tx, tenantID, to string, cc []string, customerName, invoiceNumber string, amountCents int64, currency, publicToken string, credit *domain.TopupCredit) error
}

// CustomerEmailResolver finds a customer's name and email addresses.
type CustomerEmailResolver interface {
	GetCustomerEmail(ctx context.Context, tenantID, customerID string) (email, displayName string, additionalEmails []string, err error)
}

// EmailPaymentFailed queues the email that tells a customer their payment was
// declined.
type EmailPaymentFailed interface {
	// SendPaymentFailedTx queues the email in the transaction that records the
	// failure (ADR-040). ask chooses the text: DeclineAskConfirm is the
	// "confirm your payment" email, for a bank that wants the customer to
	// confirm.
	SendPaymentFailedTx(ctx context.Context, tx *sql.Tx, tenantID, to string, cc []string, customerName, invoiceNumber, reason, publicToken string, ask domain.DeclineAsk) error
}

// Stripe charges invoices and handles Stripe's webhooks. The server sets every
// field (wired.Must); unit tests leave some out. Hardcount works with Stripe
// only, so there is no interface for other payment providers.
type Stripe struct {
	client             StripeClient
	invoices           InvoiceUpdater
	webhooks           WebhookStore
	paymentSetups      PaymentSetupStore
	cardFetcher        CardFetcher
	emailReceipt       EmailReceipt
	customerEmail      CustomerEmailResolver
	emailPaymentFailed EmailPaymentFailed
	pmAttacher         PaymentMethodAttacher
	customerResolver   CustomerByStripeIDResolver // resolves SetupIntent.customer → hardcount id
	refundUpdater      RefundStatusUpdater        // applies async refund-webhook status to a CN
	disputes           DisputeRecorder            // records charge.dispute.* against the invoice (#979)
	externalRefunds    ExternalRefundRecorder     // records refunds made in Stripe outside Hardcount (ADR-134)
	clock              clock.Clock                // the server's clock: an event's instant, and a result's time (clock.AtArrival)
	anomalies          PaymentAnomalyRecorder     // writes the anomaly marker (ADR-068) and queues its webhook event
	checkoutSessions   *CheckoutSessionStore      // claim-ledger truth-sync + settle-time expire (ADR-068)
	sessionClients     *StripeClients             // raw mode-keyed clients for session expire calls
	auditLogger        AuditTxLogger              // ADR-090 in-tx emission for the checkout-completed PM flip
	keyHealth          StripeKeyHealth            // marks a refused key on the Settings → Payments card
}

// errStampFailed means the payment's ID could not be saved on the invoice, so
// the charge stopped before its confirm.
var errStampFailed = errors.New("could not put the PaymentIntent on the invoice")

// StripeKeyHealth saves that Stripe refused a tenant's key for a mode, which
// Settings → Payments shows, and clears that once a charge goes through.
// *tenantstripe.Service implements it.
type StripeKeyHealth interface {
	MarkKeyRejected(ctx context.Context, tenantID string, livemode bool, stripeMessage string) error
	ClearKeyRejected(ctx context.Context, tenantID string, livemode bool) error
}

// SetKeyHealth sets where a refused key is saved. Without it a refused key
// shows only in the metric and the log.
func (s *Stripe) SetKeyHealth(k StripeKeyHealth) { s.keyHealth = k }

// AuditTxLogger writes an audit row in the caller's transaction (ADR-090).
type AuditTxLogger interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// SetAuditLogger sets what writes the audit row when a payment page saves a
// card.
func (s *Stripe) SetAuditLogger(a AuditTxLogger) { s.auditLogger = a }

// PaymentAnomalyRecorder saves a payment that does not fit (ADR-068): the mark
// the dashboard shows, and the webhook event kind with data, in one
// transaction. It does so once for each kind and payment, and returns false
// when it was there already. *invoice.PostgresStore implements it.
type PaymentAnomalyRecorder interface {
	RecordPaymentAnomaly(ctx context.Context, tenantID, invoiceID, kind, paymentIntentID string, capturedCents int64, data map[string]any) (bool, error)
}

// SetAnomalyRecorder sets where such payments are saved. Without it their
// webhooks fail (escalatePaymentAnomaly).
func (s *Stripe) SetAnomalyRecorder(r PaymentAnomalyRecorder) {
	s.anomalies = r
}

// SetCheckoutSessionStore sets what is needed to close payment pages
// (ADR-068): cs keeps them, and clients calls Stripe.
func (s *Stripe) SetCheckoutSessionStore(cs *CheckoutSessionStore, clients *StripeClients) {
	s.checkoutSessions = cs
	s.sessionClients = clients
}

// SetClock sets the clock that dates a payment's result (clock.AtArrival) and
// the events of a restore catch-up (bindEvent). The router passes the one the
// server bills by. Without it the machine's is used.
func (s *Stripe) SetClock(c clock.Clock) {
	s.clock = c
}

// StripeClient makes the calls to Stripe. *LiveStripeClient implements it.
//
// A charge is two calls: CreateUnconfirmedPaymentIntent, which moves no money,
// and ConfirmPaymentIntent, once the ID is saved. So Hardcount knows every
// payment it may have charged and reads it by its ID. It never has to search
// Stripe.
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
	// StripePaymentMethodID is the card to charge: the customer's default in
	// Hardcount's payment_methods table. It is required. Stripe is never asked
	// to choose one.
	StripePaymentMethodID string
	Description           string
	IdempotencyKey        string
	Metadata              map[string]string
}

type PaymentIntentResult struct {
	ID     string
	Status string
	// Purpose is the payment's hardcount_purpose, such as "topup" or
	// "hosted_invoice_pay". GetPaymentIntent fills it. The reconciler needs
	// it, because a decline on a payment page never changes the invoice
	// (ADR-049).
	Purpose string
	// AmountReceivedCents is what Stripe took. GetPaymentIntent fills it.
	// SettleSucceeded compares it with the amount due; 0 would skip that.
	AmountReceivedCents int64
	// DeclineCode and StripePaymentMethodID are the code and the card of the
	// last decline. GetPaymentIntent fills them. They stop Collect from
	// charging a card that the bank refused for good, also when the reconciler
	// is the first to learn of it.
	DeclineCode           string
	StripePaymentMethodID string
	// CardMessage is Stripe's message for a card error (cardErrorMessage), for
	// the customer's email.
	CardMessage string
	// InvoiceID is the payment's hardcount_invoice_id, which every payment
	// Hardcount makes has. Only a read fills it.
	InvoiceID string
	// TenantID is the payment's hardcount_tenant_id. Only a read fills it. It
	// tells apart the payments of two tenants that share a Stripe account
	// (unmatchedRefund).
	TenantID string
	// Charged is true when a confirm has reached the card network, whatever
	// came of it. A canceled payment without that never asked a bank for
	// money, so it is no failed payment, and the customer is told nothing.
	Charged bool
}

// InvoiceUpdater saves on the invoice what its charges do.
// *invoice.PostgresStore implements it.
type InvoiceUpdater interface {
	// StampChargeRefused marks the invoice failed, with Stripe's reason, when
	// Stripe refused the charge and there is no payment. It does so only while
	// the charge counter is still attemptSeq.
	StampChargeRefused(ctx context.Context, tenantID, id string, attemptSeq int64, reason string) (domain.Invoice, bool, error)
	// MarkPaidByCard marks the invoice paid and queues payment.succeeded, in
	// one transaction. The bool is true only when this call did it, so the
	// same payment reported twice has its effects once.
	//
	// capturedCents is what Stripe took, or 0 when not known. If it differs
	// from the amount due, payment.amount_mismatch is recorded in the same
	// transaction (ADR-068).
	MarkPaidByCard(ctx context.Context, tenantID, id string, paymentIntentID string, paidAt time.Time, capturedCents int64, then func(tx *sql.Tx, fresh domain.Invoice) error) (domain.Invoice, bool, error)
	// MarkPaymentFailed records a report that a payment failed. It changes the
	// invoice only when that is the attempt the invoice waits on. It also says
	// whether this was the first report of it, so the customer is told once.
	MarkPaymentFailed(ctx context.Context, tenantID, id string, report domain.PaymentFailureReport, then func(tx *sql.Tx, fresh domain.Invoice) error) (domain.Invoice, domain.PaymentFailureResult, error)
	// SetPaymentCard saves the brand and last four digits of the card that
	// paid. The timeline shows them, and leaves them out when they are empty
	// (ADR-020).
	SetPaymentCard(ctx context.Context, tenantID, id, brand, last4 string) error
	GetByStripePaymentIntentID(ctx context.Context, tenantID, paymentIntentID string) (domain.Invoice, error)
	Get(ctx context.Context, tenantID, id string) (domain.Invoice, error)
	// ListLineItems reads an unpaid top-up's line for its receipt.
	ListLineItems(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceLineItem, error)
	// StampPendingConfirm saves the payment's ID on the invoice, marks it
	// unknown and records the attempt. It does so only while hold is still the
	// charge's own. Without it the charge must not confirm (ADR-137).
	StampPendingConfirm(ctx context.Context, tenantID string, a domain.InvoiceChargeAttempt, hold domain.ChargeHold, attemptSeq int64) (domain.Invoice, bool, error)
	// RecordChargeAttempt saves one attempt to charge, or its outcome
	// (ADR-102). Callers only log an error: the timeline then lacks the
	// attempt, and no money is affected.
	RecordChargeAttempt(ctx context.Context, tenantID string, a domain.InvoiceChargeAttempt) error
	// ReleaseChargeHold gives the charge hold back, if it is still the
	// caller's (ADR-127). It is for a charge that took no money and has no
	// outcome to record. domain/charge_hold.go lists every write that clears a
	// hold, and says why an unclear confirm clears none.
	ReleaseChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold) error
	// EndUnstampedAttempt ends an attempt that saved no payment on the
	// invoice. In one write it clears the hold and moves the charge counter,
	// so the next charge sends a new key. It changes nothing when the hold or
	// the counter is no longer the caller's; the hold then ends by itself
	// (ADR-137).
	EndUnstampedAttempt(ctx context.Context, tenantID, id string, hold domain.ChargeHold, attemptSeq int64) error
	// ConfirmChargeHold reports whether a charge may be sent now: its hold is
	// still its own with domain.ChargeSendMargin left, and the charge counter
	// has not moved (ADR-127, ADR-137).
	ConfirmChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold, attemptSeq int64) (bool, error)
}

// WebhookStore keeps the Stripe events that were handled. Call IngestEvent
// only after an event's work is done: an event that is saved is never handled
// again. *PostgresWebhookStore implements it.
type WebhookStore interface {
	// WasProcessed reports whether this tenant's event was handled before, in
	// the mode on ctx.
	WasProcessed(ctx context.Context, tenantID, stripeEventID string) (bool, error)
	IngestEvent(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) (domain.StripeWebhookEvent, bool, error)
}

func NewStripe(client StripeClient, invoices InvoiceUpdater, webhooks WebhookStore, paymentSetups PaymentSetupStore) *Stripe {
	return &Stripe{client: client, invoices: invoices, webhooks: webhooks, paymentSetups: paymentSetups, clock: clock.Real()}
}

// SetCardFetcher sets what reads cards from Stripe.
func (s *Stripe) SetCardFetcher(cf CardFetcher) {
	s.cardFetcher = cf
}

// SetEmailReceipt sets what queues receipts, and what finds their address.
func (s *Stripe) SetEmailReceipt(receipt EmailReceipt, customerEmail CustomerEmailResolver) {
	s.emailReceipt = receipt
	s.customerEmail = customerEmail
}

// SetEmailPaymentFailed sets what queues the payment-failed email, and what
// finds its address.
func (s *Stripe) SetEmailPaymentFailed(sender EmailPaymentFailed, customerEmail CustomerEmailResolver) {
	s.emailPaymentFailed = sender
	if s.customerEmail == nil {
		s.customerEmail = customerEmail
	}
}

// PaymentMethodAttacher saves a card that Stripe saved.
// *paymentmethods.Service implements it. Without it, as in unit tests, the
// event is logged and no card is saved.
//
// makeDefault makes the card the one Hardcount charges next. It is set for a
// card the customer saved through Hardcount (ADR-021). Otherwise the store
// decides: a first card becomes the default, and so does one that replaces a
// default the bank refused for good.
//
// It returns nil when the card was removed before this event came; it stays
// removed.
//
// eventType is the webhook event to queue, with extra beside the card. That
// happens in the same transaction, and only when the card changed, so the same
// event sent twice tells integrators once.
type PaymentMethodAttacher interface {
	AttachForWebhook(ctx context.Context, tenantID, customerID, stripePaymentMethodID string, makeDefault bool, eventType string, extra map[string]any) (*domain.PaymentMethodView, error)
}

// SetPaymentMethodAttacher sets what saves cards.
func (s *Stripe) SetPaymentMethodAttacher(a PaymentMethodAttacher) {
	s.pmAttacher = a
}

// CustomerByStripeIDResolver finds the customer with a Stripe customer ID. It
// is for a card that was saved outside Hardcount, whose event does not name
// our customer.
type CustomerByStripeIDResolver interface {
	GetByStripeCustomerID(ctx context.Context, tenantID, stripeCustomerID string) (domain.Customer, error)
}

// SetCustomerResolver sets what finds a customer by their Stripe ID.
func (s *Stripe) SetCustomerResolver(r CustomerByStripeIDResolver) {
	s.customerResolver = r
}

// RefundStatusUpdater saves a refund's new status on the credit note that has
// the refund's ID. Events come in any order, and an older one never undoes a
// newer. It returns errs.ErrNotFound when no note has that refund.
// *creditnote.Service implements it.
type RefundStatusUpdater interface {
	// failureReason is Stripe's reason for a failed refund, and empty
	// otherwise.
	ApplyRefundWebhook(ctx context.Context, tenantID, stripeRefundID string, status domain.RefundStatus, failureReason string) error
}

// SetRefundStatusUpdater sets what saves the status of Hardcount's own
// refunds.
func (s *Stripe) SetRefundStatusUpdater(u RefundStatusUpdater) {
	s.refundUpdater = u
}

// DisputeRecorder saves a card dispute on the invoice whose payment it is
// about, and queues payment.dispute_opened or payment.dispute_closed in the
// same transaction. It returns errs.ErrNotFound when no invoice has that
// payment. *invoice.PostgresStore implements it.
type DisputeRecorder interface {
	RecordStripeDispute(ctx context.Context, tenantID string, snap domain.DisputeSnapshot) (domain.DisputeRecordResult, error)
}

// SetDisputeRecorder sets what saves disputes.
func (s *Stripe) SetDisputeRecorder(r DisputeRecorder) {
	s.disputes = r
}

// ExternalRefundRecorder saves a refund that someone made in Stripe on one of
// our payments (ADR-134): as a credit note, or flagged for the operator. It
// queues payment.refunded_in_stripe in the same transaction. If a credit note
// has the refund already, it updates that note's status.
//
// It returns errs.ErrNotFound when no invoice has the payment; any other error
// can be tried again. *creditnote.Service implements it.
type ExternalRefundRecorder interface {
	RecordStripeRefund(ctx context.Context, tenantID string, snap domain.StripeRefundSnapshot) (domain.StripeRefundRecordResult, error)
}

// SetExternalRefundRecorder sets what saves refunds made in Stripe.
func (s *Stripe) SetExternalRefundRecorder(r ExternalRefundRecorder) {
	s.externalRefunds = r
}

// ChargeInvoice charges a finalized invoice to the card. hold is the charge
// hold the caller took (ADR-127). It is checked again just before sending, and
// nothing is sent when it is no longer the caller's.
func (s *Stripe) ChargeInvoice(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, stripeCustomerID, stripePaymentMethodID string) (domain.Invoice, error) {
	return s.chargeInvoice(ctx, tenantID, inv, hold, stripeCustomerID, stripePaymentMethodID, domain.ChargeTriggerAutoCharge)
}

// ChargeInvoiceNow is ChargeInvoice for a charge someone asked for, by "Charge
// now" or POST /v1/invoices/{id}/collect. Only the attempt's trigger differs,
// which answers why the customer was charged (ADR-128).
func (s *Stripe) ChargeInvoiceNow(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, stripeCustomerID, stripePaymentMethodID string) (domain.Invoice, error) {
	return s.chargeInvoice(ctx, tenantID, inv, hold, stripeCustomerID, stripePaymentMethodID, domain.ChargeTriggerChargeNow)
}

// ChargeIdempotencyKey returns the Stripe idempotency key of an invoice's
// charge. It has the charge counter in it, so a charge is a new one for Stripe
// exactly when the counter has moved (domain/charge_hold.go). Build the key
// nowhere else.
//
// The purpose is in it too. Stripe refuses the same key with other values, and
// the purpose is one of them.
func ChargeIdempotencyKey(invoiceID string, chargeAttemptSeq int64, purpose string) string {
	key := fmt.Sprintf("hardcount_inv_%s_%d", invoiceID, chargeAttemptSeq)
	if purpose != "" {
		key += "_" + purpose
	}
	return key
}

// SentIdempotencyKey returns the key as Stripe gets it: the charge's key and
// the card, so a charge of another card is a new request. Use this one in
// logs, because Stripe's dashboard finds the request by it.
func SentIdempotencyKey(chargeKey, stripePaymentMethodID string) string {
	return chargeKey + "_" + stripePaymentMethodID
}

// chargeAttempt is one charge of one invoice.
type chargeAttempt struct {
	tenantID string
	inv      domain.Invoice    // as the caller read it: its amount and its counter
	hold     domain.ChargeHold // the claim's hold on the invoice
	trigger  domain.ChargeAttemptTrigger
	purpose  string // the PaymentIntent's hardcount_purpose metadata
	params   PaymentIntentParams
	livemode bool
}

// sentKey returns the key as Stripe gets it, for the log.
func (a chargeAttempt) sentKey() string {
	return SentIdempotencyKey(a.params.IdempotencyKey, a.params.StripePaymentMethodID)
}

// chargeRefusal returns an error when inv cannot be charged to the card. why
// is the same for the log.
func chargeRefusal(inv domain.Invoice, stripePaymentMethodID string) (why string, err error) {
	switch {
	case !inv.OpenForPayment():
		// The hold was taken on an open invoice, but it may have ended since
		// and the invoice been voided.
		return "invoice not open", errs.InvalidState(fmt.Sprintf("can only charge a finalized invoice, current status: %s", inv.Status)).WithCode("not_payable")
	case inv.AmountDueCents <= 0:
		return "no amount due", fmt.Errorf("invoice has no amount due")
	case stripePaymentMethodID == "":
		// The caller must name the card. Stripe never chooses one.
		return "no payment method", fmt.Errorf("stripe payment method ID is required")
	}
	return "", nil
}

// chargeRequest returns the Stripe request for a charge, and its purpose. Put
// nothing in the metadata that could differ when the same attempt is sent
// twice, such as a request ID: Stripe refuses the same key with other values.
func chargeRequest(tenantID string, inv domain.Invoice, stripeCustomerID, stripePaymentMethodID string) (params PaymentIntentParams, purpose string) {
	description := fmt.Sprintf("Invoice %s", inv.InvoiceNumber)
	if inv.UnpaidTopup() {
		purpose, description = piPurposeTopup, "Prepaid credit"
	}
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
	return PaymentIntentParams{
		AmountCents:           inv.AmountDueCents,
		Currency:              inv.Currency,
		CustomerID:            stripeCustomerID,
		StripePaymentMethodID: stripePaymentMethodID,
		Description:           description,
		IdempotencyKey:        ChargeIdempotencyKey(inv.ID, inv.ChargeAttemptSeq, purpose),
		Metadata:              metadata,
	}, purpose
}

// chargeInvoice charges an invoice. Every charge goes through it. The
// payment's ID is saved on the invoice before any money can move (ADR-137):
//
//  1. check the invoice, and that the hold is still this charge's own;
//  2. create the payment without confirming it: no money moves;
//  3. save it on the invoice as unknown, and record the attempt;
//  4. confirm it: money moves;
//  5. record the result, if Stripe says it succeeded.
//
// A charge that stops before step 4 took nothing (beforeConfirmError). After
// step 3 the invoice says its payment is unknown, which is true whatever the
// confirm does, and the Reconciler can read the payment by its ID
// (afterConfirmError).
func (s *Stripe) chargeInvoice(ctx context.Context, tenantID string, inv domain.Invoice, hold domain.ChargeHold, stripeCustomerID, stripePaymentMethodID string, trigger domain.ChargeAttemptTrigger) (domain.Invoice, error) {
	// Check.
	if why, err := chargeRefusal(inv, stripePaymentMethodID); err != nil {
		s.releaseUnsentHold(ctx, tenantID, inv.ID, hold, why)
		return domain.Invoice{}, err
	}
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		s.releaseUnsentHold(ctx, tenantID, inv.ID, hold, "no mode")
		return domain.Invoice{}, err
	}
	// Put the tenant on ctx. Its Stripe key is found by it, and a background
	// job's ctx has none.
	ctx = hardcountauth.WithTenantID(ctx, tenantID)
	params, purpose := chargeRequest(tenantID, inv, stripeCustomerID, stripePaymentMethodID)
	a := chargeAttempt{tenantID: tenantID, inv: inv, hold: hold, trigger: trigger, purpose: purpose, params: params, livemode: livemode}

	// Check once more just before sending (ADR-127). If this charge was slow,
	// its hold may have ended, and another charge may be running. Or a webhook
	// may have recorded a payment. Then send nothing, and the same when the
	// check fails.
	ok, err := s.invoices.ConfirmChargeHold(ctx, tenantID, inv.ID, hold, inv.ChargeAttemptSeq)
	if err != nil || !ok {
		s.releaseUnsentHold(ctx, tenantID, inv.ID, hold, "re-check refused")
		slog.InfoContext(ctx, "charge not sent: this charger no longer holds the invoice, or the invoice changed since it was read",
			"invoice_id", inv.ID, "charge_attempt_seq", inv.ChargeAttemptSeq, "error", err)
		if err != nil {
			return domain.Invoice{}, &notSentError{cause: "the charge hold could not be read", err: err}
		}
		return domain.Invoice{}, &notSentError{cause: "the charge hold was gone, or the invoice had changed"}
	}
	// Stop all calls to Stripe, tries again included, before the hold can end.
	// The Reconciler waits for the hold to end, so it never reads a payment
	// whose confirm is still to be sent. The callers' own limits are shorter.
	sendCtx, cancelSend := context.WithTimeout(ctx, domain.ChargeSendBudget)
	defer cancelSend()

	// Create.
	created, err := s.client.CreateUnconfirmedPaymentIntent(sendCtx, params)
	if err != nil {
		return domain.Invoice{}, s.beforeConfirmError(ctx, a, err)
	}

	// Stamp.
	stamped, ok, err := s.invoices.StampPendingConfirm(sendCtx, tenantID, domain.InvoiceChargeAttempt{
		InvoiceID:             inv.ID,
		StripePaymentIntentID: created.ID,
		Trigger:               trigger,
		Outcome:               domain.ChargeAttemptPending,
		StripePaymentMethodID: stripePaymentMethodID,
		AmountCents:           inv.AmountDueCents,
		OccurredAt:            time.Now().UTC(),
	}, hold, inv.ChargeAttemptSeq)
	if err == nil && !ok {
		err = errors.New("the hold is no longer this charger's, or the invoice changed")
	}
	if err != nil {
		return domain.Invoice{}, s.beforeConfirmError(ctx, a, fmt.Errorf("%w %s: %w", errStampFailed, created.ID, err))
	}

	// Confirm.
	result, err := s.client.ConfirmPaymentIntent(sendCtx, created.ID, params)
	if err != nil {
		return domain.Invoice{}, s.afterConfirmError(ctx, a, stamped, err)
	}
	s.clearRejectedKey(ctx, tenantID, livemode)
	slog.InfoContext(ctx, "payment intent confirmed",
		"invoice_id", inv.ID,
		"stripe_payment_intent_id", result.ID,
		"amount_cents", inv.AmountDueCents,
	)
	recordPaymentCharge("succeeded")
	if result.Status != "succeeded" {
		// Stripe has not finished. The invoice says unknown already, and the
		// webhook or the reconciler records the result. The invoice stays in
		// the queue, so it is charged again if this takes no money.
		return stamped, nil
	}

	// Record the payment now, without waiting for the webhook. If that fails
	// the invoice stays unknown, and the webhook or the reconciler records it.
	if err := s.SettleSucceeded(ctx, tenantID, stamped, result.ID, inv.AmountDueCents, SourceChargeResponse); err != nil {
		return domain.Invoice{}, &ChargedNotSavedError{PaymentIntentID: result.ID, Cause: err}
	}
	settled, err := s.invoices.Get(ctx, tenantID, inv.ID)
	if err != nil {
		inv.PaymentStatus = domain.PaymentSucceeded
		inv.Status = domain.InvoicePaid
		inv.StripePaymentIntentID = result.ID
		return inv, nil
	}
	return settled, nil
}

// beforeConfirmError ends a charge that stopped before its confirm, so no
// money moved. err is the create's error, or matches errStampFailed.
//
//   - Stripe refused the key, or there is none: charges pause until it is
//     fixed.
//   - Stripe refused the create: the charge failed.
//   - Anything else is unclear, and the charge can be made again. The error
//     returned matches domain.ErrChargeNotConfirmed, which Collect answers
//     with a 503.
func (s *Stripe) beforeConfirmError(ctx context.Context, a chargeAttempt, err error) error {
	inv := a.inv
	// Someone must fix the key. Return the error itself, so Collect can say
	// what to fix.
	var ke *StripeKeyError
	if errors.As(err, &ke) {
		s.releaseUnsentHold(ctx, a.tenantID, inv.ID, a.hold, "stripe key unusable")
		s.reportUnusableKey(ctx, a.tenantID, a.livemode, inv.ID, ke)
		return err
	}
	var bm *BelowMinimumError
	if errors.As(err, &bm) {
		// Return it as it is: Collect answers 409 amount_below_minimum.
		s.createRefused(ctx, a, &PaymentError{Message: bm.Message})
		return bm
	}
	var pe *PaymentError
	if errors.As(err, &pe) && !pe.Unknown {
		s.createRefused(ctx, a, pe)
		return fmt.Errorf("payment failed: %w", pe)
	}

	stampFailed := errors.Is(err, errStampFailed)
	if !stampFailed {
		err = fmt.Errorf("create: %w", err)
	}
	err = fmt.Errorf("charge stopped before its confirm: nothing charged: %w", err)
	// Give the hold back and keep the charge counter, so the next charge sends
	// the same key. After a 429 an earlier try may have gone through: the same
	// key then returns that payment and not a second one.
	if errors.Is(err, ErrPaymentTransient) {
		s.releaseUnsentHold(ctx, a.tenantID, inv.ID, a.hold, "nothing confirmed")
		slog.InfoContext(ctx, "charge stopped before its confirm; nothing was charged", "invoice_id", inv.ID, "error", err)
		return &notConfirmedError{err: err} // its text names the cause
	}
	// The create's answer was unclear, or the payment could not be saved on
	// the invoice. End the attempt and move the charge counter, so the next
	// charge sends a new key. With the old one Stripe could repeat the error
	// it has saved. A payment this create made takes no money, because nothing
	// will confirm it.
	//
	// If that fails, the hold ends by itself within 5 minutes, and the charge
	// that then takes it moves the counter.
	if eerr := s.invoices.EndUnstampedAttempt(ctx, a.tenantID, inv.ID, a.hold, inv.ChargeAttemptSeq); eerr != nil {
		slog.WarnContext(ctx, "could not end a charge attempt that confirmed nothing — the next charge takes the invoice once its hold ends, within 5 minutes",
			"invoice_id", inv.ID, "error", eerr)
	}
	if stampFailed {
		// Warn: if this happens on every attempt, the invoice is never
		// charged.
		slog.WarnContext(ctx, "charge stopped before its confirm: the PaymentIntent could not be put on the invoice; nothing was charged",
			"invoice_id", inv.ID, "error", err)
	} else {
		slog.InfoContext(ctx, "charge stopped before its confirm; nothing was charged", "invoice_id", inv.ID, "error", err)
	}
	// Keep the error's text but not what it matches, so no caller takes it for
	// a decline.
	return &notConfirmedError{err: errors.New(err.Error())}
}

// createRefused records a create that Stripe refused, because the request was
// invalid or the amount too small. There is no payment.
func (s *Stripe) createRefused(ctx context.Context, a chargeAttempt, pe *PaymentError) {
	recordChargeAttempt(ctx, s.invoices, a, "", domain.ChargeAttemptFailed, pe.Message, pe.DeclineCode)
	s.stampFailedWithoutPayment(ctx, a, a.inv, pe.Message)
	recordPaymentCharge("failed")
}

// afterConfirmError ends a charge whose confirm did not succeed. stamped is
// the invoice as it is now: unknown, with this payment.
//
//   - A bank declined: record it as the webhook would (settleFailed). That
//     gives the hold back and tells the customer once.
//   - Stripe refused the request itself: nothing else will report this, so
//     mark the invoice failed with no payment, and cancel the one that was
//     made.
//   - Anything else, such as a timeout, a 429 or a refused key: nobody knows.
//     The invoice says so already. The hold stays until it ends, and then the
//     Reconciler reads the payment.
func (s *Stripe) afterConfirmError(ctx context.Context, a chargeAttempt, stamped domain.Invoice, err error) error {
	paymentIntentID := stamped.StripePaymentIntentID
	var pe *PaymentError
	if errors.As(err, &pe) && !pe.Unknown {
		// ConfirmPaymentIntent names the payment only when a bank declined.
		// When it is empty, Stripe refused the request.
		if pe.PaymentIntentID != "" {
			s.settleOwnDecline(ctx, a, stamped, pe)
		} else {
			recordChargeAttempt(ctx, s.invoices, a, paymentIntentID, domain.ChargeAttemptFailed, pe.Message, pe.DeclineCode)
			s.stampFailedWithoutPayment(ctx, a, stamped, pe.Message)
			if cerr := s.client.CancelPaymentIntent(ctx, paymentIntentID); cerr != nil {
				slog.WarnContext(ctx, "could not cancel the PaymentIntent of a confirm Stripe refused; it stays unconfirmed at Stripe and takes no money",
					"invoice_id", stamped.ID, "stripe_payment_intent_id", paymentIntentID, "error", cerr)
			}
		}
		recordPaymentCharge("failed")
		return fmt.Errorf("payment failed: %w", pe)
	}

	var ke *StripeKeyError
	if errors.As(err, &ke) {
		s.reportUnusableKey(ctx, a.tenantID, a.livemode, stamped.ID, ke)
	}
	unknown := &PaymentError{Message: err.Error(), Unknown: true, PaymentIntentID: paymentIntentID}
	if pe != nil {
		unknown.Message = pe.Message
	}
	slog.WarnContext(ctx, "payment intent outcome unknown — the unknown sweep reads it once the charge hold ends",
		"invoice_id", stamped.ID, "stripe_payment_intent_id", paymentIntentID, "idempotency_key", a.sentKey(), "error", unknown.Message)
	// Note for the timeline what Stripe said, also when the caller's time has
	// run out.
	noteCtx := ctx
	if !errors.Is(ctx.Err(), context.Canceled) {
		var cancelNote context.CancelFunc
		noteCtx, cancelNote = run.Record(ctx)
		defer cancelNote()
	}
	recordChargeAttempt(noteCtx, s.invoices, a, paymentIntentID, domain.ChargeAttemptUnknown, unknown.Message, "")
	recordPaymentCharge("failed")
	if ke != nil {
		// Say that the key was refused at the confirm: the invoice is unknown
		// now, and cannot be collected again until the payment has been read.
		return &StripeKeyError{Reason: ke.Reason, Message: ke.Message, AtConfirm: true}
	}
	return fmt.Errorf("payment state unknown: %w", unknown)
}

// releaseUnsentHold gives back the hold of a charge that took no money, so the
// next charge need not wait for it to end. It keeps the charge counter, so
// that charge sends the same key. It works after the caller's ctx has ended.
// If it fails, the hold ends by itself, and the next charge sends a new key.
func (s *Stripe) releaseUnsentHold(ctx context.Context, tenantID, invoiceID string, hold domain.ChargeHold, why string) {
	if err := s.invoices.ReleaseChargeHold(ctx, tenantID, invoiceID, hold); err != nil {
		slog.WarnContext(ctx, "release charge hold of a charge that took no money failed — the invoice waits until its hold ends, within 5 minutes",
			"invoice_id", invoiceID, "reason", why, "error", err)
	}
}

// reportUnusableKey tells the operator that charges for this tenant and mode
// wait for a working Stripe key. It counts a metric and logs an error. For a
// key that Stripe refused it also saves the notice that Settings → Payments
// shows. If that fails, the next charge tries again.
func (s *Stripe) reportUnusableKey(ctx context.Context, tenantID string, livemode bool, invoiceID string, ke *StripeKeyError) {
	recordStripeKeyUnusable(ke.Reason)
	slog.ErrorContext(ctx, "charge not sent: Stripe refused this tenant's API key, or none is connected for this mode. Charges for this tenant and mode are paused (not failed) until the key is fixed under Settings → Payments",
		"tenant_id", tenantID, "mode", domain.ModeName(livemode), "invoice_id", invoiceID,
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
			"tenant_id", tenantID, "mode", domain.ModeName(livemode), "error", err)
	}
}

// clearRejectedKey removes the notice of a refused key after a charge has
// worked with it. Without this the notice would stay when the key was given
// the permission at Stripe, because nothing changed here. If it fails, the
// next charge tries again.
func (s *Stripe) clearRejectedKey(ctx context.Context, tenantID string, livemode bool) {
	if s.keyHealth == nil {
		return
	}
	clearCtx, cancel := run.Record(ctx)
	defer cancel()
	if err := s.keyHealth.ClearKeyRejected(clearCtx, tenantID, livemode); err != nil {
		slog.WarnContext(ctx, "could not clear the refused Stripe key notice in Settings; the next charge that goes through tries again",
			"tenant_id", tenantID, "mode", domain.ModeName(livemode), "error", err)
	}
}

// logRefusedChargeOutcome logs a failed charge that was not saved, because
// something else was recorded while it ran. Often that is this charge's own
// webhook. attemptPI is empty when there was no payment.
func logRefusedChargeOutcome(ctx context.Context, current domain.Invoice, attemptPI, sentKey string) {
	if attemptPI != "" && current.StripePaymentIntentID == attemptPI {
		slog.InfoContext(ctx, "charge outcome already recorded by its webhook; stamp skipped",
			"invoice_id", current.ID, "stripe_payment_intent_id", attemptPI,
			"recorded_payment_status", current.PaymentStatus)
		return
	}
	slog.WarnContext(ctx, "another payment outcome was recorded on this invoice while this charge was in flight; this charge's failure was not written over it",
		"invoice_id", current.ID,
		"attempt_payment_intent_id", attemptPI,
		"recorded_payment_status", current.PaymentStatus,
		"recorded_payment_intent_id", current.StripePaymentIntentID,
		"paid_out_of_band", current.PaidOutOfBand,
		"invoice_status", current.Status,
		"idempotency_key", sentKey,
	)
}

// piPurposeTopup is the purpose of a card charge for an unpaid top-up. When it
// is declined the customer gets no email, because they owe nothing; the
// operator sees the decline on the draft.
const piPurposeTopup = "topup"

// PurposeHostedInvoicePay is the purpose of a payment made on the customer's
// payment page. Hardcount never waits for one, so its decline is saved on its
// attempt and does not change the invoice (SettleFailed).
const PurposeHostedInvoicePay = "hosted_invoice_pay"

// stampFailedWithoutPayment marks the invoice failed when Stripe refused the
// request and there is no payment. No webhook will report that, and the
// customer is told nothing. It gives the hold back. inv has the charge counter
// to compare. It goes on after the caller's time has run out, because the
// refusal is known.
func (s *Stripe) stampFailedWithoutPayment(ctx context.Context, a chargeAttempt, inv domain.Invoice, message string) {
	ctx, cancel := run.Record(clock.AtArrival(ctx, s.clock)) // Stripe's refusal is a result: see SettleFailed
	defer cancel()
	fresh, applied, err := stampRefusedWithRetry(ctx, s.invoices, a.tenantID, inv, message)
	switch {
	case err != nil:
		// Nothing was charged, but the invoice does not show the failure.
		slog.ErrorContext(ctx, "CRITICAL: could not persist a failed charge on the invoice",
			"invoice_id", inv.ID, "idempotency_key", a.sentKey(), "error", err)
	case !applied:
		logRefusedChargeOutcome(ctx, fresh, "", a.sentKey())
	}
}

// settleOwnDecline records this charge's decline through settleFailed, and
// tries again if that fails. If every try fails, the webhook or the reconciler
// records it. Trying again after a save whose answer was lost is safe: the
// customer is told once for each payment.
func (s *Stripe) settleOwnDecline(ctx context.Context, a chargeAttempt, inv domain.Invoice, pe *PaymentError) {
	var current domain.Invoice
	var res domain.PaymentFailureResult
	err := retryWrite(ctx, func(int) (err error) {
		current, res, err = s.settleFailed(ctx, a.tenantID, inv, PaymentFailure{
			PaymentIntentID:       inv.StripePaymentIntentID,
			Message:               pe.Message,
			Purpose:               a.purpose,
			ChargedAtSeq:          &inv.ChargeAttemptSeq,
			DeclineCode:           pe.DeclineCode,
			StripePaymentMethodID: a.params.StripePaymentMethodID,
			CardMessage:           pe.CardMessage,
		}, SourceChargeResponse)
		return err
	})
	switch {
	case err != nil:
		slog.ErrorContext(ctx, "could not record a declined charge — its webhook or the unknown sweep records it",
			"invoice_id", inv.ID, "stripe_payment_intent_id", inv.StripePaymentIntentID, "error", err)
	case !res.Recorded:
		logRefusedChargeOutcome(ctx, current, inv.StripePaymentIntentID, a.sentKey())
	}
}

// stampRefusedWithRetry saves that Stripe refused a charge, and tries again if
// that fails.
//
// It saves only while the charge counter is the one the attempt read. applied
// is false, with no error, when something else was recorded meanwhile, and
// current is the invoice as it is now.
//
// A first try may have been saved and its answer lost. The second then finds
// the counter moved by one and this same outcome, and counts it as applied. In
// one rare case that is wrong, when another charge took the ended hold, and
// then only the log line differs.
func stampRefusedWithRetry(ctx context.Context, invoices InvoiceUpdater, tenantID string, inv domain.Invoice, message string) (current domain.Invoice, applied bool, err error) {
	err = retryWrite(ctx, func(try int) (err error) {
		current, applied, err = invoices.StampChargeRefused(ctx, tenantID, inv.ID, inv.ChargeAttemptSeq, message)
		if try > 0 && current.ChargeAttemptSeq == inv.ChargeAttemptSeq+1 &&
			current.PaymentStatus == domain.PaymentFailed && current.StripePaymentIntentID == "" {
			applied = true
		}
		return err
	})
	return current, applied, err
}

// retryWrite calls write up to three times, over 600 ms, so that a short
// database failure does not lose what Stripe answered. It calls it once even
// when ctx has ended, because write may not depend on it. try counts from 0.
func retryWrite(ctx context.Context, write func(try int) error) error {
	delays := []time.Duration{0, 100 * time.Millisecond, 500 * time.Millisecond}
	var err error
	for try, d := range delays {
		if d > 0 {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return fmt.Errorf("stopped before try %d: %w", try+1, ctx.Err())
			}
		}
		if err = write(try); err == nil {
			return nil
		}
	}
	return fmt.Errorf("failed after %d tries: %w", len(delays), err)
}

// recordChargeAttempt saves an attempt's outcome (ADR-102). OccurredAt is when
// the row is written; the store also saves ctx's time, which is when the
// attempt began. paymentIntentID is "" when Stripe refused the create. Do not
// use a.inv's: that may be an earlier attempt's. An error is only logged: the
// timeline then lacks this outcome, and no money is affected.
func recordChargeAttempt(ctx context.Context, invoices InvoiceUpdater, a chargeAttempt, paymentIntentID string, outcome domain.ChargeAttemptOutcome, reason, declineCode string) {
	row := domain.InvoiceChargeAttempt{
		InvoiceID:             a.inv.ID,
		StripePaymentIntentID: paymentIntentID,
		Trigger:               a.trigger,
		Outcome:               outcome,
		ProviderReason:        reason,
		DeclineCode:           declineCode,
		StripePaymentMethodID: a.params.StripePaymentMethodID,
		AmountCents:           a.params.AmountCents,
		OccurredAt:            time.Now().UTC(),
	}
	if err := invoices.RecordChargeAttempt(ctx, a.tenantID, row); err != nil {
		slog.WarnContext(ctx, "record charge attempt failed — the invoice timeline will not show this outcome",
			"invoice_id", a.inv.ID, "stripe_payment_intent_id", paymentIntentID, "error", err)
	}
}

// HandleWebhook handles one Stripe event, and then saves it as handled. That
// order matters. An event saved first, whose work then failed, would be
// skipped when Stripe sends it again, and lost.
//
//   - When the work fails and could succeed later, it returns the error and
//     saves nothing. The handler answers 5xx, and Stripe sends the event
//     again.
//   - When it can never succeed, because what the event names is not here
//     (errs.ErrNotFound), it saves the event and returns nil. Sending it again
//     would change nothing.
//
// So an event can be handled twice, and everything it does must be safe to
// repeat.
func (s *Stripe) HandleWebhook(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) error {
	seen, err := s.webhooks.WasProcessed(ctx, tenantID, event.StripeEventID)
	if err != nil {
		return fmt.Errorf("webhook dedup pre-check: %w", err)
	}
	if seen {
		slog.InfoContext(ctx, "duplicate webhook event, skipping", "stripe_event_id", event.StripeEventID)
		return nil
	}

	if procErr := s.processEvent(ctx, tenantID, event); procErr != nil {
		if isTransientWebhookError(procErr) {
			// Save nothing, so the event is handled when Stripe sends it
			// again.
			return procErr
		}
		// It can never succeed. Save it below, so the history shows it and
		// Stripe stops sending it.
		slog.WarnContext(ctx, "webhook permanently unprocessable — acking without retry",
			"stripe_event_id", event.StripeEventID,
			"event_type", event.EventType,
			"error", procErr)
	}

	// Save the event as handled.
	if _, _, err := s.webhooks.IngestEvent(ctx, tenantID, event); err != nil {
		return fmt.Errorf("ingest webhook event: %w", err)
	}
	return nil
}

// processEvent does the work of one event, and nothing for a type it does not
// know.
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
		// Only log it. Stripe's page has shown the customer the error.
		slog.InfoContext(ctx, "setup_intent.setup_failed",
			"stripe_event_id", event.StripeEventID,
			"failure_message", event.FailureMessage)
		return nil
	case "refund.created", "charge.refund.updated", "refund.updated", "refund.failed":
		// All four carry the whole refund, and only its status matters.
		return s.handleRefundUpdated(ctx, tenantID, event)
	case "charge.dispute.created", "charge.dispute.updated", "charge.dispute.closed":
		// All three carry the whole dispute as it was when the event was made.
		return s.handleDispute(ctx, tenantID, event)
	default:
		slog.DebugContext(ctx, "unhandled webhook event type", "event_type", event.EventType)
		return nil
	}
}

// bindEvent gives ctx one time for all that the event does, if it has none. A
// webhook has its request's. The restore catch-up handles many events and sets
// none.
func (s *Stripe) bindEvent(ctx context.Context) context.Context {
	return clock.EnsureEffectiveNow(ctx, s.clock)
}

// isTransientWebhookError reports whether it helps if Stripe sends the event
// again. It does not when what the event names is not here. It may for any
// other error.
func isTransientWebhookError(err error) bool {
	return !recordAbsent(err)
}

// recordAbsent reports whether err means that what an event names is not here.
func recordAbsent(err error) bool {
	return errors.Is(err, errs.ErrNotFound)
}

// handleSetupIntentSucceeded saves the card a customer has saved at Stripe. It
// reads the event's body again for the fields that only this event has.
func (s *Stripe) handleSetupIntentSucceeded(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) error {
	if s.pmAttacher == nil {
		slog.DebugContext(ctx, "setup_intent.succeeded: no PaymentMethodAttacher wired, skipping")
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
	stripePaymentMethodID := parsed.Data.Object.PaymentMethod
	// The event names our customer, so the card was saved through Hardcount to
	// be charged: make it the default (ADR-021). Decide this before the lookup
	// below, which also finds the customer of a card saved outside Hardcount.
	// That one is only added.
	fromHardcountSetup := customerID != ""

	// The card was saved outside Hardcount. Save it all the same if one of our
	// customers has this Stripe customer. If that cannot be read return an
	// error, so Stripe sends the event again.
	if customerID == "" {
		if stripeCustomerID := parsed.Data.Object.Customer; stripeCustomerID != "" {
			resolved, rerr := s.customerResolver.GetByStripeCustomerID(ctx, tenantID, stripeCustomerID)
			if rerr != nil && !errors.Is(rerr, errs.ErrNotFound) {
				return fmt.Errorf("resolve customer by stripe id %s: %w", stripeCustomerID, rerr)
			}
			customerID = resolved.ID
		}
	}

	if stripePaymentMethodID == "" {
		// There is no card to save.
		slog.WarnContext(ctx, "setup_intent.succeeded with no payment_method — skipping",
			"stripe_event_id", event.StripeEventID)
		return nil
	}
	if customerID == "" {
		// None of our customers has this Stripe customer. The card is for
		// something else the tenant sells on the same Stripe account. The
		// not-found error makes HandleWebhook accept the event.
		return fmt.Errorf("setup_intent.succeeded: no Hardcount customer holds stripe customer %q (pm %s): %w",
			parsed.Data.Object.Customer, stripePaymentMethodID, errs.ErrNotFound)
	}
	ctx = s.bindEvent(ctx)

	// This also queues payment_method.attached, if the card changed (ADR-040,
	// ADR-131).
	pm, err := s.pmAttacher.AttachForWebhook(ctx, tenantID, customerID, stripePaymentMethodID, fromHardcountSetup,
		domain.EventPaymentMethodAttached, map[string]any{"stripe_payment_method_id": stripePaymentMethodID})
	if errors.Is(err, domain.ErrCardOfAnotherCustomer) {
		// The card is another customer's. Only something made outside
		// Hardcount can say otherwise. Nothing was saved, and trying again
		// would not change that, so accept the event.
		slog.WarnContext(ctx, "setup_intent.succeeded: the card is saved under another customer, not attached — acking event",
			"stripe_event_id", event.StripeEventID, "customer_id", customerID, "stripe_payment_method_id", stripePaymentMethodID, "error", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("attach payment method: %w", err)
	}

	if pm == nil {
		// The operator removed this card before the event came. It stays
		// removed, and no event is sent.
		slog.InfoContext(ctx, "setup_intent.succeeded for a removed card: left removed, no payment_method.attached",
			"stripe_event_id", event.StripeEventID, "customer_id", customerID, "stripe_payment_method_id", stripePaymentMethodID)
		return nil
	}

	slog.InfoContext(ctx, "payment method attached via setup_intent",
		"stripe_event_id", event.StripeEventID,
		"customer_id", customerID,
		"stripe_payment_method_id", stripePaymentMethodID,
	)
	return nil
}

// refundWebhookRaceWindow is how old a refund may be for Stripe to be asked to
// send its event again. The event can come before the credit note has saved
// the refund's ID, or before the invoice is marked paid
// (domain.StripeRefundSnapshot.Young). It is longer than Stripe's first wait
// before sending again, and short enough that a refund that is not ours does
// not come back for days.
const refundWebhookRaceWindow = 15 * time.Minute

// disputeWebhookRaceWindow is the same for a dispute whose payment is not
// recorded yet (handleDispute).
const disputeWebhookRaceWindow = refundWebhookRaceWindow

// handleRefundUpdated saves what a refund's event says. What it does depends
// on whose refund it is (ADR-134):
//
//   - With hardcount_cn_id, Hardcount made it: its credit note gets the new
//     status. If no note has its ID yet, a young refund's event is refused, so
//     Stripe sends it again. An old one is accepted, and Retry refund finds
//     the refund later. It is never recorded as made in Stripe.
//   - Without that, but with a payment: ExternalRefundRecorder records it.
//     When no invoice has the payment, unmatchedRefund asks Stripe whose it
//     is.
//   - With neither: it is not of a Hardcount payment, because Hardcount
//     charges only through PaymentIntents (ADR-001). A note that has its ID
//     gets the status; otherwise the event is accepted.
//
// Whether a refund is young is decided by the real clock, because Stripe dates
// it by that. One without a date counts as young.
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
				// FailureReason is Stripe's reason for a failed refund, such
				// as lost_or_stolen_card. The audit row keeps it.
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
	paymentIntentID := stripeObjectID(rf.PaymentIntent)

	if ownCN == "" && paymentIntentID != "" {
		snap := domain.StripeRefundSnapshot{
			StripeEventID:         event.StripeEventID,
			EventAt:               event.OccurredAt,
			StripeRefundID:        rf.ID,
			StripePaymentIntentID: paymentIntentID,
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
		// No note has this refund, and it has no payment either, so it is not
		// ours. Accept the event.
		if ownCN == "" {
			slog.InfoContext(ctx, "refund webhook acknowledged, no matching credit note (not a refund of a Hardcount payment)",
				"stripe_refund_id", rf.ID, "stripe_status", rf.Status, "event_type", event.EventType)
			return nil
		}
		// This is our own refund, and its note has not saved the ID yet.
		// Refuse the event of a young one, so it comes again. Accept an old
		// one: Retry refund finds the refund by its metadata.
		if young {
			return fmt.Errorf("refund %s: no matching credit note yet (recent — retry)", rf.ID)
		}
		slog.WarnContext(ctx, "refund webhook for a Hardcount refund whose credit note never saved its id — acknowledged; Retry refund on the credit note adopts it",
			"stripe_refund_id", rf.ID, "credit_note_id", ownCN, "stripe_status", rf.Status, "event_type", event.EventType)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: apply refund status: %w", event.EventType, err)
	}
	slog.InfoContext(ctx, "refund status reconciled from webhook",
		"stripe_refund_id", rf.ID, "stripe_status", rf.Status, "hardcount_status", status, "event_type", event.EventType)
	return nil
}

// unmatchedRefund handles a refund whose payment no invoice has, by asking
// Stripe whose payment it is:
//
//   - ours: it is not recorded yet, so return an error, and Stripe sends the
//     event again for up to three days;
//   - another tenant's on a shared Stripe account, or one the tenant made
//     outside Hardcount: accept the event;
//   - Stripe cannot say: return an error.
func (s *Stripe) unmatchedRefund(ctx context.Context, tenantID string, event domain.StripeWebhookEvent, refundID, paymentIntentID, status string) error {
	if s.client == nil {
		slog.WarnContext(ctx, "refund webhook names a payment no Hardcount invoice holds, and Stripe cannot be asked whose it is — Stripe will send it again",
			"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "stripe_payment_intent_id", paymentIntentID, "status", status)
		return fmt.Errorf("%s: refund %s: payment %s: no Stripe client to ask whose payment it is (retry)", event.EventType, refundID, paymentIntentID)
	}
	got, err := s.client.GetPaymentIntent(ctx, paymentIntentID)
	if err != nil {
		slog.WarnContext(ctx, "refund webhook names a payment no Hardcount invoice holds, and reading the payment from Stripe failed — Stripe will send it again",
			"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "stripe_payment_intent_id", paymentIntentID, "error", err)
		return fmt.Errorf("%s: refund %s: read payment %s: %w", event.EventType, refundID, paymentIntentID, err)
	}
	if got.TenantID != "" && got.TenantID != tenantID {
		slog.WarnContext(ctx, "refund webhook names another tenant's Hardcount payment on a shared Stripe account — acknowledged",
			"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "stripe_payment_intent_id", paymentIntentID,
			"payment_tenant_id", got.TenantID, "status", status)
		return nil
	}
	if got.InvoiceID != "" {
		slog.WarnContext(ctx, "refund webhook names a Hardcount payment no invoice holds yet — Stripe will send it again; if it keeps failing, find invoice hardcount_invoice_id and its payment",
			"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "stripe_payment_intent_id", paymentIntentID,
			"hardcount_invoice_id", got.InvoiceID, "status", status)
		return fmt.Errorf("%s: refund %s: payment %s carries hardcount_invoice_id %s but no invoice holds it yet (retry)",
			event.EventType, refundID, paymentIntentID, got.InvoiceID)
	}
	slog.WarnContext(ctx, "refund webhook names a payment no Hardcount invoice holds — acknowledged",
		"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "stripe_payment_intent_id", paymentIntentID, "status", status)
	return nil
}

// recordExternalRefund records a refund that someone made in Stripe (ADR-134).
// If Hardcount does not know the refund's status, or it has no amount or
// currency, it returns an error. The operator then sees the failed delivery in
// Stripe, and the refund is not lost.
func (s *Stripe) recordExternalRefund(ctx context.Context, tenantID string, event domain.StripeWebhookEvent, snap domain.StripeRefundSnapshot) error {
	refundID, status := snap.StripeRefundID, string(snap.Status)
	if !snap.Status.Valid() {
		slog.ErrorContext(ctx, "refund webhook carries a status Hardcount does not know — failing the delivery so Stripe redelivers it; add the status to domain.StripeRefundStatus and the invoice_stripe_refunds CHECK",
			"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "status", status)
		return fmt.Errorf("%s: refund %s has unknown status %q", event.EventType, refundID, status)
	}
	res, err := s.externalRefunds.RecordStripeRefund(ctx, tenantID, snap)
	if recordAbsent(err) {
		return s.unmatchedRefund(ctx, tenantID, event, refundID, snap.StripePaymentIntentID, status)
	}
	if err != nil {
		return fmt.Errorf("%s: record refund %s: %w", event.EventType, refundID, err)
	}
	attrs := []any{"stripe_event_id", event.StripeEventID, "stripe_refund_id", refundID, "status", status, "credit_note_id", res.CreditNoteID}
	if res.Refund != nil {
		attrs = append(attrs, "invoice_id", res.Refund.InvoiceID, "outcome", string(res.Refund.Outcome),
			"review_reason", string(res.Refund.ReviewReason))
	}
	slog.InfoContext(ctx, "refund made in Stripe recorded from webhook", attrs...)
	return nil
}

// handleDispute saves a dispute on the invoice whose payment it is about. It
// never changes the invoice's payment status and never moves money.
//
// It returns nil when the dispute is saved, or was already. The errors:
//
//   - no invoice has the payment, and the dispute is old: ErrNotFound, so the
//     event is accepted. The tenant can take cards outside Hardcount too;
//   - the same, but the dispute is young: an error that makes Stripe send it
//     again, because our payment may not be recorded yet;
//   - a status it does not know, or a body it cannot read: an error too. The
//     operator then sees the failed delivery in Stripe, and the dispute is not
//     lost.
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
	paymentIntentID := stripeObjectID(dp.PaymentIntent)
	if paymentIntentID == "" {
		// Hardcount charges only through PaymentIntents (ADR-001), so this
		// dispute is not about one of our payments.
		return fmt.Errorf("%s: dispute %s names no payment intent: %w", event.EventType, dp.ID, errs.ErrNotFound)
	}
	snap := domain.DisputeSnapshot{
		StripeEventID:         event.StripeEventID,
		EventAt:               event.OccurredAt,
		StripeDisputeID:       dp.ID,
		StripeChargeID:        stripeObjectID(dp.Charge),
		StripePaymentIntentID: paymentIntentID,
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
		// No invoice has the payment. It may be ours and not recorded yet:
		// Stripe's test cards open a dispute right after the charge. So refuse
		// the event of a young dispute, or of one without a date, and Stripe
		// sends it again. An old one is not ours. Use the real clock, because
		// Stripe dates the dispute by it.
		if dp.Created == 0 || time.Now().Unix()-dp.Created < int64(disputeWebhookRaceWindow.Seconds()) {
			return fmt.Errorf("%s: dispute %s: no invoice holds payment %s yet (recent dispute — retry)", event.EventType, dp.ID, paymentIntentID)
		}
		slog.WarnContext(ctx, "dispute webhook names a payment no Hardcount invoice holds — acknowledged; if it is a Hardcount charge, find the invoice by this payment intent",
			"stripe_event_id", event.StripeEventID, "stripe_dispute_id", dp.ID,
			"stripe_payment_intent_id", paymentIntentID, "status", dp.Status)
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

	// Record the payment as the charge and the reconciler do (ADR-049).
	var captured int64
	if event.AmountCents != nil {
		captured = *event.AmountCents
	}
	// Compare the payment's currency with the invoice's (ADR-100). Hardcount
	// charges in the invoice's, so a difference means something is wrong.
	// Report it and go on, because the money has moved. Do this before
	// recording the payment: if the report fails, Stripe sends the event again
	// and both are recorded then.
	//
	// Stripe writes the currency in lower case, and Hardcount in upper case.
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

	// Find the invoice by its payment, or else by the ID in the metadata.
	inv, err := s.invoices.GetByStripePaymentIntentID(ctx, tenantID, event.PaymentIntentID)
	if err != nil && event.InvoiceID != "" {
		inv, err = s.invoices.Get(ctx, tenantID, event.InvoiceID)
	}
	if err != nil {
		return fmt.Errorf("find invoice for PI %s: %w", event.PaymentIntentID, err)
	}
	ctx = s.bindEvent(ctx)

	// SettleFailed decides whether this changes the invoice (ADR-049). It
	// needs the purpose, because a decline on a payment page never does. If
	// the body cannot be read return an error: a guess could mark the invoice
	// failed.
	md, err := piMetadata(event.Payload)
	if err != nil {
		return fmt.Errorf("decode payment_intent.payment_failed metadata: %w", err)
	}
	d := declineFromEventPayload(event.Payload)
	return s.SettleFailed(ctx, tenantID, inv, PaymentFailure{
		PaymentIntentID:       event.PaymentIntentID,
		Message:               event.FailureMessage,
		Purpose:               md["hardcount_purpose"],
		DeclineCode:           d.code,
		StripePaymentMethodID: d.stripePaymentMethodID,
		CardMessage:           d.cardMessage,
	}, SourceWebhook)
}

// eventDecline is what a payment_intent.payment_failed event says of the
// decline.
type eventDecline struct {
	code, stripePaymentMethodID, cardMessage string
}

// declineFromEventPayload reads the decline's code, the card and the message
// for the customer from the event. Each is empty when it cannot be read. The
// decline then counts as an ordinary one, and is still recorded.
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
		code:                  declineCodeOf(lpe.Type, lpe.Code, lpe.DeclineCode),
		stripePaymentMethodID: stripeObjectID(lpe.PaymentMethod),
		cardMessage:           cardErrorMessage(lpe.Type, lpe.Message),
	}
}

// stripeObjectID returns the ID in a Stripe field that is either an object or
// only an ID, and "" when it has none.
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

// piMetadata returns the metadata of the event's object. It is nil when there
// is none, and an error when the body cannot be read.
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
	// Find our customer in the metadata.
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
			// Return an error, so Stripe sends the event again. Accepting it
			// would lose the card.
			return fmt.Errorf("decode checkout.session.completed: %w", err)
		}
		customerID = raw.Data.Object.Metadata["hardcount_customer_id"]
		sessionID = raw.Data.Object.ID
		hardcountPurpose = raw.Data.Object.Metadata["hardcount_purpose"]
		if event.CustomerExternalID == "" {
			event.CustomerExternalID = raw.Data.Object.Customer
		}
	}
	// Record that this page is finished (ADR-068), so it is not given out
	// again. An error is only logged: the page expires soon.
	if sessionID != "" && s.checkoutSessions != nil {
		if err := s.checkoutSessions.MarkCompleted(ctx, sessionID); err != nil {
			slog.WarnContext(ctx, "checkout claim truth-sync failed", "stripe_session_id", sessionID, "error", err)
		}
	}

	if customerID == "" {
		slog.DebugContext(ctx, "checkout.session.completed missing hardcount_customer_id, skipping")
		return nil
	}
	ctx = s.bindEvent(ctx)

	err := s.RecordCheckoutCard(ctx, tenantID, customerID, event.CustomerExternalID, hardcountPurpose)
	if errors.Is(err, domain.ErrCardOfAnotherCustomer) {
		// The card is another customer's, so this page was made outside
		// Hardcount. Nothing was saved, and trying again would not change
		// that, so accept the event.
		slog.WarnContext(ctx, "checkout.session.completed: the card is saved under another customer, not recorded — acking event",
			"stripe_event_id", event.StripeEventID, "customer_id", customerID,
			"stripe_customer_id", event.CustomerExternalID, "error", err)
		return nil
	}
	return err
}

// RecordCheckoutCard saves the card that a customer saved on a payment page
// (ADR-021). The webhook calls it, and the reconciler for a page whose webhook
// was lost.
//
// When both report the same card, it is saved once, with one audit row and one
// payment_method.updated.
func (s *Stripe) RecordCheckoutCard(ctx context.Context, tenantID, customerID, stripeCustomerID, purpose string) error {
	if s.paymentSetups == nil {
		slog.WarnContext(ctx, "payment setup store not configured, cannot update payment status")
		return nil
	}

	// Mark the customer as ready to be charged only when Stripe has a card for
	// them.
	if s.cardFetcher == nil || stripeCustomerID == "" {
		slog.InfoContext(ctx, "checkout.session.completed: no cardFetcher or stripe customer — skipping setup update",
			"customer_id", customerID)
		return nil
	}
	card, err := s.cardFetcher.FetchCardDetails(ctx, stripeCustomerID)
	if err != nil && !errors.Is(err, ErrNoSavedCard) {
		// Return the error. It does not mean there is no card, and accepting
		// the event would lose the one the customer saved.
		return fmt.Errorf("look up the card saved by checkout: %w", err)
	}
	if err != nil {
		// The customer paid without saving the card. The payment itself is
		// recorded by payment_intent.succeeded.
		slog.InfoContext(ctx, "checkout.session.completed: no saved PM (one-off payment) — leaving customer setup unchanged",
			"customer_id", customerID,
			"stripe_customer_id", stripeCustomerID,
			"reason", err.Error())
		return nil
	}

	if cur, err := s.paymentSetups.GetPaymentSetup(ctx, tenantID, customerID); err == nil &&
		cur.SetupStatus == domain.PaymentSetupReady && cur.StripePaymentMethodID == card.StripePaymentMethodID {
		return nil // already recorded (the webhook and the hosted sweep can both report a session)
	}

	// Save the card. No setup_intent.succeeded event comes for a card saved
	// while paying, so this is the only place that does.
	//
	// Do not make it the default. It is the newest card of the Stripe
	// customer, which is a guess at the one they used. The store makes it the
	// default when it is the first, or replaces one the bank refused for good.
	// For a page that only saves a card, setup_intent.succeeded names the
	// exact card and makes it the default.
	//
	// This also queues payment_method.updated, if the card changed (ADR-040,
	// ADR-131). A card the operator removed meanwhile stays removed, with no
	// event.
	var recorded *domain.PaymentMethodView
	cardRemoved := false
	if s.pmAttacher != nil && card.StripePaymentMethodID != "" {
		pm, err := s.pmAttacher.AttachForWebhook(ctx, tenantID, customerID, card.StripePaymentMethodID, false,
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
		StripePaymentMethodID:       card.StripePaymentMethodID,
	}

	// Name the customer in the audit row when they did this on their payment
	// page.
	auditCtx := ctx
	if purpose == PurposeHostedInvoicePay {
		auditCtx = hardcountauth.WithCustomerActor(ctx, customerID)
	}
	var emit func(tx *sql.Tx) error
	if s.auditLogger != nil {
		emit = func(tx *sql.Tx) error {
			return s.auditLogger.LogInTx(auditCtx, tx, audit.Entry{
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
		// We have no such customer in this mode. Trying again would not change
		// that, so accept the event.
		if errors.Is(err, errs.ErrNotFound) {
			slog.WarnContext(ctx, "checkout.session.completed: customer not found for payment-setup mapping — acking event",
				"customer_id", customerID, "stripe_customer_id", stripeCustomerID)
			return nil
		}
		// The customer has another Stripe customer, and that is never replaced
		// (customer.SetStripeCustomerID). Trying again would not change that,
		// so log an error and accept the event. The card was saved above all
		// the same, and could not be charged if it became the default. Every
		// page Hardcount makes uses the saved Stripe customer, so only one
		// made elsewhere gets here.
		if errors.Is(err, errs.ErrInvalidState) {
			slog.ErrorContext(ctx, "checkout.session.completed: the customer is already linked to a different Stripe customer; this session's Stripe customer was not recorded — acking event",
				"customer_id", customerID, "stripe_customer_id", stripeCustomerID, "error", err)
			return nil
		}
		return fmt.Errorf("update payment setup: %w", err)
	}

	slog.InfoContext(ctx, "payment method setup completed",
		"customer_id", customerID,
		"stripe_customer_id", stripeCustomerID,
		"card_brand", setup.CardBrand,
		"card_last4", setup.CardLast4,
	)

	// No card was saved, so payment_method.updated was not queued: log it.
	if cardRemoved {
		slog.InfoContext(ctx, "payment_method.updated not sent: the checkout's card was removed and stays removed",
			"customer_id", customerID, "stripe_customer_id", stripeCustomerID, "stripe_payment_method_id", card.StripePaymentMethodID)
		return nil
	}
	if recorded == nil {
		slog.ErrorContext(ctx, "payment_method.updated not sent: the checkout's card was not recorded as a payment method",
			"customer_id", customerID, "stripe_customer_id", stripeCustomerID, "attacher_wired", s.pmAttacher != nil)
	}
	return nil
}
