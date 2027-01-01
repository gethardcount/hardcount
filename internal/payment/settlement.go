package payment

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"fmt"
	"log/slog"

	hardcountauth "github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

// SettlementSource tags which entry point discovered a payment's terminal
// status, for logs/metrics. The settlement side-effects are identical
// regardless of source — that is the whole point of the primitive (ADR-049):
// a dropped-webhook recovery is byte-identical to the webhook it replaces.
type SettlementSource string

const (
	SourceWebhook        SettlementSource = "webhook"         // inbound payment_intent.* event
	SourceReconciler     SettlementSource = "reconciler"      // the Reconciler's GetPaymentIntent read
	SourceChargeResponse SettlementSource = "charge_response" // the charge's own confirm reply
)

// settleBudget bounds one settle, from its transaction to the steps after it:
// calls to Stripe (92s each at their limit) that expire the invoice's open
// Checkout sessions and read the card.
const settleBudget = 5 * time.Minute

// SettleSucceeded records a payment Stripe took: the invoice becomes paid, at
// the time the result arrived (clock.AtArrival), and the payment's effects
// follow. The webhook, the reconciler and the charge itself all report
// through it, so the effects are the same whichever comes first (ADR-049).
//
// MarkPaidByCard writes the paid row, invoice.paid,
// payment.succeeded and the receipt in one transaction. For an unpaid top-up
// that transaction also issues it (its number, invoice.finalized) and grants
// the credit it sells: invoice.PostgresStore's payInvoice, which calls
// issueTopupTx and grantTopupCreditTx.
//
// After it commits, the invoice's open Checkout pages are expired and the card
// is stamped for the activity timeline. Both are best-effort.
//
// Reporting a payment again is safe. The store decides under the row lock
// whether the invoice is already paid, and an already-paid invoice gets no
// second write, event or email:
//   - paid by this PaymentIntent: nothing happens;
//   - paid by another one, or outside Stripe: the customer paid twice, and
//     payment.duplicate_charge is recorded, once for each charge.
//
// A failed anomaly write fails the call. The caller reports the payment again
// (Stripe redelivers, the reconciler runs again), and that records it.
//
// capturedCents is the amount paid, as the caller knows it:
//   - the webhook passes the PaymentIntent's amount;
//   - the Reconciler passes what Stripe reports as received;
//   - the charge's own success passes the amount due it asked for, since
//     Stripe's confirm reply carries no amount;
//   - 0 means the caller does not know.
//
// The settle transaction compares it against the amount due it books and
// records payment.amount_mismatch when they differ (ADR-068), so the
// difference is never silent. The amount due of an invoice a
// card or Checkout pays does not change while it can be paid. A mismatch
// comes only through a hosted page a release before v0.13.0 opened:
//   - that release lowered the amount due while the page was open, by credit
//     or by a credit note whose expire at Stripe failed, and the customer
//     paid in the hour the page lives;
//   - or the payment is recorded more than 24 hours after the page expired,
//     when the page no longer holds off credit (domain.HostedCheckoutLiveSQL)
//     and credit has lowered the amount due. Credit pays only a usage
//     invoice, and since v0.13.0 no page is opened for one.
func (s *Stripe) SettleSucceeded(ctx context.Context, tenantID string, inv domain.Invoice, paymentIntentID string, capturedCents int64, source SettlementSource) error {
	// The payment is recorded even if the caller goes away: a webhook client
	// that hangs up must not cancel the settle.
	ctx, cancel := run.Detach(clock.AtArrival(ctx, s.clock), settleBudget)
	defer cancel()

	// The receipt's address is looked up here, before the settle's
	// transaction, so no lookup runs while the invoice row is locked.
	receipt := s.buildReceiptHook(ctx, tenantID, inv, capturedCents)
	fresh, paidNow, err := s.invoices.MarkPaidByCard(ctx, tenantID, inv.ID, paymentIntentID, clock.Now(ctx), capturedCents, receipt)
	if errors.Is(err, errs.ErrInvalidState) {
		// The invoice was voided and the customer paid anyway, through a page
		// that could not be expired. No retry can record that payment, so it
		// is reported and the webhook is acknowledged.
		return s.escalatePaymentAnomaly(ctx, tenantID, inv, domain.EventPaymentReceivedOnVoidedInvoice, paymentIntentID, capturedCents, nil,
			"payment succeeded against a non-payable invoice")
	}
	if err != nil {
		return fmt.Errorf("mark invoice paid: %w", err)
	}
	if !paidNow {
		// fresh is the row read under the lock. The caller's copy may be from
		// before the first payment, and would report a repeat of that payment
		// as a second one.
		if paymentIntentID != "" && fresh.StripePaymentIntentID != paymentIntentID {
			return s.escalatePaymentAnomaly(ctx, tenantID, fresh, domain.EventPaymentDuplicateCharge, paymentIntentID, capturedCents, nil,
				"second successful charge on an already-paid invoice")
		}
		slog.InfoContext(ctx, "payment already settled; skipping duplicate success settlement",
			"invoice_id", inv.ID, "stripe_payment_intent_id", paymentIntentID, "source", source)
		return nil
	}

	// The settle's transaction recorded a mismatch (MarkPaidByCard).
	// This is its log line, as the other anomalies have.
	if capturedCents > 0 && capturedCents != fresh.AmountPaidCents {
		logPaymentAnomaly(ctx, tenantID, fresh, domain.EventPaymentAmountMismatch, paymentIntentID, capturedCents,
			"captured amount differs from the amount booked at settle")
	}

	slog.InfoContext(ctx, "payment succeeded",
		"invoice_id", inv.ID,
		"stripe_payment_intent_id", paymentIntentID,
		"source", source,
	)

	// Expire at Stripe any Checkout page still open for this invoice
	// (ADR-068), so a second device cannot pay it. The settle's transaction
	// already closed its row (invoice.markPaidTx). A page whose expire fails
	// ends by itself within an hour.
	s.ExpireCheckoutSessions(ctx, tenantID, fresh)

	// Stamp the card actually charged onto the invoice so the activity
	// timeline can show "Invoice paid · via Visa •••• 4242" (ADR-020).
	// Best-effort — a missing CardFetcher, a non-card PM, or a transient
	// Stripe API error all fall through to "Invoice paid · $29.00" with no
	// sub-line. Lookup goes directly through Stripe (not our paymentmethods
	// table) so one-off Checkout cards the customer never saved still show.
	if s.cardFetcher != nil && paymentIntentID != "" {
		card, cardErr := s.cardFetcher.FetchCardForPaymentIntent(ctx, paymentIntentID)
		if cardErr != nil {
			slog.WarnContext(ctx, "payment succeeded: card resolve failed (timeline sub-line will be empty)",
				"invoice_id", inv.ID, "stripe_payment_intent_id", paymentIntentID, "error", cardErr)
		} else if card.Brand != "" || card.Last4 != "" {
			if err := s.invoices.SetPaymentCard(ctx, tenantID, inv.ID, card.Brand, card.Last4); err != nil {
				slog.WarnContext(ctx, "payment succeeded: persist card details failed",
					"invoice_id", inv.ID, "error", err)
			}
		}
	}

	return nil
}

