package invoice

import (
	"log/slog"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/activity"
)

// The lines of an invoice's activity (ADR-128). Each function turns one fact
// into an activity.Line: title, amount, problem, details and actor. None of
// them gives a time; fillFromLine adds it.

// legacyStatus is the line's tone as the older status field names it. The dot
// on the Activity card reads that field.
func legacyStatus(t activity.Tone) string {
	switch t {
	case activity.ToneSuccess:
		return "succeeded"
	case activity.ToneFailure:
		return "failed"
	case activity.ToneWarning:
		return "warning"
	}
	return "neutral"
}

// actorFrom returns who an audit row names, or nil when there is no row.
func actorFrom(e *domain.AuditEntry) *activity.Actor {
	if e == nil {
		return nil
	}
	return activity.ActorFromAudit(e.ActorType, e.ActorName)
}

// whyInvoiceExists says why an invoice was made, from its billing_reason. A
// manual invoice needs no reason, because its actor says who made it.
func whyInvoiceExists(inv domain.Invoice) activity.Segment {
	switch inv.BillingReason {
	case domain.BillingReasonSubscriptionCycle:
		if inv.BillingPeriodDisplay != "" {
			return activity.Text("Renewal for " + inv.BillingPeriodDisplay)
		}
		return activity.Text("Renewal")
	case domain.BillingReasonSubscriptionCreate:
		return activity.Text("First invoice")
	case domain.BillingReasonSubscriptionUpdate:
		// Only earlier releases made these invoices.
		return activity.Text("Subscription change")
	case domain.BillingReasonThreshold:
		// Only earlier releases made these invoices.
		return activity.Text("Spend threshold crossed")
	case domain.BillingReasonSubscriptionCancel:
		return activity.Text("Final invoice after cancellation")
	}
	return nil
}

// createdLine is the line for an invoice's creation. sub links its
// subscription, or is nil. A top-up is called a top-up here, because it is not
// an invoice until it is paid.
func createdLine(inv domain.Invoice, actor *activity.Actor, sub *activity.Part) activity.Line {
	l := activity.Line{Kind: "invoice.created", Title: "Invoice created", Tone: activity.ToneNeutral, Actor: actor}
	if inv.BillingReason == domain.BillingReasonTopup {
		l.Title = "Top-up created"
	}
	if why := whyInvoiceExists(inv); why != nil {
		l.Detail = append(l.Detail, why)
	}
	if sub != nil {
		l.Detail = append(l.Detail, activity.Segment{*sub})
	}
	return l
}

// finalizedLine is the line for finalizing. Its amount is the invoice's total,
// before credit paid any of it. A top-up names no operator, because its
// payment issues it.
func finalizedLine(inv domain.Invoice, actor *activity.Actor) activity.Line {
	title := "Invoice finalized"
	if inv.BillingReason == domain.BillingReasonTopup {
		title = "Invoice issued"
	}
	return activity.Line{
		Kind: "invoice.finalized", Title: title, Tone: activity.ToneNeutral,
		Amount: activity.Amount(inv.TotalAmountCents, inv.Currency), Actor: actor,
	}
}

// topupGrant is the credit a paid top-up granted.
type topupGrant struct {
	cents     int64
	expiresAt *time.Time
}

// creditAddedLine is the line for the credit a top-up's payment added, with
// its expiry if it has one.
func creditAddedLine(cents int64, currency string, expiresAt *time.Time) activity.Line {
	l := activity.Line{Kind: "credit.added", Title: "Credit added", Tone: activity.ToneNeutral, Amount: activity.Amount(cents, currency)}
	if expiresAt != nil {
		l.Detail = append(l.Detail, activity.Segment{activity.T("Expires "), activity.At(*expiresAt)})
	}
	return l
}

// voidedLine is the line for voiding. The tone is neutral, because voiding is
// a choice and not a failure. It cancels the amount still owed. A voided
// top-up was withdrawn before anyone owed it, so it cancels nothing.
func voidedLine(inv domain.Invoice, actor *activity.Actor) activity.Line {
	if inv.BillingReason == domain.BillingReasonTopup {
		return activity.Line{Kind: "invoice.voided", Title: "Top-up withdrawn", Tone: activity.ToneNeutral, Actor: actor}
	}
	return activity.Line{
		Kind: "invoice.voided", Title: "Invoice voided", Tone: activity.ToneNeutral,
		Amount: activity.Amount(inv.AmountDueCents, inv.Currency), Actor: actor,
	}
}

// uncollectibleLine is the line for a write-off. writtenOff is the amount it
// canceled, or nil when no record has it.
func uncollectibleLine(inv domain.Invoice, writtenOff *int64, actor *activity.Actor) activity.Line {
	l := activity.Line{
		Kind: "invoice.marked_uncollectible", Title: "Invoice marked uncollectible", Tone: activity.ToneWarning, Actor: actor,
	}
	if writtenOff != nil {
		l.Amount = activity.Amount(*writtenOff, inv.Currency)
	}
	return l
}

