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

// SettlementSource says who reported a payment's result, for the log. What
// happens next is the same for all (ADR-049).
type SettlementSource string

const (
	SourceWebhook        SettlementSource = "webhook"         // inbound payment_intent.* event
	SourceReconciler     SettlementSource = "reconciler"      // the Reconciler's GetPaymentIntent read
	SourceChargeResponse SettlementSource = "charge_response" // the charge's own confirm reply
)

// settleBudget is the time recording one result may take: the transaction, and
// the calls to Stripe after it, 92 seconds each at most.
const settleBudget = 5 * time.Minute

// SettleSucceeded records a payment Stripe took. The webhook, the reconciler
// and the charge itself all call it, so the effects are the same whichever
// comes first (ADR-049).
//
// MarkPaidByCard saves the paid invoice, its events and the receipt in one
// transaction, dated when Stripe's answer came. For an unpaid top-up that also
// issues the invoice and gives the credit. After the commit, the invoice's
// open payment pages are closed and the card is saved for the activity
// timeline. Those two may fail.
//
// It can be called again for the same payment. An invoice that is paid already
// is not changed: if this payment paid it, nothing happens. If another did,
// the customer has paid twice, and payment.duplicate_charge is recorded once.
// If that record fails, so does the call, and the caller reports the payment
// again.
//
// capturedCents is the amount paid: from the webhook the payment's amount,
// from the reconciler what Stripe received, from the charge what it asked for.
// 0 means not known. When it differs from the amount due,
// payment.amount_mismatch is recorded (ADR-068). That can only come from a
// payment page that was opened before v0.13.0, or whose payment is recorded
// more than a day after the page expired.
func (s *Stripe) SettleSucceeded(ctx context.Context, tenantID string, inv domain.Invoice, paymentIntentID string, capturedCents int64, source SettlementSource) error {
	// Go on when the caller goes away: the payment was made.
	ctx, cancel := run.Detach(clock.AtArrival(ctx, s.clock), settleBudget)
	defer cancel()

	// Find the receipt's address before the transaction, so the invoice is not
	// locked meanwhile.
	receipt := s.buildReceiptHook(ctx, tenantID, inv, capturedCents)
	fresh, paidNow, err := s.invoices.MarkPaidByCard(ctx, tenantID, inv.ID, paymentIntentID, clock.Now(ctx), capturedCents, receipt)
	if errors.Is(err, errs.ErrInvalidState) {
		// The invoice was void, and the customer paid on a page that could not
		// be closed. Trying again cannot change that, so report it and accept
		// the webhook.
		return s.escalatePaymentAnomaly(ctx, tenantID, inv, domain.EventPaymentReceivedOnVoidedInvoice, paymentIntentID, capturedCents, nil,
			"payment succeeded against a non-payable invoice")
	}
	if err != nil {
		return fmt.Errorf("mark invoice paid: %w", err)
	}
	if !paidNow {
		// Use fresh, which was read under the lock. The caller's copy may be
		// older than the first payment, and a repeat of that one would look
		// like a second.
		if paymentIntentID != "" && fresh.StripePaymentIntentID != paymentIntentID {
			return s.escalatePaymentAnomaly(ctx, tenantID, fresh, domain.EventPaymentDuplicateCharge, paymentIntentID, capturedCents, nil,
				"second successful charge on an already-paid invoice")
		}
		slog.InfoContext(ctx, "payment already settled; skipping duplicate success settlement",
			"invoice_id", inv.ID, "stripe_payment_intent_id", paymentIntentID, "source", source)
		return nil
	}

	// MarkPaidByCard has recorded the difference. This only logs it, as for
	// the other anomalies.
	if capturedCents > 0 && capturedCents != fresh.AmountPaidCents {
		logPaymentAnomaly(ctx, tenantID, fresh, domain.EventPaymentAmountMismatch, paymentIntentID, capturedCents,
			"captured amount differs from the amount booked at settle")
	}

	slog.InfoContext(ctx, "payment succeeded",
		"invoice_id", inv.ID,
		"stripe_payment_intent_id", paymentIntentID,
		"source", source,
	)

	// Close any payment page of this invoice that is still open at Stripe, so
	// it is not paid again from another device (ADR-068). A page that cannot
	// be closed expires within an hour.
	s.ExpireCheckoutSessions(ctx, tenantID, fresh)

	// Save the card that paid, so the timeline can say "via Visa •••• 4242"
	// (ADR-020). Ask Stripe for it: a card the customer did not save is not in
	// our table. Without it the timeline only leaves that out.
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

// PaymentFailure is a report that a payment failed, from the charge itself,
// the webhook or the reconciler.
type PaymentFailure struct {
	PaymentIntentID string
	Message         string
	// Purpose is the payment's hardcount_purpose. A decline on a payment page
	// never changes the invoice.
	Purpose string
	// ChargedAtSeq is the charge_attempt_seq the charge had. Only the charge
	// itself sets it (domain.PaymentFailureReport).
	ChargedAtSeq *int64
	// DeclineCode is Stripe's code for the decline, and StripePaymentMethodID
	// the card, when the reporter knows them. They are saved on the attempt,
	// where Collect reads them.
	DeclineCode           string
	StripePaymentMethodID string
	// CardMessage is Stripe's message for a card error, if there is one. It is
	// the reason the customer's email gives. Never email Message: it can be
	// Hardcount's own text or one Stripe wrote for developers.
	CardMessage string
}

// refusedCardCustomerMessage is the reason the customer's email gives when the
// bank refused the card for good (domain.IsHardDecline). It does not say why,
// because Stripe asks that a lost or stolen card be shown as a plain decline
// (https://docs.stripe.com/declines/codes).
//
// Do not promise that the card is not charged again. The customer's next
// invoice may charge it.
const refusedCardCustomerMessage = "Your bank declined this card. Please pay with a different card."

// customerFailureReason returns the reason the payment-failed email gives the
// customer, usually Stripe's message for the card. Two cases differ:
//
//   - a card the bank refused for good: "try again later" would be wrong
//     advice;
//   - a payment the customer must confirm: that email has its own text, and
//     Stripe's message is written for developers.
func customerFailureReason(f PaymentFailure) string {
	switch domain.DeclineAskOf(f.DeclineCode) {
	case domain.DeclineAskNewCard:
		return refusedCardCustomerMessage
	case domain.DeclineAskConfirm:
		return ""
	}
	return f.CardMessage
}

// SettleFailed records a payment that failed. The charge, the webhook and the
// reconciler all call it (ADR-049), and its effects happen once for each
// payment.
//
// Only a report about the attempt the invoice is waiting on changes the
// invoice (MarkPaymentFailed). A late decline of an older attempt, or one on a
// payment page, is only saved on its attempt.
//
// When the invoice changes, payment.failed and the customer's email are queued
// in the same transaction. An invoice that was voided meanwhile gets no email.
func (s *Stripe) SettleFailed(ctx context.Context, tenantID string, inv domain.Invoice, f PaymentFailure, source SettlementSource) error {
	_, _, err := s.settleFailed(ctx, tenantID, inv, f, source)
	return err
}

// settleFailed is SettleFailed, and also returns the invoice and what the
// report did. The charge logs a report that changed nothing.
func (s *Stripe) settleFailed(ctx context.Context, tenantID string, inv domain.Invoice, f PaymentFailure, source SettlementSource) (domain.Invoice, domain.PaymentFailureResult, error) {
	// The invoice is paid, and this is an old failure: webhooks come in any
	// order. The store checks again under its lock; returning here only saves
	// a read.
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

	// Date the failure when the answer came.
	ctx = clock.AtArrival(ctx, s.clock)
	// Go on when the caller goes away, so the failure, its event and the email
	// are all saved.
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
	// Find the email's address before the transaction. The store queues the
	// email only for the first report.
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

// receiptAmountCents returns the amount the receipt calls "your payment": what
// Stripe took, or the invoice's amount paid when that is not known. The
// invoice's total can be more.
func receiptAmountCents(capturedCents int64, fresh domain.Invoice) int64 {
	if capturedCents > 0 {
		return capturedCents
	}
	if fresh.AmountPaidCents > 0 {
		return fresh.AmountPaidCents
	}
	return fresh.TotalAmountCents
}

// escalatePaymentAnomaly reports money that came in and does not fit: a second
// payment, a payment on a void invoice, or one in another currency (ADR-068).
// Nothing is refunded by itself, so the operator must see it.
//
// It logs an error. Then, in one transaction and once for each kind and
// charge, it saves the mark that the dashboard's banner shows and queues the
// webhook event (PaymentAnomalyRecorder). extra is the event's other fields
// (ADR-131).
//
// If that fails it returns the error, and the caller must return it too.
// Stripe then sends the payment again, or the reconciler runs again, and it is
// recorded then.
func (s *Stripe) escalatePaymentAnomaly(ctx context.Context, tenantID string, inv domain.Invoice, eventType, incomingPI string, capturedCents int64, extra map[string]any, msg string) error {
	logPaymentAnomaly(ctx, tenantID, inv, eventType, incomingPI, capturedCents, msg)
	if s.anomalies == nil {
		return fmt.Errorf("record %s for invoice %s: no payment anomaly recorder is wired (SetAnomalyRecorder)", eventType, inv.ID)
	}
	// Name the payment that came in beside the invoice. The invoice's own
	// stripe_payment_intent_id can be another one
	// (docs/api/webhook-events.md).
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

// logPaymentAnomaly writes the log line of an anomaly.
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

// StopCollection makes sure a voided invoice can no longer be paid at Stripe.
// It closes its payment pages first and then cancels its payment. Stripe
// refuses to cancel the payment of a page; closing the page ends it. A charge
// Hardcount made has no page, and can be canceled.
//
// Either may fail, and nothing tries again. A page then lives for an hour at
// most. A payment may stay open at Stripe, where the customer has no way to
// pay it. Money that arrives all the same is reported as
// payment.received_on_voided_invoice (ADR-068).
func (s *Stripe) StopCollection(ctx context.Context, tenantID string, inv domain.Invoice) {
	// Put the tenant on ctx. Its Stripe key is found by it, and a background
	// job's ctx has none.
	ctx = hardcountauth.WithTenantID(ctx, tenantID)
	s.ExpireCheckoutSessions(ctx, tenantID, inv)
	if inv.StripePaymentIntentID == "" {
		return
	}
	if err := s.client.CancelPaymentIntent(ctx, inv.StripePaymentIntentID); err != nil {
		if errors.Is(err, ErrStripeCredentialsUnavailable) {
			// Nothing was sent to Stripe.
			slog.WarnContext(ctx, "stop collection: payment intent cancel skipped, Stripe credentials unreadable (it stays open at Stripe)",
				"invoice_id", inv.ID, "stripe_payment_intent_id", inv.StripePaymentIntentID, "error", err)
			return
		}
		// Stripe refused, the call failed, or Stripe is not connected; the
		// error says which. A refusal is normal for a page's payment, and for
		// one that has ended.
		slog.InfoContext(ctx, "stop collection: payment intent cancel returned an error (it may stay open at Stripe)",
			"invoice_id", inv.ID, "stripe_payment_intent_id", inv.StripePaymentIntentID, "error", err)
		return
	}
	slog.InfoContext(ctx, "stop collection: payment intent canceled", "invoice_id", inv.ID)
}

// ExpireCheckoutSessions closes, at Stripe, every payment page of the invoice
// that may still take a payment, replaced ones included, so it is not paid
// twice. It does not cancel the payment itself.
//
// A page it cannot close is logged. It expires within an hour, and if the
// customer pays it first, that is reported as a second payment.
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
			// The payment came from this page, so there is nothing to close.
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

// buildReceiptHook finds who the receipt goes to, and returns the function
// that queues it. That runs in the transaction that marks the invoice paid, so
// a crash cannot lose the receipt (ADR-040). It returns nil when there is no
// one to send it to. Call it before the transaction opens.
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
	// Say on a top-up's receipt what credit was added. If that cannot be read,
	// send the receipt without it.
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
	// Take the number from fresh: a top-up gets its number in this
	// transaction.
	return func(tx *sql.Tx, fresh domain.Invoice) error {
		return s.emailReceipt.SendPaymentReceiptTx(ctx, tx, tenantID, email, cc, name,
			fresh.InvoiceNumber, receiptAmountCents(capturedCents, fresh), inv.Currency, inv.PublicToken, credit)
	}
}

// buildPaymentFailedHook is buildReceiptHook for the payment-failed email. ask
// chooses the email's text.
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
		// Ask for payment only on a finalized invoice, as read under the lock:
		// not on one that was voided meanwhile, and not on a top-up, which
		// owes nothing until it is paid.
		if fresh.Status != domain.InvoiceFinalized {
			return nil
		}
		return s.emailPaymentFailed.SendPaymentFailedTx(ctx, tx, tenantID, email, cc, name,
			inv.InvoiceNumber, failureMsg, inv.PublicToken, ask)
	}
}