// PaymentFailure is one report that a PaymentIntent failed, as the three
// sources that learn it hand it to SettleFailed: the charge call's own
// decline (SourceChargeResponse), the payment_intent.payment_failed webhook,
// and the reconciler.
type PaymentFailure struct {
	PaymentIntentID string
	Message         string
	// Purpose is the PaymentIntent's hardcount_purpose metadata. A hosted
	// Checkout attempt never moves the invoice.
	Purpose string
	// ChargedAtSeq is set only by the charge call reporting its own attempt:
	// the charge_attempt_seq it charged with (see
	// domain.PaymentFailureReport).
	ChargedAtSeq *int64
	// DeclineCode is Stripe's decline_code and PaymentMethodID the card it
	// declined, when the source knows them: the charge call from its own
	// error, the webhook and the reconciler from the PaymentIntent's
	// last_payment_error. They land on the attempt row with the failure
	// (domain.PaymentFailureReport), where Collect reads them.
	DeclineCode           string
	StripePaymentMethodID string
	// CardMessage is Stripe's message for a card error, when the source has
	// one (cardErrorMessage): the reason the customer's payment-failed email
	// shows. Message is the invoice's text, and can be Hardcount's own
	// ("reconciled: requires_payment_method", "payment failed") or Stripe's
	// developer text for another error type, so it is never emailed.
	CardMessage string
}