// cardText is the card that paid, such as "Visa •••• 4242", or empty when it
// is not known.
func cardText(brand, last4 string) string {
	return strings.TrimPrefix(formatPaymentCardDetail(brand, last4), "via ")
}

// paidLine is the line for a paid invoice. note is what the operator wrote
// with an offline payment. byNote links the credit note that left nothing due,
// which only notes from earlier versions did; it is nil otherwise.
func paidLine(inv domain.Invoice, note string, actor *activity.Actor, byNote *activity.Part) activity.Line {
	amount := activity.Amount(inv.AmountPaidCents, inv.Currency)
	if inv.PaidOutOfBand {
		// The title does not say "recorded": the actor shows who entered it
		// (ADR-104).
		l := activity.Line{Kind: "invoice.offline_payment_received", Title: "Offline payment received", Tone: activity.ToneSuccess, Amount: amount, Actor: actor}
		if note = strings.TrimSpace(note); note != "" {
			l.Detail = append(l.Detail, activity.Text(note))
		}
		return l
	}
	l := activity.Line{Kind: "invoice.paid", Title: "Invoice paid", Tone: activity.ToneSuccess, Amount: amount, Actor: actor}
	if byNote != nil {
		l.Detail = append(l.Detail, activity.Segment{activity.T("Nothing left due after credit note "), *byNote})
	}
	if c := cardText(inv.PaymentCardBrand, inv.PaymentCardLast4); c != "" {
		l.Detail = append(l.Detail, activity.Text(c))
	}
	if inv.StripePaymentIntentID == "" && inv.CreditsAppliedCents > 0 {
		l.Detail = append(l.Detail, activity.Text("Paid with credits"))
	}
	return l
}

// attemptActor says who made a charge attempt. A payment retry from before
// migration 00278 was always made by Hardcount. Other attempts name nobody.
// Their rows do have an actor since migration 00189, but the timeline does not
// show it.
func attemptActor(a domain.InvoiceChargeAttempt) *activity.Actor {
	if a.Trigger == domain.ChargeTriggerDunningRetry {
		return activity.Automatic()
	}
	return nil
}

// attemptLine is the line for one charge attempt.
func attemptLine(a domain.InvoiceChargeAttempt, inv domain.Invoice) activity.Line {
	l := activity.Line{Amount: activity.Amount(a.AmountCents, inv.Currency), Actor: attemptActor(a)}
	switch a.Outcome {
	case domain.ChargeAttemptFailed:
		l.Kind, l.Title, l.Tone = "payment.failed", "Payment failed", activity.ToneFailure
		l.Problem = activity.DeclineReason(a.DeclineCode, a.ProviderReason)
	case domain.ChargeAttemptBelowMinimum:
		// Stripe refused the amount, not the card: a warning, not a failed
		// payment.
		l.Kind, l.Title, l.Tone = "payment.below_minimum", "Charge refused by Stripe", activity.ToneWarning
		l.Problem = "The amount is below Stripe's minimum charge. Nothing was charged."
	case domain.ChargeAttemptUnknown:
		l.Kind, l.Title, l.Tone = "payment.result_unknown", "Payment result unknown", activity.ToneWarning
		l.Problem = "The payment provider has not confirmed whether this charge went through."
	case domain.ChargeAttemptSucceeded:
		// This row shows only when the invoice is not paid, which is why it
		// needs the operator's attention. Say so.
		l.Kind, l.Title, l.Tone = "payment.succeeded", "Payment succeeded", activity.ToneWarning
		l.Problem = "The invoice is not marked paid yet."
	default:
		// In flight. renderChargeAttempts never shows one, because the notice
		// above the invoice does. The words are here so that no outcome gets
		// another's.
		l.Kind, l.Title, l.Tone = "payment.pending", "Payment in progress", activity.ToneNeutral
	}
	return l
}

// refundReturnedAnotherWayLine is the line for a failed card refund that the
// operator marked as returned another way. cents is its amount, or 0 when the
// audit row is missing; then no amount is shown.
func refundReturnedAnotherWayLine(cn domain.CreditNote, cents int64, actor *activity.Actor) activity.Line {
	l := activity.Line{
		Kind: "credit_note.refund_returned_another_way", Title: "Refund returned another way", Tone: activity.ToneSuccess,
		Actor:  actor,
		Detail: []activity.Segment{{activity.L(activity.LinkCreditNote, cn.ID, cn.CreditNoteNumber)}},
	}
	if cents > 0 {
		l.Amount = activity.Amount(cents, cn.Currency)
	}
	return l
}

