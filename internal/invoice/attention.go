package invoice

import (
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// attentionContext is what the notice depends on beside the invoice itself:
// facts about the customer, the tenant, this server and the invoice's
// payments. readAttentionFacts reads them. When a read fails, it is logged and
// the field keeps its zero value, so each field says what that leads to.
type attentionContext struct {
	// HasPaymentMethod says that the customer has a card that is ready to
	// charge. Without one the operator must act (no_payment_method); with one
	// the charge only has to run (payment_scheduled).
	HasPaymentMethod bool

	// CustomerHasEmail says that the customer has an email address. It is read
	// only for the notice about a missing card. It is false also when the read
	// failed, so that notice then states Hardcount's rule and claims nothing
	// about this customer.
	CustomerHasEmail bool

	// StripeConnected says that the tenant has a Stripe key for the invoice's
	// mode, even one that Stripe refused. Without a key:
	//   - a missing card cannot be added online;
	//   - an unpaid top-up's page cannot take a card, so no payment link is
	//     offered;
	//   - a card on file is not charged automatically.
	//
	// When the read failed it is false, and the notice says that Stripe is not
	// connected. Charging reads the key again, so this is only wrong on
	// screen.
	StripeConnected bool

	// StripeKeyRefused says that there is a key, but Stripe refused it, so no
	// card can be added or charged. The notices then tell the operator to fix
	// the key. An invoice queued for the automatic charge is still tried at
	// each billing run.
	StripeKeyRefused bool

	// HostedPayOff says that HOSTED_INVOICE_BASE_URL is not set. The hosted
	// page then has no Pay button, because Stripe would have no page to send
	// the customer back to, and no link to pay or to add a card can be sent.
	// So the notices do not offer those.
	HostedPayOff bool

	// InvoiceEmailOff says that this server cannot send email, because SMTP is
	// not set up. The notices then offer a link to copy instead of an email.
	InvoiceEmailOff bool

	// PaymentPageOpen says that the customer has a payment page that may still
	// take their money, or a payment there that is not recorded yet
	// (HostedCheckoutLiveSQL). Hardcount refuses to charge meanwhile, so the
	// notice must not offer Retry (ADR-068). It is read for invoices open for
	// payment.
	PaymentPageOpen bool

	// OfferExpired says that an unpaid top-up is past its pay window
	// (domain.Invoice.TopupTooOld), so every way to pay it is refused.
	OfferExpired bool

	// ChargeHeld says that a charge hold is live on a failed invoice: a retry
	// is running or was interrupted. Retry, void and offline payment are
	// refused until the hold ends (ADR-127).
	ChargeHeld bool

	// RetryBlockingDeclineCode is Stripe's decline code when Retry is the
	// wrong thing to offer for the customer's default card. There are two
	// cases:
	//   - the bank refused the card for good (IsHardDecline), so the customer
	//     needs another card;
	//   - the bank wants the customer to confirm the payment
	//     (IsAuthenticationRequired), so the operator sends the payment link.
	//
	// It is empty once another card is the default, and a card the customer
	// adds becomes the default by itself (ADR-126). It is read for failed
	// invoices.
	RetryBlockingDeclineCode string

	// AnomalyReturned says that the customer has back all the money of a
	// payment that had to be returned (domain.PaymentToRefundSQL), so its
	// notice goes. When the read failed it is false, and the notice stays.
	AnomalyReturned bool

	// LostDispute is the newest lost dispute on the invoice's payments, or
	// nil. A failed read also gives nil; the dispute is still on the timeline
	// and in GET /v1/invoices/{id}/disputes.
	LostDispute *domain.InvoiceDispute

	// For a lost dispute on a top-up. TopupNotes are its issued credit notes,
	// read when the dispute names one of them, because the notice shows that
	// note's figures. LeftToReturnCents is what the payment has left to return
	// (creditnote.ReadAmountLeftToReturn), read when the dispute has no note.
	// Either is empty when its read failed.
	TopupNotes        []domain.CreditNote
	LeftToReturnCents *int64

	// OpenChargeback is the newest dispute still open on the invoice's
	// payments, an appeal included but not an inquiry. It is nil when the
	// invoice has a lost one. UnusedCreditCents is the credit that a top-up
	// with such a dispute has unused (creditnote.UnusedCredit). Either is nil
	// when its read failed.
	OpenChargeback    *domain.InvoiceDispute
	UnusedCreditCents *int64

	// Location is the timezone for dates in a notice. decorateInvoice always
	// sets it.
	Location *time.Location

	// StripeRefundReview is a refund made in Stripe that Hardcount flagged
	// instead of recording (ADR-134): the newest one flagged
	// credit_note_not_written, else the newest flagged, else nil. A failed
	// read also gives nil; the refund is still on the timeline and in GET
	// /v1/invoices/{id}/stripe-refunds.
	StripeRefundReview *domain.InvoiceStripeRefund
	// StripeRefundsFlagged is how many refunds are flagged, StripeRefundReview
	// included.
	StripeRefundsFlagged int
}

// classifyInvoiceAttention returns the one notice an invoice shows its
// operator, or nil. It names the cause of the trouble, the most urgent first.
// The first that holds wins:
//
//  1. a payment anomaly, unless the customer has that money back. A lost
//     dispute or a flagged refund on the same invoice changes its words;
//  2. a lost dispute that is Critical: on an ordinary invoice, or on a
//     top-up when no credit note records the loss;
//  3. a flagged refund made in Stripe on a paid top-up. It is Critical,
//     because money went back for credit that the customer still has;
//  4. a lost dispute that is a Warning;
//  5. an open dispute on a top-up's payment;
//  6. a flagged refund made in Stripe on any other invoice;
//  7. the payment states in the last switch. A paid, voided or
//     written-off invoice has none.
//
// It uses only its arguments and reads nothing.
func classifyInvoiceAttention(inv domain.Invoice, atc attentionContext) *domain.Attention {
	// A payment anomaly comes before the check for a finished invoice below,
	// because most are on invoices that are already paid or voided (ADR-068).
	//
	// A lost dispute on the same invoice changes the advice. The bank has
	// given one payment back, so refunding the extra one could return the
	// money twice.
	if inv.PaymentAnomalyKind != "" && !atc.AnomalyReturned {
		att := classifyPaymentAnomaly(inv)
		if atc.LostDispute != nil {
			att = withLostDispute(att, *atc.LostDispute)
		}
		if atc.StripeRefundReview != nil {
			att = withRefundedInStripe(att, inv, *atc.StripeRefundReview, atc.StripeRefundsFlagged)
		}
		return att
	}
	// Steps 2 to 6. A lost dispute comes before an open one, because lost is
	// the later state of the same dispute.
	var lost *domain.Attention
	if atc.LostDispute != nil {
		lost = classifyDisputeLost(inv, *atc.LostDispute, atc)
	}
	refund := atc.StripeRefundReview
	open := atc.OpenChargeback
	switch {
	case lost != nil && lost.Severity == domain.AttentionSeverityCritical:
		return lost
	case refund != nil && inv.IsPaidTopup():
		return classifyRefundedInStripe(inv, *refund, atc.StripeRefundsFlagged)
	case lost != nil:
		return lost
	case open != nil && open.OnTopupPayment(inv) && !open.Status.Inquiry() && !open.Status.Closed():
		return classifyOpenChargeback(inv, *open, atc)
	case refund != nil:
		return classifyRefundedInStripe(inv, *refund, atc.StripeRefundsFlagged)
	}
	if inv.Status == domain.InvoicePaid || inv.Status == domain.InvoiceVoided || inv.Status == domain.InvoiceUncollectible {
		return nil
	}
	switch {
	// Before the failed and pending states, because their Retry and Charge now
	// would be refused while the customer's payment page is open.
	case inv.OpenForPayment() && atc.PaymentPageOpen:
		return classifyPaymentPageOpen()
	// Before the failed and unpaid states, because an expired offer refuses
	// Retry, the payment link and a recorded payment. A payment with no result
	// yet keeps its own notice, since it can still go through.
	case atc.OfferExpired && (inv.PaymentStatus == domain.PaymentPending || inv.PaymentStatus == domain.PaymentFailed):
		return classifyTopupOfferExpired(inv)
	case inv.PaymentStatus == domain.PaymentFailed:
		return classifyPaymentFailure(inv, atc)
	case inv.PaymentStatus == domain.PaymentUnknown:
		return classifyPaymentUnconfirmed(inv)
	// Before every state that offers a card, because no card is charged for a
	// usage invoice.
	case inv.PaidFromCreditOnly() && inv.Status == domain.InvoiceFinalized && inv.PaymentStatus == domain.PaymentPending:
		return classifyPaidFromCredit(inv)
	// A top-up that the customer started waits for the customer, not the
	// operator. It is withdrawn if nobody pays it
	// (Service.WithdrawAbandonedTopups).
	case inv.UnpaidTopup() && inv.PaymentStatus == domain.PaymentPending && inv.CustomerStarted:
		return nil
	case inv.UnpaidTopup() && inv.PaymentStatus == domain.PaymentPending:
		return classifyTopupAwaitingPayment(inv, atc)
	// Before the scheduled charge, because that charge cannot run until there
	// is a card.
	case queuedWithNoCard(inv, atc.HasPaymentMethod):
		return classifyNoPaymentMethod(inv, atc)
	case inv.Status == domain.InvoiceFinalized && inv.PaymentStatus == domain.PaymentPending && inv.AutoChargePending:
		return classifyPaymentScheduled(inv, atc)
	}
	return nil
}

func classifyPaymentFailure(inv domain.Invoice, atc attentionContext) *domain.Attention {
	// Speak to the operator. Stripe's message, "Your card was declined", is
	// for the cardholder, so it goes in ProviderResponse below and not in the
	// headline.
	headline := "The customer's card was declined."
	if inv.LastPaymentError == "" {
		headline = "The customer's payment attempt failed."
	}
	since := inv.UpdatedAt
	switch code := atc.RetryBlockingDeclineCode; {
	case domain.IsHardDecline(code):
		return classifyRefusedCard(inv, code, atc.HostedPayOff, since)
	case domain.IsAuthenticationRequired(code):
		return classifyNeedsConfirmation(inv, atc, since)
	}
	// The notices below offer Retry, which a charge hold refuses.
	if atc.ChargeHeld {
		return classifyChargeHeld()
	}
	if inv.LastPaymentError != "" && inv.StripePaymentIntentID == "" {
		return classifyRefusedCharge(inv, since)
	}
	// Offer a new card first, because the same card will probably be declined
	// again. Retry comes second, for a cause that passes, such as too little
	// money in the account.
	return &domain.Attention{
		Severity: domain.AttentionSeverityCritical,
		Reason:   domain.AttentionReasonPaymentFailed,
		Code:     "payment.declined",
		Message:  headline,
		Actions: []domain.AttentionActionItem{
			{Code: domain.AttentionActionUpdatePaymentMethod, Label: "Update payment method"},
			{Code: domain.AttentionActionRetryPayment, Label: "Retry payment"},
		},
		ProviderResponse: inv.LastPaymentError,
		Since:            &since,
	}
}

// classifyRefusedCharge is the notice when Stripe refused the request itself,
// so no bank was asked and no card was declined. The amount can be below
// Stripe's minimum, for example. Only such a failure has an error and no
// PaymentIntent. A new card is offered second, because the saved card can be
// the cause, as when it no longer exists at Stripe.
func classifyRefusedCharge(inv domain.Invoice, since time.Time) *domain.Attention {
	return &domain.Attention{
		Severity: domain.AttentionSeverityCritical,
		Reason:   domain.AttentionReasonPaymentFailed,
		Code:     "payment.refused",
		Message:  "Stripe refused this charge, so nothing was charged; Stripe's reply says why.",
		Actions: []domain.AttentionActionItem{
			{Code: domain.AttentionActionRetryPayment, Label: "Retry payment"},
			{Code: domain.AttentionActionUpdatePaymentMethod, Label: "Update payment method"},
		},
		ProviderResponse: inv.LastPaymentError,
		Since:            &since,
	}
}

// classifyRefusedCard is the notice when the bank refused the default card for
// good: lost, stolen or another code of IsHardDecline. It asks for a different
// card and does not offer Retry, because Collect payment refuses that card,
// and the card networks charge for retrying it.
//
// A card the customer adds now becomes the default by itself (ADR-126). One
// already on file does not, so the operator is told to choose it. With
// hostedPayOff the hosted page takes no payment, so the notice does not
// mention it.
func classifyRefusedCard(inv domain.Invoice, declineCode string, hostedPayOff bool, since time.Time) *domain.Attention {
	const final = "Stripe's decline code is %s, which Stripe and the card networks treat as final. "
	newCard := "A card the customer saves now, through a setup or update link or by paying on the hosted invoice page, becomes the default by itself; a card already on file needs Set as default on the customer page. "
	hostedPay := "The customer can also pay on the hosted invoice page."
	if hostedPayOff {
		newCard = "A card the customer saves now, through a setup or update link, becomes the default by itself; a card already on file needs Set as default on the customer page. "
		hostedPay = ""
	}
	message := "The customer's bank refused this card for good, and no automatic retry is scheduled; the customer needs a different card."
	detail := fmt.Sprintf(final, declineCode) + newCard +
		"Once another card is the default, Retry payment charges it. " + hostedPay
	return &domain.Attention{
		Severity: domain.AttentionSeverityCritical,
		Reason:   domain.AttentionReasonPaymentFailed,
		Code:     "payment.card_refused",
		Message:  message,
		Detail:   strings.TrimSpace(detail),
		Actions: []domain.AttentionActionItem{
			{Code: domain.AttentionActionUpdatePaymentMethod, Label: "Update payment method"},
		},
		ProviderResponse: inv.LastPaymentError,
		Since:            &since,
	}
}

// classifyNeedsConfirmation is the notice when the bank wants the customer to
// confirm the payment (authentication_required, usually 3-D Secure). The card
// is fine. The customer confirms on the hosted invoice page, so the one action
// is to send the payment link. Retry is not offered: it charges without the
// customer, and the bank would ask again.
//
// It is a Warning and not Critical, because nothing is broken. When the hosted
// page takes no payment, the notice says to set its address first. When this
// server cannot send email, it offers the link to copy.
func classifyNeedsConfirmation(inv domain.Invoice, atc attentionContext, since time.Time) *domain.Attention {
	const (
		why     = "Stripe's code is authentication_required: the bank wants the customer to confirm this payment, usually with 3-D Secure, and a charge made without the customer can't do that. "
		newCard = "A different card the customer saves through a setup or update link becomes the default; "
	)
	howPay := "The customer pays on the hosted invoice page, where their bank may ask them to confirm. "
	message := "The customer's bank needs them to confirm this payment; email them the payment link to pay and confirm it."
	actions := []domain.AttentionActionItem{
		{Code: domain.AttentionActionEmailPaymentLink, Label: "Email payment link"},
	}
	switch {
	case atc.HostedPayOff:
		howPay = "The customer confirms on the hosted invoice page, but this server has no HOSTED_INVOICE_BASE_URL, so that page offers no Pay button and the payment email has no link. Set it to the page's address and restart, then email them the payment link. "
		message = "The customer's bank needs them to confirm this payment on the hosted invoice page, which this server can't offer until HOSTED_INVOICE_BASE_URL is set."
		actions = nil
	case atc.InvoiceEmailOff && inv.PublicToken != "":
		message = "The customer's bank needs them to confirm this payment; send them the payment link to pay and confirm it.\n" +
			"This server can't send email, so copy the link and send it yourself."
		actions = []domain.AttentionActionItem{
			{Code: domain.AttentionActionCopyPaymentLink, Label: "Copy payment link"},
		}
	}
	detail := why + howPay + "No automatic retry is scheduled. " +
		newCard + "Collect payment charges it."
	return &domain.Attention{
		Severity:         domain.AttentionSeverityWarning,
		Reason:           domain.AttentionReasonPaymentFailed,
		Code:             "payment.authentication_required",
		Message:          message,
		Detail:           detail,
		Actions:          actions,
		ProviderResponse: inv.LastPaymentError,
		Since:            &since,
	}
}

// classifyPaymentUnconfirmed is the notice while the result of a charge is not
// known. It offers no action, because the reconciler (payment.Reconciler) asks
// Stripe at each billing run and settles it. The detail names the one cause
// the operator can fix here, a Stripe connection that does not work. The other
// causes are in docs/ops/runbook/unclear-charge.md.
func classifyPaymentUnconfirmed(inv domain.Invoice) *domain.Attention {
	since := inv.UpdatedAt
	return &domain.Attention{
		Severity: domain.AttentionSeverityInfo,
		Reason:   domain.AttentionReasonPaymentUnconfirmed,
		Code:     "payment.unconfirmed",
		Message:  "Stripe hasn't confirmed this charge yet; Hardcount asks Stripe again at each billing run, and records the payment or ends the attempt.",
		Detail:   "If it stays here for hours, check the Stripe connection in Settings, under Payments.",
		Since:    &since,
	}
}

// classifyPaymentPageOpen is the notice while the customer is paying on the
// payment page, or has just paid and it is not recorded yet. It offers no
// action, because Hardcount refuses to charge until the page closes (ADR-068).
// The reason is payment_processing, since the list of reasons is a public
// contract; Code says which case it is.
func classifyPaymentPageOpen() *domain.Attention {
	return &domain.Attention{
		Severity: domain.AttentionSeverityInfo,
		Reason:   domain.AttentionReasonPaymentProcessing,
		Code:     "payment.page_open",
		Message:  "The customer has the payment page open or just paid on it, so Hardcount holds charges until that finishes, usually within an hour.",
	}
}

// classifyChargeHeld is the notice while a retry holds a failed invoice: the
// charge is under way, or was interrupted and its hold has not ended
// (ADR-127). It offers no action, because Retry, void and offline payment are
// refused until then.
func classifyChargeHeld() *domain.Attention {
	return &domain.Attention{
		Severity: domain.AttentionSeverityInfo,
		Reason:   domain.AttentionReasonPaymentProcessing,
		Code:     "payment.charge_held",
		Message:  "A charge on this invoice is being confirmed with Stripe, so it can't be retried, voided or paid another way until that finishes.",
		Detail:   "Most charges finish within seconds. A charge that was interrupted holds the invoice for at most 5 minutes.",
	}
}

// classifyPaidFromCredit is the notice on a usage invoice that credit does not
// cover yet. It offers no action, because nothing is wrong: each billing run
// applies the customer's credit, so their next purchase pays it. Nothing but
// credit pays it. Money the customer sends is recorded on a top-up, whose
// credit then pays it.
func classifyPaidFromCredit(inv domain.Invoice) *domain.Attention {
	since := inv.UpdatedAt
	return &domain.Attention{
		Severity: domain.AttentionSeverityInfo,
		Reason:   domain.AttentionReasonPaidFromCredit,
		Code:     "payment." + domain.PaidFromCreditCode,
		Message:  "The customer's credit does not cover this invoice yet: the amount due is taken from their next credit purchase.",
		Detail: "No card is charged for a usage invoice. Each billing run applies the customer's credit to it, and it is marked paid once credit covers it. " +
			"Until then, the amount due counts against their credit. If they sent money for it, sell them a top-up whose credit is the amount due, priced so its total with tax is what they sent, and record the payment there: its credit pays this invoice.",
		Since: &since,
		DueBy: inv.DueAt,
	}
}

// classifyPaymentScheduled is the notice on an invoice queued for the
// automatic charge, with a card on file. The charge runs with the billing run,
// hourly by default, and Charge now runs it at once.
//
// Charge now is not offered without a Stripe key, or with one that Stripe
// refused, because it would charge nothing either. The notice sends the
// operator to Settings → Payments instead. Without a key, each billing run
// charges nothing, and the customer is emailed the invoice once. With a
// refused key, each run tries the charge again, and the first one Stripe takes
// collects the invoice.
func classifyPaymentScheduled(inv domain.Invoice, atc attentionContext) *domain.Attention {
	since := inv.UpdatedAt
	att := &domain.Attention{
		Severity: domain.AttentionSeverityInfo,
		Reason:   domain.AttentionReasonPaymentScheduled,
		Code:     "payment.scheduled",
		Message:  "The card on file is charged automatically, usually within an hour; use Charge now to collect it right away.",
		Detail:   "Automatic charges run on a schedule, hourly by default.",
		Actions: []domain.AttentionActionItem{
			{Code: domain.AttentionActionChargeNow, Label: "Charge now"},
		},
		Since: &since,
		DueBy: inv.DueAt,
	}
	switch {
	case atc.StripeKeyRefused:
		att.Severity = domain.AttentionSeverityWarning
		att.Code = "payment.stripe_key_refused"
		att.Message = "Stripe refused this mode's API key, so the card on file can't be charged now; each billing run tries again and charges it once Stripe takes the key."
		att.Detail = "Update the key under Settings → Payments. When the customer pays another way, record the payment on this invoice."
		att.Actions = []domain.AttentionActionItem{{Code: domain.AttentionActionConnectStripe, Label: "Update Stripe key"}}
	case !atc.StripeConnected:
		att.Severity = domain.AttentionSeverityWarning
		att.Code = "payment.stripe_not_connected"
		att.Message = "Stripe isn't connected in this mode, so the card on file can't be charged."
		att.Detail = "To collect by card, connect Stripe under Settings. " +
			"When the customer pays another way, record the payment on this invoice. Hardcount emails the customer the invoice once, if it can; the invoice's activity shows whether it was sent."
		att.Actions = []domain.AttentionActionItem{{Code: domain.AttentionActionConnectStripe, Label: "Connect Stripe"}}
	}
	return att
}

// classifyTopupOfferExpired is the notice on a top-up that nobody paid within
// its pay window. It offers no action: the only thing left to do is to
// withdraw it, which is in the invoice's menu.
func classifyTopupOfferExpired(inv domain.Invoice) *domain.Attention {
	since := inv.CreatedAt.Add(domain.TopupPayWindow)
	return &domain.Attention{
		Severity: domain.AttentionSeverityInfo,
		Reason:   domain.AttentionReasonTopupAwaitingPayment,
		Code:     "topup.offer_expired",
		Message:  "This offer has expired, so withdraw the top-up and create another.",
		Detail:   fmt.Sprintf("A top-up can be paid for %d days after it was made. After that its payment page takes no payment, its link is not emailed, and no payment can be recorded on it.", int(domain.TopupPayWindow.Hours()/24)),
		Since:    &since,
	}
}

// classifyTopupAwaitingPayment is the notice on a top-up that nobody has paid.
// It offers what can work here. To pay by card, the top-up needs the address
// of the hosted page, a readable PublicToken for the link, and Stripe, checked
// in the order of topupSendRefusal. Emailing the link also needs SMTP.
//
// Record a payment is always offered. The states that refuse it have their own
// notices, which come first.
func classifyTopupAwaitingPayment(inv domain.Invoice, atc attentionContext) *domain.Attention {
	since := inv.CreatedAt
	att := &domain.Attention{
		Severity: domain.AttentionSeverityInfo,
		Reason:   domain.AttentionReasonTopupAwaitingPayment,
		Since:    &since,
	}
	record := domain.AttentionActionItem{Code: domain.AttentionActionRecordPayment, Label: "Record a payment"}
	switch {
	case atc.HostedPayOff || inv.PublicToken == "":
		att.Code = "topup.payment_page_off"
		att.Message = "This top-up's payment link can't be built, so the customer can't pay it online."
		att.Detail = "Record a payment you received. To send the payment link, set HOSTED_INVOICE_BASE_URL to your hosted invoice page's address and restart. If it is set, withdraw the top-up and create another."
	case atc.StripeKeyRefused || !atc.StripeConnected:
		att.Code = "topup.stripe_not_connected"
		att.Message = "Stripe isn't connected in this mode, or refused its key, so the payment page can't take a card."
		att.Detail = "Record a payment you received. To take a card, check the Stripe key under Settings → Payments, then send the payment link."
	default:
		att.Code = "topup.awaiting_payment"
		att.Message = "Nothing is charged until the customer pays: send them the payment link, or record a payment you received."
		att.Detail = "The customer pays by card on the payment page, and the credit is added when the payment goes through."
		att.Actions = []domain.AttentionActionItem{{Code: domain.AttentionActionCopyPaymentLink, Label: "Copy payment link"}}
		if atc.InvoiceEmailOff {
			att.Message += "\nThis server can't send email, so copy the link and send it yourself."
		} else {
			att.Actions = append(att.Actions, domain.AttentionActionItem{Code: domain.AttentionActionEmailPaymentLink, Label: "Email payment link"})
		}
	}
	att.Actions = append(att.Actions, record)
	return att
}

// classifyNoPaymentMethod is the notice on an unpaid invoice whose customer
// has no card. The charge is queued, but it cannot run until somebody adds
// one.
//
// The first line says what happens to this invoice, and the second what
// happens with its email, which the customer gets once. It is a Warning and
// not Critical, because an invoice paid without a saved card is normal.
func classifyNoPaymentMethod(inv domain.Invoice, atc attentionContext) *domain.Attention {
	since := inv.UpdatedAt
	var emailLine string
	switch {
	case !atc.CustomerHasEmail:
		// This is also the case when the customer could not be read. So state
		// the rule, and nothing about this customer.
		emailLine = "The invoice is emailed only to customers with an email address; add one on the customer page."
	case atc.InvoiceEmailOff:
		emailLine = "This server can't send email, so the invoice was not emailed to the customer."
	default:
		emailLine = "The invoice is emailed to the customer once."
	}
	actions := []domain.AttentionActionItem{{Code: domain.AttentionActionAddPaymentMethod, Label: "Open customer page"}}

	var lead, detail string
	switch {
	case atc.StripeKeyRefused:
		lead = "Stripe refused this mode's API key, so no card can be added online."
		detail = "To collect by card, update the key under Settings → Payments. " +
			"When the customer pays another way, record the payment on this invoice. The invoice's activity shows whether the email was sent."
	case atc.StripeConnected:
		// The billing run charges the invoice once there is a card.
		lead = "This invoice is charged automatically once the customer adds a card."
		// Only the customer can enter a card, on Stripe's page. The customer
		// page sends them the link.
		detail = "The invoice's activity shows whether the email was sent. The customer page sends the customer a link to add a card."
		if atc.HostedPayOff {
			detail = "The invoice's activity shows whether the email was sent. To send the customer a link to add a card from the customer page, set HOSTED_INVOICE_BASE_URL to the address of your customer pages."
		}
	default:
		lead = "Stripe isn't connected in this mode, so no card can be added online."
		detail = "To collect by card, connect Stripe under Settings. " +
			"When the customer pays another way, record the payment on this invoice. The invoice's activity shows whether the email was sent."
	}

	return &domain.Attention{
		Severity: domain.AttentionSeverityWarning,
		Reason:   domain.AttentionReasonNoPaymentMethod,
		Code:     "payment.no_payment_method",
		Message:  lead + "\n" + emailLine,
		Detail:   detail,
		Actions:  actions,
		Since:    &since,
		DueBy:    inv.DueAt,
	}
}

// classifyPaymentAnomaly is the notice for a payment that does not fit the
// invoice: a second one, a wrong amount, or one on a voided invoice (ADR-068).
// It is Critical, and the operator puts it right in Stripe. The message says
// in plain words what was found. The PaymentIntent IDs are in Detail, for
// support and for searching in Stripe.
func classifyPaymentAnomaly(inv domain.Invoice) *domain.Attention {
	paymentIntentID := inv.PaymentAnomalyPaymentIntentID
	var msg, detail string
	switch inv.PaymentAnomalyKind {
	case domain.EventPaymentDuplicateCharge:
		msg = "A second payment succeeded after this invoice was already paid, so refund the extra charge in Stripe."
		detail = "Extra payment: " + paymentIntentID + "."
		if inv.StripePaymentIntentID != "" {
			detail += " Original payment: " + inv.StripePaymentIntentID + "."
		} else if inv.PaidOutOfBand {
			detail += " Original payment: recorded as paid outside Hardcount."
		}
		detail += " The extra charge exists only in Stripe; Hardcount records one payment."
	case domain.EventPaymentAmountMismatch:
		// Show both as money, not in cents, so the operator can compare them.
		msg = fmt.Sprintf("Stripe captured %s but this invoice recorded %s as paid, so reconcile the difference.",
			domain.FormatMoneyMinor(inv.PaymentAnomalyCapturedCents, inv.Currency), domain.FormatMoneyMinor(inv.AmountPaidCents, inv.Currency))
		detail = "Payment: " + paymentIntentID + "."
	case domain.EventPaymentReceivedOnVoidedInvoice:
		msg = "A payment succeeded on this voided invoice, so the customer paid money they don't owe; refund it in Stripe."
		detail = "Payment: " + paymentIntentID + "."
	case domain.EventPaymentCurrencyMismatch:
		msg = "A payment was charged in a different currency than this invoice, so review it in Stripe and refund or correct it."
		detail = "Payment: " + paymentIntentID + ". The amounts were not converted."
	default:
		msg = "Hardcount found a payment on this invoice that doesn't match its records, so review it in Stripe."
		detail = "Kind: " + inv.PaymentAnomalyKind + ". Payment: " + paymentIntentID + "."
	}
	att := &domain.Attention{
		Reason:   domain.AttentionReasonPaymentAnomaly,
		Severity: domain.AttentionSeverityCritical,
		Code:     inv.PaymentAnomalyKind,
		Message:  msg,
		Detail:   detail,
	}
	// The operator fixes this in Stripe, so the action opens the payment
	// there. It needs the ID.
	if paymentIntentID != "" {
		att.Actions = []domain.AttentionActionItem{{Code: domain.AttentionActionReconcilePayment, Label: "Open in Stripe"}}
	}
	return att
}

// classifyDisputeLost is the notice for a payment that the bank took back in a
// lost dispute. On an ordinary invoice Hardcount only records the loss. The
// invoice still reads paid, and its figures say more was collected than was.
// So it is Critical, with no action: the operator corrects their own books.
// The dispute's ID is in Detail, for searching in Stripe. A top-up's own
// payment has a different notice (classifyTopupDisputeLost).
func classifyDisputeLost(inv domain.Invoice, d domain.InvoiceDispute, atc attentionContext) *domain.Attention {
	since := inv.UpdatedAt
	if d.ClosedAt != nil {
		since = *d.ClosedAt
	}
	detail := "Stripe dispute " + d.StripeDisputeID + " closed as lost"
	if d.Reason != "" {
		detail += "; the customer's reason was " + d.Reason
	}
	detail += "."
	if d.OnTopupPayment(inv) {
		return classifyTopupDisputeLost(inv, d, atc, detail, since)
	}
	return &domain.Attention{
		Severity: domain.AttentionSeverityCritical,
		Reason:   domain.AttentionReasonDisputeLost,
		Code:     "payment.dispute_lost",
		Message: "The customer's bank took back " + domain.FormatMoneyMinor(d.AmountCents, d.Currency) +
			" after a lost dispute, so record the loss in your own books.",
		Detail: detail + " Hardcount leaves the invoice paid and moves no money.",
		Since:  &since,
	}
}

// lossTaxNotReversed says how much tax of a lost top-up payment stays
// reported, because the loss's credit note (lossID) reverses none. Tax that an
// earlier note reversed is left out. It is empty when no tax is left.
func lossTaxNotReversed(inv domain.Invoice, notes []domain.CreditNote, lossID string) string {
	left := inv.TaxAmountCents
	for _, n := range notes {
		if n.ID != lossID {
			left -= n.TaxAmountCents
		}
	}
	if left <= 0 {
		return ""
	}
	name := inv.TaxName
	if name == "" {
		name = "tax"
	}
	return " The note has no tax, so the " + domain.FormatMoneyMinor(left, inv.Currency) + " " + name + " on that payment was not reversed."
}

// classifyTopupDisputeLost is the notice for a lost dispute on a top-up's own
// payment. Hardcount records that loss as a credit note, which takes back the
// unused credit (domain.InvoiceDispute.LossTakesCredit). It is then a Warning,
// with the figures of that note.
//
// It is Critical when no note records the loss although the payment has money
// left to return now (LeftToReturnCents). The loss was saved without a note
// because the payment had been returned in full, and then a refund failed, or
// because a release up to v0.15.0 saved it. The operator then removes the
// credit by hand.
//
// When the bank returned more than was left, the customer has some money
// twice, and the notice says how much. A dispute in another currency gets no
// note, and the notice says why.
func classifyTopupDisputeLost(inv domain.Invoice, d domain.InvoiceDispute, atc attentionContext, detail string, since time.Time) *domain.Attention {
	money := func(cents int64) string { return domain.FormatMoneyMinor(cents, inv.Currency) }
	took := "The customer's bank took back " + domain.FormatMoneyMinor(d.AmountCents, d.Currency) + " after a lost dispute"
	twice := func(cents int64) string {
		if cents <= 0 {
			return ""
		}
		return "\nThe customer was paid " + money(cents) + " twice, by an earlier refund and the bank: bill them again or record the loss in your own books."
	}
	att := &domain.Attention{
		Severity: domain.AttentionSeverityWarning,
		Reason:   domain.AttentionReasonDisputeLost,
		Code:     "payment.dispute_lost",
		Since:    &since,
	}
	switch {
	case !d.LossTakesCredit(inv):
		att.Message = took + ".\nHardcount removed no credit, because the dispute is in " + strings.ToUpper(d.Currency) +
			" and the top-up in " + strings.ToUpper(inv.Currency) + "."
		att.Detail = detail + " " + revokeAnotherCurrency
	case d.CreditNoteID != "":
		var loss *domain.CreditNote
		for i := range atc.TopupNotes {
			if atc.TopupNotes[i].ID == d.CreditNoteID {
				loss = &atc.TopupNotes[i]
			}
		}
		if loss == nil {
			att.Message = took + ".\nHardcount recorded it with a credit note that removes the credit it paid for."
			att.Detail = detail + " " + lateDisputeWin
			break
		}
		taken := "Hardcount removed " + money(loss.RevokedCreditCents) + " of the credit it paid for."
		if loss.RevokedCreditCents == 0 {
			taken = "Hardcount removed no credit, because none of it was left unused."
		}
		att.Message = took + ".\n" + taken + twice(d.AmountCents-loss.TotalCents)
		att.Detail = detail + " Credit note " + loss.CreditNoteNumber + " records " + money(loss.TotalCents) +
			" as returned by the customer's bank." + lossTaxNotReversed(inv, atc.TopupNotes, loss.ID) + " " + lateDisputeWin
	case atc.LeftToReturnCents != nil && *atc.LeftToReturnCents <= 0:
		att.Message = took + ".\nThe payment had nothing left to record." + twice(d.AmountCents)
		att.Detail = detail + " The payment's credit notes and refunds already returned all of it, so Hardcount wrote no note for the loss."
	default:
		att.Severity = domain.AttentionSeverityCritical
		att.Message = took + ", and no credit note records this loss.\nThe customer may still be able to spend the credit it paid for."
		if atc.LeftToReturnCents != nil {
			att.Message += twice(d.AmountCents - *atc.LeftToReturnCents)
		}
		att.Detail = detail + " Remove the unused credit by hand (POST /v1/credits/adjust), as the Card disputes runbook says, and record the loss in your own books."
	}
	return att
}

// revokeAnotherCurrency tells the operator how to remove a top-up's credit
// when its payment is disputed in another currency. Hardcount takes back no
// credit then. The notices for a lost and for an open dispute both use it.
const revokeAnotherCurrency = "To remove the credit this payment bought, refund its unused credit (POST /v1/invoices/{id}/unused-credit/refund) with paid_out_of_band true, since the bank returned the money."

// lateDisputeWin tells the operator what to do if Stripe later records a lost
// dispute as won. The money comes back, but the loss's credit note stands. The
// lost notice says it in advance, because a won dispute has no notice.
const lateDisputeWin = "If Stripe later records the dispute as won, the credit note stands: sell the credit again as a top-up and record its payment as paid outside Hardcount."

// classifyOpenChargeback is the notice for an open dispute on a top-up's own
// payment, an appeal included. Stripe has taken the money, but the customer
// can still use the credit it bought, so this is Critical. It says what Stripe
// took, when to respond by, how much credit is unused and how to stop its use.
// It goes when the dispute closes.
func classifyOpenChargeback(inv domain.Invoice, d domain.InvoiceDispute, atc attentionContext) *domain.Attention {
	msg := "The customer's bank is disputing this top-up's payment, and Stripe took " + domain.FormatMoneyMinor(d.AmountCents, d.Currency) + "."
	if d.EvidenceDueBy != nil {
		msg += "\nRespond in Stripe by " + d.EvidenceDueBy.In(atc.Location).Format("Jan 2, 2006 15:04 MST") + "."
	}
	switch u := atc.UnusedCreditCents; {
	case u != nil && *u > 0:
		msg += "\nThe customer can still spend " + domain.FormatMoneyMinor(*u, inv.Currency) + " of the credit it bought."
	case u != nil:
		msg += "\nThe customer has already used all the credit it bought."
	}
	ifWon := "If the bank wins, Hardcount removes the unused credit the disputed amount paid for."
	if !d.LossTakesCredit(inv) {
		ifWon = "If the bank wins, Hardcount removes no credit, because the dispute is in " + strings.ToUpper(d.Currency) +
			" and the top-up in " + strings.ToUpper(inv.Currency) + ". " + revokeAnotherCurrency
	}
	opened := d.OpenedAt
	return &domain.Attention{
		Severity: domain.AttentionSeverityCritical,
		Reason:   domain.AttentionReasonDisputeOpen,
		Code:     "payment.dispute_open",
		Message:  msg,
		Detail: "Stripe dispute " + d.StripeDisputeID + " on payment " + d.StripePaymentIntentID + ". Answer it in Stripe. " +
			"While it is open, pause the customer's key at your gateway to stop the spending. " + ifWon,
		Since: &opened,
		DueBy: d.EvidenceDueBy,
	}
}

// classifyRefundedInStripe is the notice for a refund made in Stripe that
// Hardcount flagged instead of recording (ADR-134). It is a Warning: the money
// has moved, but the invoice's documents and Stripe Tax do not show it until
// the operator acts. On a paid top-up it is Critical, because the customer
// still has the credit.
//
// When the refund can be recorded, the notice has an action that does so.
// Detail names the requests that record and dismiss it. With more than one
// flagged, the message gives the number, and the reason of r.
func classifyRefundedInStripe(inv domain.Invoice, r domain.InvoiceStripeRefund, flagged int) *domain.Attention {
	since := r.RefundCreatedAt
	amount := domain.FormatMoneyMinor(r.AmountCents, r.Currency)
	why := ""
	record := "Record it with a credit note linked to the refund, or dismiss it if you handled it outside Hardcount."
	switch r.ReviewReason {
	case domain.StripeRefundReviewInvoiceNotPaid:
		why = "the invoice was not paid in Hardcount when Stripe reported the refund"
		record = "Check the invoice's payments in Stripe, then record the refund with a credit note once the invoice is paid, or dismiss it if you handled it outside Hardcount."
	case domain.StripeRefundReviewCurrencyMismatch:
		why = "the refund is in " + r.Currency + " and the invoice in " + inv.Currency
		record = "Record it in your own books and dismiss it here."
	case domain.StripeRefundReviewCreditNoteNotWritten:
		why = "Hardcount could not read the customer's credit when the refund arrived, so its credit note is not written yet"
		record = "Record it with a credit note linked to the refund: on a top-up that removes the credit the refund paid for."
	case domain.StripeRefundReviewSeenLate:
		why = "Hardcount first heard of it more than a day after it was made, so it may already be recorded"
		record = "If no credit note records it yet, record it with a credit note linked to the refund; otherwise dismiss it."
	case domain.StripeRefundReviewCreditNoteRefundFailed:
		why = "a credit note on this invoice has a card refund that failed, which this refund may replace"
		// A refund that replaces only part of the failed one must be
		// dismissed, not recorded. With a note of its own, Retry refund or
		// "returned another way" on the failed note would pay that part twice.
		record = "If it replaces all of that refund, attach it to that credit note. If it replaces part of it, dismiss it, pay the customer the rest outside Stripe, then mark that credit note's refund as returned another way. If it is a separate refund, record it with a credit note linked to the refund. Until one of these is done, Retry refund on that credit note is refused."
	case domain.StripeRefundReviewExceedsCreditable:
		why = "it is more than the invoice had left to credit after its credit notes and the other refunds made in Stripe that no credit note holds"
		record = "Check what those gave back. If this refund was not meant as well, take it back from the customer; then dismiss it here."
	default:
		why = "Hardcount could not match it to the invoice"
	}
	detail := "Stripe refund " + r.StripeRefundID + " on payment " + r.StripePaymentIntentID + ". "
	const recordIt = "POST /v1/credit-notes with invoice_id and stripe_refund_id; Hardcount calls nothing at Stripe for it. "
	dismissIt := "To dismiss it: POST /v1/invoices/" + inv.ID + "/stripe-refunds/" + r.StripeRefundID + "/dismiss with a note."
	switch r.ReviewReason {
	case domain.StripeRefundReviewCreditNoteNotWritten:
		// The notice's action records it.
		detail += "Record it as a credit note to remove the credit this refund paid for."
	case domain.StripeRefundReviewCurrencyMismatch:
		// A credit note is in the invoice's currency, so it cannot be recorded.
		detail += dismissIt
	case domain.StripeRefundReviewExceedsCreditable:
		// Recording it is refused until the invoice has that much left to
		// return.
		detail += "Recording it is refused while it is more than what is left. If an earlier refund made in Stripe has failed since, record it: " + recordIt + dismissIt
	default:
		detail += "To record it: " + recordIt + dismissIt
	}
	// Offer to record only what the server would accept. The action names the
	// refund, so the dashboard need not read it again.
	var actions []domain.AttentionActionItem
	switch r.ReviewReason {
	case domain.StripeRefundReviewSeenLate, domain.StripeRefundReviewCreditNoteRefundFailed, domain.StripeRefundReviewCreditNoteNotWritten:
		actions = []domain.AttentionActionItem{{Code: domain.AttentionActionRecordStripeRefund, TargetID: r.StripeRefundID}}
	case domain.StripeRefundReviewInvoiceNotPaid:
		if inv.PaidAndSucceeded() {
			actions = []domain.AttentionActionItem{{Code: domain.AttentionActionRecordStripeRefund, TargetID: r.StripeRefundID}}
		}
	}
	if r.ReviewReason == domain.StripeRefundReviewCreditNoteRefundFailed {
		detail += " To attach it to the credit note whose refund failed: POST /v1/credit-notes/{id}/attach-stripe-refund with stripe_refund_id; the amounts must match."
	}
	severity := domain.AttentionSeverityWarning
	if inv.IsPaidTopup() {
		severity = domain.AttentionSeverityCritical
	}
	opening := "A refund of " + amount + " was made in Stripe and not recorded here: "
	if flagged > 1 {
		opening = fmt.Sprintf("%d refunds made in Stripe are not recorded here. The one of %s was flagged because ", flagged, amount)
	}
	return &domain.Attention{
		Severity: severity,
		Reason:   domain.AttentionReasonRefundedInStripe,
		Code:     "payment.refunded_in_stripe." + string(r.ReviewReason),
		Message:  opening + why + ". " + record,
		Detail:   detail,
		Actions:  actions,
		Since:    &since,
	}
}

// withRefundedInStripe adds a flagged refund made in Stripe to the notice of a
// payment anomaly. The two often come together, because the refund of a wrong
// payment does not fit the invoice. The anomaly keeps its reason, code and
// button. The message and Detail put the refund first.
func withRefundedInStripe(att *domain.Attention, inv domain.Invoice, r domain.InvoiceStripeRefund, flagged int) *domain.Attention {
	if att == nil {
		return nil
	}
	refund := classifyRefundedInStripe(inv, r, flagged)
	att.Message = refund.Message + " Hardcount also flagged a payment on this invoice: check both in Stripe."
	att.Detail = joinDetail(refund.Detail, "Hardcount also flagged a payment on this invoice. "+att.Detail)
	return att
}

// withLostDispute changes the notice of a payment anomaly when the invoice
// also lost a dispute. The anomaly's own advice is to refund a payment. But
// the bank may have given one back already: refund the extra charge after the
// bank returned the first, and the customer has both. (Stripe itself refuses
// to refund the disputed payment.)
//
// So the message no longer asks for a refund, and Detail starts with the
// dispute and its payment, to show which one the bank took back. The anomaly
// keeps its reason, code and button.
func withLostDispute(att *domain.Attention, d domain.InvoiceDispute) *domain.Attention {
	if att == nil {
		return nil
	}
	att.Message = "The customer's bank took back " + domain.FormatMoneyMinor(d.AmountCents, d.Currency) +
		" after a lost dispute, so check what Stripe still holds before you refund anything."
	att.Detail = joinDetail(
		"Stripe dispute "+d.StripeDisputeID+" on payment "+d.StripePaymentIntentID+
			" closed as lost: the customer already has that money back, and Stripe refuses a refund of it. "+
			"A refund of another payment on this invoice can return the same money twice.",
		"Hardcount also flagged a payment on this invoice. "+att.Detail)
	return att
}

// joinDetail joins two paragraphs of Detail with a blank line.
func joinDetail(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "\n\n" + b
}