// refusedCardCustomerMessage is the reason the customer's payment-failed
// email gives when the bank refused the card for good (domain.IsHardDecline).
// It does not say why: Stripe asks that lost, stolen and fraud declines be
// shown to the customer as a plain decline
// (https://docs.stripe.com/declines/codes). It says what to do. It does not
// say the card won't be charged again: Collect payment skips it on this
// invoice, but the customer's next invoice still charges it.
const refusedCardCustomerMessage = "Your bank declined this card. Please pay with a different card."

// customerFailureReason is the reason the payment-failed email shows the
// customer: Stripe's message for a card error (CardMessage; none, so no
// reason line, when the source has no such message), except for a card the
// bank refused for good, where "try again later" would be the wrong advice,
// and for a payment the bank wants the customer to confirm, whose email has
// its own copy and no reason line: Stripe's message for it is written for
// the developer ("If the customer is off session, ask them to return to
// your application").
func customerFailureReason(f PaymentFailure) string {
	switch domain.DeclineAskOf(f.DeclineCode) {
	case domain.DeclineAskNewCard:
		return refusedCardCustomerMessage
	case domain.DeclineAskConfirm:
		return ""
	}
	return f.CardMessage
}

// SettleFailed records a payment failure and fires its side effects once per
// PaymentIntent, whichever source reports it first: the charge call's own
// decline, the webhook, or the reconciler. It is the failed-path twin of
// SettleSucceeded (ADR-049).
//
// The store decides whether the report moves the invoice: only a report about
// the attempt the invoice is waiting on does (see
// MarkPaymentFailed). A late decline for an older attempt,
// or a decline on the hosted Checkout page, lands on its own attempt row and
// nothing else.
//
// When it does move the invoice, the first report for the PaymentIntent
// enqueues payment.failed and the customer email in the same transaction as
// the failed stamp. The email is skipped for an invoice that is no longer
// finalized (voided during the charge).
func (s *Stripe) SettleFailed(ctx context.Context, tenantID string, inv domain.Invoice, f PaymentFailure, source SettlementSource) error {
	_, _, err := s.settleFailed(ctx, tenantID, inv, f, source)
	return err
}