// creditNoteLine is the line for a credit note: its total, and where each part
// of it went. refundFailure is Stripe's reason for a failed card refund, or
// empty.
func creditNoteLine(cn domain.CreditNote, actor *activity.Actor, refundFailure string) activity.Line {
	l := activity.Line{
		Kind: "credit_note.issued", Title: "Credit note issued", Tone: activity.ToneSuccess,
		Amount: activity.Amount(cn.TotalCents, cn.Currency), Actor: actor,
		Detail: []activity.Segment{{activity.L(activity.LinkCreditNote, cn.ID, cn.CreditNoteNumber)}},
	}
	if cn.RecordedFromStripe {
		// The note records a refund made in Stripe (ADR-134). The refund is
		// what happened, so it is the title.
		l.Title = "Refunded in Stripe"
	}
	if r := strings.TrimSpace(cn.Reason); r != "" {
		l.Detail = append(l.Detail, activity.Text(activity.CreditNoteReason(r)))
	}
	// A lost dispute: the bank returned this money, not the operator.
	outOfBand := cn.OutOfBandAmountCents
	if cn.ReturnedByBank {
		outOfBand = 0
	}
	refunded := cn.RefundAmountCents > 0 && (cn.RefundStatus == domain.RefundSucceeded || cn.RefundStatus == "")
	if cn.RefundAmountCents > 0 && !refunded {
		// Say "refunded" only once the money has moved. Until then the line
		// says what the card should get, and the problem says what happened
		// instead.
		l.Detail = append(l.Detail, activity.Segment{activity.M(cn.RefundAmountCents, cn.Currency), activity.T(" to card")})
		l.Detail = append(l.Detail, activity.RefundParts(0, cn.CreditAmountCents, outOfBand, cn.Currency)...)
	} else {
		l.Detail = append(l.Detail, activity.RefundParts(cn.RefundAmountCents, cn.CreditAmountCents, outOfBand, cn.Currency)...)
	}
	if cn.ReturnedByBank && cn.OutOfBandAmountCents > 0 {
		l.Detail = append(l.Detail, activity.Segment{activity.M(cn.OutOfBandAmountCents, cn.Currency), activity.T(" returned by the customer's bank in a dispute")})
	}
	if cn.RefundAmountCents > 0 && !refunded {
		switch cn.RefundStatus {
		case domain.RefundFailed:
			// Stripe's reason is a code, such as "expired_or_canceled_card".
			// "unknown" tells the reader nothing, so leave it out.
			l.Tone = activity.ToneFailure
			l.Problem = "Card refund failed."
			if r := humanizeCode(refundFailure); r != "" && strings.TrimSpace(refundFailure) != "unknown" {
				l.Problem = "Card refund failed: " + strings.ToLower(r[:1]) + r[1:]
			}
		case domain.RefundPending:
			l.Tone, l.Problem = activity.ToneWarning, "The card refund is waiting on the payment provider."
		case domain.RefundUnknown:
			// Do not say "not made": the customer may have the money, and the
			// operator would refund again by hand.
			l.Tone, l.Problem = activity.ToneWarning, "The payment provider did not say whether the card refund went through."
		default: // none, although the note has a card part: nothing was sent
			l.Tone, l.Problem = activity.ToneWarning, "No refund was sent to the payment provider."
		}
	}
	return l
}

// emailLine is the line for an email: its name and what became of it, in the
// words used everywhere (activity.EmailLine). cn links the credit note that
// the email is about, or is nil.
func emailLine(evt domain.CustomerEmail, cn *activity.Part) (activity.Line, bool) {
	e := activity.Email{
		Type: evt.EmailType, Status: evt.Status,
		SendFailure: evt.SendFailure, SkipReason: evt.SkipReason, Trigger: evt.Trigger, To: evt.To,
	}
	if cn != nil {
		return activity.EmailLine(e, activity.Segment{*cn})
	}
	return activity.EmailLine(e)
}

// humanizeCode turns a provider's snake_case code into plain words:
// "product_not_received" → "Product not received".
func humanizeCode(code string) string {
	s := strings.TrimSpace(strings.ReplaceAll(code, "_", " "))
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + strings.ToLower(s[1:])
}