// settleFailed is SettleFailed returning the invoice as it now stands and what
// the report did, for the charge call, which logs a report that did not move
// the invoice.
func (s *Stripe) settleFailed(ctx context.Context, tenantID string, inv domain.Invoice, f PaymentFailure, source SettlementSource) (domain.Invoice, domain.PaymentFailureResult, error) {
	// Ignore an out-of-order failure for an already-settled invoice. Webhooks
	// arrive at-least-once and without ordering guarantees, so a stale
	// payment_failed can land AFTER the invoice was marked paid. The store
	// re-checks this under its row lock; this early return only saves the
	// recipient lookup.
	if inv.Status == domain.InvoicePaid || inv.PaymentStatus == domain.PaymentSucceeded {
		slog.InfoContext(ctx, "ignoring out-of-order payment failure for already-settled invoice",
			"invoice_id", inv.ID,
			"invoice_status", inv.Status,
			"payment_status", inv.PaymentStatus,
			"stripe_payment_intent_id", f.PaymentIntentID,
			"source", source,
		)
		return inv, domain.PaymentFailureResult{}, nil
	}

	// The result's time, as for SettleSucceeded: the failed stamp reads the
	// server's clock once, now.
	ctx = clock.AtArrival(ctx, s.clock)
	// Detached before the tx: the stamp, payment.failed and the email commit
	// together, and a webhook disconnect must not cut them. The detached ctx
	// keeps the values (the bound instant).
	ctx, cancel := run.Detach(ctx, settleBudget)
	defer cancel()

	if f.Message == "" {
		f.Message = "payment failed"
	}
	report := domain.PaymentFailureReport{
		PaymentIntentID:       f.PaymentIntentID,
		Message:               f.Message,
		DeclineCode:           f.DeclineCode,
		StripePaymentMethodID: f.StripePaymentMethodID,
		ChargedAtSeq:          f.ChargedAtSeq,
		External:              f.Purpose == PurposeHostedInvoicePay,
	}
	// Recipient resolved before the tx, the notice enqueued inside it, gated
	// on the first notice by the store — the same shape as the paid twin.
	var failedTx func(tx *sql.Tx, fresh domain.Invoice) error
	if !report.External {
		failedTx = s.buildPaymentFailedHook(ctx, tenantID, inv, customerFailureReason(f), domain.DeclineAskOf(f.DeclineCode))
	}

	fresh, res, err := s.invoices.MarkPaymentFailed(ctx, tenantID, inv.ID, report, failedTx)
	if err != nil {
		return domain.Invoice{}, domain.PaymentFailureResult{}, fmt.Errorf("update payment status: %w", err)
	}
	if !res.Recorded {
		slog.InfoContext(ctx, "payment failure recorded on its attempt only — it is not the attempt this invoice is waiting on (an older attempt, a hosted-page attempt, or another outcome was recorded first)",
			"invoice_id", inv.ID,
			"stripe_payment_intent_id", f.PaymentIntentID,
			"invoice_payment_intent_id", fresh.StripePaymentIntentID,
			"invoice_payment_status", fresh.PaymentStatus,
			"source", source,
		)
		return fresh, res, nil
	}
	if res.FirstNotice {
		slog.InfoContext(ctx, "payment failed",
			"invoice_id", inv.ID,
			"stripe_payment_intent_id", f.PaymentIntentID,
			"failure_message", f.Message,
			"source", source,
		)
	} else {
		slog.InfoContext(ctx, "payment failure already recorded for this payment intent; notification skipped",
			"invoice_id", inv.ID, "stripe_payment_intent_id", f.PaymentIntentID, "source", source)
	}
	return fresh, res, nil
}

// receiptAmountCents is the figure the payment receipt calls "your
// payment": the amount Stripe actually captured for THIS charge, or the
// invoice's recorded amount_paid when the caller does not know it. It is not
// the invoice total, which can be more than the charge.
func receiptAmountCents(capturedCents int64, fresh domain.Invoice) int64 {
	if capturedCents > 0 {
		return capturedCents
	}
	if fresh.AmountPaidCents > 0 {
		return fresh.AmountPaidCents
	}
	return fresh.TotalAmountCents
}

// escalatePaymentAnomaly is the shared loud channel for money anomalies the
// settle path DETECTS but must not absorb silently (ADR-068): a duplicate
// charge, a payment on a voided invoice, a charge in another currency (the
// captured-amount mismatch is recorded inside the settle transaction). It
// slog.Errors (ops), then records the anomaly: the durable marker the
// dashboard attention banner reads (operators — the load-bearing surface:
// with auto-refund deferred, the operator IS the refund mechanism) and the
// per-cause webhook event (integrators), in one transaction, once per kind
// and charge (PaymentAnomalyRecorder). extra holds the event's other keys,
// which package domain lists per event (ADR-131), such as
// currency_mismatch's charge_currency; nil for none.
//
// A failed write returns the error, and the caller returns it: the webhook
// answers 5xx and Stripe delivers the charge again, or the reconciler retries
// on its next run. The redelivery detects the anomaly again and records it
// then; one already recorded is not sent twice. An adapter with no recorder
// fails the same way, since the recorder is the only path the marker and the
// event take; the server does not start without one (wired.Must).
func (s *Stripe) escalatePaymentAnomaly(ctx context.Context, tenantID string, inv domain.Invoice, eventType, incomingPI string, capturedCents int64, extra map[string]any, msg string) error {
	logPaymentAnomaly(ctx, tenantID, inv, eventType, incomingPI, capturedCents, msg)
	if s.anomalies == nil {
		return fmt.Errorf("record %s for invoice %s: no payment anomaly recorder is wired (SetAnomalyRecorder)", eventType, inv.ID)
	}
	// The charge that raised the anomaly rides beside the invoice. The
	// invoice is the row the caller passed: on duplicate_charge its
	// stripe_payment_intent_id is the other charge it recorded; on
	// currency_mismatch and received_on_voided_invoice it is whatever the
	// invoice held when the charge arrived (docs/api/webhook-events.md).
	data := map[string]any{
		"incoming_payment_intent_id": incomingPI,
		"captured_cents":             capturedCents,
	}
	for k, v := range extra {
		data[k] = v
	}
	recorded, err := s.anomalies.RecordPaymentAnomaly(ctx, tenantID, inv.ID, eventType, incomingPI, capturedCents, domain.InvoiceWebhookData(inv, data))
	if err != nil {
		return fmt.Errorf("record %s for invoice %s: %w", eventType, inv.ID, err)
	}
	if !recorded {
		slog.InfoContext(ctx, "payment anomaly already recorded for this charge; its event is not sent again",
			"event_type", eventType, "invoice_id", inv.ID, "incoming_payment_intent_id", incomingPI)
	}
	return nil
}

// logPaymentAnomaly is the ops line every payment anomaly writes when it is
// detected.
func logPaymentAnomaly(ctx context.Context, tenantID string, inv domain.Invoice, eventType, incomingPI string, capturedCents int64, msg string) {
	slog.ErrorContext(ctx, "payment anomaly: "+msg,
		"event_type", eventType,
		"invoice_id", inv.ID,
		"tenant_id", tenantID,
		"recorded_payment_intent_id", inv.StripePaymentIntentID,
		"paid_out_of_band", inv.PaidOutOfBand,
		"incoming_payment_intent_id", incomingPI,
		"captured_cents", capturedCents,
		"amount_paid_cents", inv.AmountPaidCents,
	)
}