// stripeRefundLine is the line for a refund made in Stripe that no credit note
// records (ADR-134). When a note records it, only the note has a line. It
// names no actor, because Hardcount does not know who refunded in Stripe.
func stripeRefundLine(r domain.InvoiceStripeRefund) activity.Line {
	id := activity.Text("Stripe refund " + r.StripeRefundID)
	l := activity.Line{
		Kind: "stripe_refund." + string(r.Outcome), Title: "Refunded in Stripe",
		Amount: activity.Amount(r.AmountCents, r.Currency), Detail: []activity.Segment{id},
	}
	if reason := humanizeCode(r.Reason); reason != "" {
		l.Detail = append(l.Detail, activity.Text("Reason: "+reason))
	}
	switch r.Outcome {
	case domain.StripeRefundOtherPayment:
		l.Title, l.Tone = "Extra payment refunded in Stripe", activity.ToneNeutral
		l.Detail = append(l.Detail, activity.Text("A payment that did not pay this invoice"))
	case domain.StripeRefundNotRefunded:
		// No money moved, so the row asks for no amount.
		l.Title, l.Tone, l.Amount = "Refund in Stripe did not go through", activity.ToneNeutral, nil
		l.Detail = append(l.Detail, activity.Segment{activity.M(r.AmountCents, r.Currency), activity.T(" not refunded")})
		if f := humanizeCode(r.FailureReason); f != "" {
			l.Detail = append(l.Detail, activity.Text(f))
		}
	case domain.StripeRefundDismissed:
		l.Tone = activity.ToneNeutral
		l.Detail = append(l.Detail, activity.Text("Handled outside Hardcount: "+r.DismissedNote))
	case domain.StripeRefundAwaiting:
		// It may not go through, so show no amount.
		l.Title, l.Tone, l.Amount = "Refund in Stripe in progress", activity.ToneNeutral, nil
		l.Detail = append(l.Detail, activity.Segment{activity.M(r.AmountCents, r.Currency), activity.T(" waiting for Stripe")})
	default: // needs_review
		l.Tone = activity.ToneWarning
		l.Problem = "Not recorded here: " + stripeRefundReviewWords(r.ReviewReason) + "."
	}
	return l
}

// stripeRefundReviewWords says why a refund made in Stripe was flagged, in the
// timeline's words.
func stripeRefundReviewWords(r domain.StripeRefundReviewReason) string {
	switch r {
	case domain.StripeRefundReviewInvoiceNotPaid:
		return "the invoice was not paid when Stripe reported it"
	case domain.StripeRefundReviewCurrencyMismatch:
		return "it is in another currency"
	case domain.StripeRefundReviewCreditNoteNotWritten:
		return "Hardcount has not written its credit note yet; record it as a credit note"
	case domain.StripeRefundReviewSeenLate:
		return "Hardcount heard of it more than a day late"
	case domain.StripeRefundReviewCreditNoteRefundFailed:
		return "a credit note's card refund on this invoice failed, and this may replace it"
	case domain.StripeRefundReviewExceedsCreditable:
		return "it is more than the invoice had left to credit"
	default:
		return "it needs review"
	}
}

// disputeLines are the lines for a dispute: one when Stripe opened it, and one
// with the outcome when Stripe closed it. They name no actor, because the
// cardholder's bank raised it.
func disputeLines(d domain.InvoiceDispute) (opened activity.Line, closed *activity.Line) {
	id := activity.Text("Stripe dispute " + d.StripeDisputeID)
	opened = activity.Line{
		Kind: "dispute.opened", Title: "Payment disputed", Tone: activity.ToneWarning,
		Amount: activity.Amount(d.AmountCents, d.Currency), Detail: []activity.Segment{id},
	}
	if r := humanizeCode(d.Reason); r != "" {
		opened.Detail = append(opened.Detail, activity.Text("Reason: "+r))
	}
	if !d.Status.Closed() && d.EvidenceDueBy != nil {
		opened.Detail = append(opened.Detail, activity.Segment{activity.T("Respond in Stripe by "), activity.At(*d.EvidenceDueBy)})
	}
	if d.ClosedAt == nil {
		return opened, nil
	}
	c := activity.Line{Kind: "dispute.closed", Title: "Dispute closed"}
	switch d.Status {
	case domain.DisputeWon:
		c.Tone, c.Amount = activity.ToneSuccess, activity.Amount(d.AmountCents, d.Currency)
		c.Detail = []activity.Segment{activity.Text("Won"), id}
	case domain.DisputeLost:
		c.Tone, c.Amount = activity.ToneFailure, activity.Amount(d.AmountCents, d.Currency)
		c.Problem = "Lost: the bank took the payment back."
		c.Detail = []activity.Segment{id}
	case domain.DisputeWarningClosed:
		c.Tone = activity.ToneNeutral
		c.Detail = []activity.Segment{activity.Text("Inquiry closed without a chargeback"), id}
	case domain.DisputePrevented:
		c.Tone = activity.ToneNeutral
		c.Detail = []activity.Segment{activity.Text("Prevented before a chargeback"), id}
	default:
		// A closed status without words here. The webhook refuses statuses it
		// does not know, so this happens only when one is added to domain and
		// not here.
		slog.Warn("invoice timeline: closed dispute status with no words", "status", string(d.Status), "dispute_id", d.ID)
		c.Tone = activity.ToneNeutral
		c.Detail = []activity.Segment{id}
	}
	return opened, &c
}