// StopCollection is the void path's twin of the settle path's cleanup: an
// invoice that will never be collected must stop being PAYABLE at Stripe.
//
// Order matters. Session expiry comes FIRST because Stripe REFUSES to cancel
// a PaymentIntent it created for a Checkout Session ("You cannot perform this
// action on PaymentIntents created by Checkout. Try expiring the Checkout
// Session instead") — so for every hosted-page attempt, PI cancel alone was
// a no-op that logged a warning while the session stayed live until its
// ExpiresAt (<=1h), leaving a voided invoice payable. Found on the FLOW D2
// walk (VLX-000004): void → PI cancel refused → session still open.
// Expiring the session is what actually closes that window; the PI then
// terminates with it.
//
// The PI cancel still runs afterwards for engine-minted PIs (auto-charge,
// Collect) — those are cancelable and have no session.
//
// Both legs are best-effort, and nothing retries either. The void's
// transaction already closed Hardcount's own claims, so Hardcount does not
// collect on this invoice again. A session whose expire fails stays payable
// until its ExpiresAt (at most an hour). A PaymentIntent whose cancel fails
// may stay open at Stripe for good. The customer cannot pay it, because
// Hardcount never shows its client secret. A payment that lands anyway raises
// the ADR-068 payment-received-on-voided-invoice anomaly.
func (s *Stripe) StopCollection(ctx context.Context, tenantID string, inv domain.Invoice) {
	// LiveStripeClient reads the tenant's key from the tenant on ctx. A void
	// run by the billing run carries none, so name this void's
	// tenant, as chargeInvoice does.
	ctx = hardcountauth.WithTenantID(ctx, tenantID)
	s.ExpireCheckoutSessions(ctx, tenantID, inv)
	if inv.StripePaymentIntentID == "" {
		return
	}
	if err := s.client.CancelPaymentIntent(ctx, inv.StripePaymentIntentID); err != nil {
		if errors.Is(err, ErrStripeCredentialsUnavailable) {
			// Nothing was sent. Same cause and level as the session leg's
			// "credentials unreadable" line.
			slog.WarnContext(ctx, "stop collection: payment intent cancel skipped, Stripe credentials unreadable (it stays open at Stripe)",
				"invoice_id", inv.ID, "stripe_payment_intent_id", inv.StripePaymentIntentID, "error", err)
			return
		}
		// Anything other than unreadable credentials. Stripe refused (a
		// Checkout-owned payment intent, which the expire above ends, or
		// one already terminal), or the call failed (network, 5xx, 429, a
		// revoked key), or Stripe is not connected. CancelPaymentIntent
		// keeps only Stripe's message, so the error field says which.
		slog.InfoContext(ctx, "stop collection: payment intent cancel returned an error (it may stay open at Stripe)",
			"invoice_id", inv.ID, "stripe_payment_intent_id", inv.StripePaymentIntentID, "error", err)
		return
	}
	slog.InfoContext(ctx, "stop collection: payment intent canceled", "invoice_id", inv.ID)
}

// ExpireCheckoutSessions expires at Stripe every Checkout session of the
// invoice that may still take a payment, so a customer cannot pay it twice. A
// superseded one counts, when its earlier expire call failed. It runs after a
// payment settles or is recorded, and as StopCollection's first leg. It does
// not cancel the PaymentIntent.
//
// It is best-effort. A session it cannot expire is logged, and its row stays
// as it is: the session ends by itself within an hour (ExpiresAt), and one the
// customer has paid is reported by its webhook or the hosted sweep
// (reconciler_hosted.go), which raises the duplicate-charge alarm.
func (s *Stripe) ExpireCheckoutSessions(ctx context.Context, tenantID string, inv domain.Invoice) {
	if s.checkoutSessions == nil {
		return
	}
	claims, err := s.checkoutSessions.ListUnresolvedForInvoice(ctx, tenantID, inv.ID)
	if err != nil {
		slog.WarnContext(ctx, "settle: list checkout claims for expire failed", "invoice_id", inv.ID, "error", err)
		return
	}
	if s.sessionClients == nil {
		return
	}
	for _, c := range claims {
		sc, err := s.sessionClients.Resolve(ctx, tenantID, c.Livemode)
		if err != nil {
			slog.WarnContext(ctx, "settle: best-effort session expire skipped, Stripe credentials unreadable (ExpiresAt backstop applies)",
				"invoice_id", inv.ID, "claim_id", c.ID, "stripe_session_id", c.StripeSessionID, "error", err)
			continue
		}
		if sc == nil {
			continue
		}
		err = ExpireStripeSession(ctx, sc, c.StripeSessionID)
		if errors.Is(err, ErrSessionCompleted) {
			// The usual case when the payment being settled came from this
			// page: nothing to expire, and its webhook records the session.
			slog.DebugContext(ctx, "settle: checkout session already completed",
				"invoice_id", inv.ID, "claim_id", c.ID, "stripe_session_id", c.StripeSessionID)
			continue
		}
		if err != nil {
			slog.WarnContext(ctx, "settle: best-effort session expire failed (ExpiresAt backstop applies)",
				"invoice_id", inv.ID, "claim_id", c.ID, "stripe_session_id", c.StripeSessionID, "error", err)
			continue
		}
		if err := s.checkoutSessions.MarkExpired(ctx, tenantID, c.ID); err != nil {
			slog.WarnContext(ctx, "settle: mark claim expired failed", "claim_id", c.ID, "error", err)
		}
	}
}

// buildReceiptHook resolves the recipient (plain reads, before the settle
// transaction opens) and returns the hook that enqueues the payment receipt on
// that transaction — so the paid-flip and the receipt commit together
// (ADR-040 amendment; before it a failover between the two lost the receipt
// with the payment standing, and the transition gate suppressed every retry).
// nil when there is nothing to send: no sender wired, or no resolvable
// recipient. The amount comes from the row the transition actually wrote.
func (s *Stripe) buildReceiptHook(ctx context.Context, tenantID string, inv domain.Invoice, capturedCents int64) func(tx *sql.Tx, fresh domain.Invoice) error {
	if s.emailReceipt == nil || s.customerEmail == nil {
		return nil
	}
	email, name, cc, err := s.customerEmail.GetCustomerEmail(ctx, tenantID, inv.CustomerID)
	if err != nil || email == "" {
		slog.WarnContext(ctx, "skip payment receipt email — cannot resolve customer email",
			"invoice_id", inv.ID, "customer_id", inv.CustomerID, "error", err)
		return nil
	}
	// A top-up's receipt says what credit was added. Its line was frozen when
	// the top-up was created, so this read before the settle is current. A
	// failed read sends the receipt without that line.
	var credit *domain.TopupCredit
	if inv.UnpaidTopup() {
		items, err := s.invoices.ListLineItems(ctx, tenantID, inv.ID)
		if c, ok := domain.TopupCreditOf(items); err == nil && ok {
			credit = &c
		} else {
			slog.WarnContext(ctx, "payment receipt: the top-up's credit could not be read; the receipt leaves out the credit added",
				"invoice_id", inv.ID, "error", err)
		}
	}
	// The number is the paid row's: a top-up takes its number in the settle.
	return func(tx *sql.Tx, fresh domain.Invoice) error {
		return s.emailReceipt.SendPaymentReceiptTx(ctx, tx, tenantID, email, cc, name,
			fresh.InvoiceNumber, receiptAmountCents(capturedCents, fresh), inv.Currency, inv.PublicToken, credit)
	}
}

// buildPaymentFailedHook is the decline-notice counterpart of
// buildReceiptHook. SettleFailed skips it for a hosted attempt. ask selects
// the email's copy.
func (s *Stripe) buildPaymentFailedHook(ctx context.Context, tenantID string, inv domain.Invoice, failureMsg string, ask domain.DeclineAsk) func(tx *sql.Tx, fresh domain.Invoice) error {
	if s.emailPaymentFailed == nil {
		return nil
	}
	if s.customerEmail == nil {
		slog.ErrorContext(ctx, "payment failed email — customer email resolver not wired", "invoice_id", inv.ID)
		return nil
	}
	email, name, cc, err := s.customerEmail.GetCustomerEmail(ctx, tenantID, inv.CustomerID)
	if err != nil || email == "" {
		slog.WarnContext(ctx, "skip payment failed email — cannot resolve customer email",
			"invoice_id", inv.ID, "customer_id", inv.CustomerID, "error", err)
		return nil
	}
	return func(tx *sql.Tx, fresh domain.Invoice) error {
		// Only a finalized invoice asks for payment; the row under the settle
		// lock decides. Not one voided during the charge, and
		// not an unpaid top-up, which owes nothing until it is paid.
		if fresh.Status != domain.InvoiceFinalized {
			return nil
		}
		return s.emailPaymentFailed.SendPaymentFailedTx(ctx, tx, tenantID, email, cc, name,
			inv.InvoiceNumber, failureMsg, inv.PublicToken, ask)
	}
}
