package invoice

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Collect payment: the operator's charge of an invoice.

func (h *Handler) collectPayment(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	inv, err := h.svc.Get(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, collectUnavailable(err), "invoice")
		return
	}

	// Collect takes only an invoice open for payment (collectRefusal): a
	// finalized invoice, or an unpaid top-up, which stays a draft until it is
	// paid. A written-off invoice is not charged here (ADR-113): its debt comes
	// back through a new invoice, or is settled by recording an
	// offline payment or a payment Stripe reports.
	//
	// A team's own code may call this route for a top-up; its Idempotency-Key
	// replays the first answer, so a retry never charges twice.
	if err := collectRefusal(inv); err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	if inv.AmountDueCents <= 0 {
		// Unpaid with nothing due: credit covered the invoice, and its
		// settle failed (a lost deadlock included, ADR-136) or has not run
		// yet. Settle it now. No card is needed, so this comes before the
		// charge claim and takes none: the settle reads no hold.
		h.collectFromCredit(w, r, tenantID, id, domain.ChargeHold{}, "nothing_due")
		return
	}

	// Take the charge hold the auto-charge sweep also takes, so the two never
	// charge this invoice at once; the stamp's compare-and-set on the counter
	// is a second guard against a double charge. The claim checks again, on
	// the row as it is now, that the invoice can still be charged: the read
	// above may be stale.
	hold, err := h.svc.ClaimManualCollect(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, collectUnavailable(err), "invoice")
		return
	}
	if !hold.Held() {
		h.refusedClaim(w, r, tenantID, id)
		return
	}

	// Credit pays a usage invoice only (ADR-088's 2026-12-09 amendment): an
	// invoice the operator makes, and a top-up, are paid in money, so they go
	// on to the card. The kind never changes after the invoice is created, so
	// the row read above decides it.
	if inv.PaidFromCreditOnly() {
		h.collectFromCredit(w, r, tenantID, id, hold, "credit")
		return
	}
	// Read the invoice again under the hold: the charger charges the invoice it
	// is given, and counts on this read for the amount due and the attempt
	// counter as they are now. No writer changes an operator's finalized
	// invoice between the first read and the claim today; this read keeps a
	// later one from charging a stale amount.
	if inv, err = h.svc.Get(r.Context(), tenantID, id); err != nil {
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		respond.FromError(w, r, collectUnavailable(err), "invoice")
		return
	}

	ps, err := h.paymentSetups.GetPaymentSetup(r.Context(), tenantID, inv.CustomerID)
	if err != nil {
		// A failed read answers 503. Only a read that finds no card may
		// answer no_payment_method.
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		respond.FromError(w, r, collectUnavailable(err), "customer")
		return
	}
	if ps.SetupStatus != domain.PaymentSetupReady || ps.StripeCustomerID == "" {
		// Nothing was sent to Stripe: free the hold so the sweep isn't
		// locked out until it ends.
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		// With no Stripe key, a card can't be added either, so the answer
		// names the blocker to fix first.
		connected, err := h.stripeKeyStored(r.Context(), tenantID)
		if err != nil {
			respond.FromError(w, r, collectUnavailable(err), "invoice")
			return
		}
		if !connected {
			respond.FromError(w, r, errs.StripeNotConnected(), "invoice")
			return
		}
		respond.ConflictCoded(w, r, "", "no_payment_method", "Customer has no payment method set up.")
		return
	}

	// A card the bank refused for good on this invoice (lost, stolen and the
	// rest of domain.IsHardDecline, #966) is not charged again: the charge
	// cannot succeed, and the card networks charge merchants for retrying it.
	// Provably pre-Stripe, so the hold is released. A read error refuses too:
	// "no refusal" is not known.
	refusedCode, err := h.svc.CardRefusedForGood(r.Context(), tenantID, id, ps.StripePaymentMethodID)
	if err != nil {
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		respond.FromError(w, r, collectUnavailable(err), "invoice")
		return
	}
	if refusedCode != "" {
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		respond.ConflictCoded(w, r, "", "card_refused",
			"the customer's bank refused this card for good (Stripe's decline code is "+refusedCode+"), so Hardcount won't charge it again. Send the customer a setup link to add a different card, or they can pay on the hosted invoice page")
		return
	}

	// On the request's instant, as finalize's collect.
	charged, err := h.charger.ChargeInvoiceNow(r.Context(), tenantID, inv, hold, ps.StripeCustomerID, ps.StripePaymentMethodID)
	if err != nil {
		// A charge that stopped before it asked Stripe to take money answers
		// 503 collect_unavailable: no card can have been charged, and the
		// client may send the same request again. Every other error keeps the
		// answer respond.FromError gives it, such as 402 for a card error and
		// 502 for any other Stripe error (ADR-026).
		if errors.Is(err, domain.ErrChargeNotConfirmed) {
			err = collectUnavailable(err)
		}
		respond.FromError(w, r, err, "payment")
		return
	}

	// Explicit audit row for the money-movement action — "Collected payment on
	// INV-NNN", the row an auditor looks for when money left the customer's card
	// outside a billing run. Written for a payment Stripe has not finished too: it is
	// the audit log's only row for this charge (a later settle writes no
	// operator row). payment_status says which outcome the click had. A
	// declined Collect returns above and writes no row here; its charge
	// attempt records the actor.
	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionCollect, "invoice", charged.ID, charged.InvoiceNumber, map[string]any{
		"invoice_number": charged.InvoiceNumber,
		"amount_cents":   inv.AmountDueCents,
		"currency":       inv.Currency,
		"payment_status": string(charged.PaymentStatus),
	})

	respond.JSON(w, http.StatusOK, charged)
}

// collectRefusal returns the 409 that says why Collect refuses inv. It is nil
// when inv is open, unpaid, and has no charge whose outcome is unknown.
func collectRefusal(inv domain.Invoice) error {
	switch {
	case inv.Status == domain.InvoicePaid || inv.PaymentStatus == domain.PaymentSucceeded:
		return errAlreadyPaid
	case !inv.OpenForPayment():
		return errNotPayable
	case inv.PaymentStatus == domain.PaymentUnknown:
		// Refuse, because the charge may have succeeded and a second one
		// could charge twice.
		return paymentInFlightRefusal(inv)
	}
	return nil
}

// errAlreadyPaid and errNotPayable are Collect's 409s for a paid invoice and
// for one no payment may be taken for. The zero-due settle answers them too.
var (
	errAlreadyPaid = errs.InvalidState("invoice is already paid").WithCode(domain.InvoiceAlreadyPaidCode)
	errNotPayable  = errs.InvalidState("can only collect payment on a finalized invoice or an unpaid top-up — for a written-off debt, record an offline payment or create a new invoice").WithCode("not_payable")
)

// paymentInFlightRefusal is the 409 for a payment whose result is not known
// yet, with the code and the message that send and resend answer too
// (PaymentBlocksAction).
func paymentInFlightRefusal(inv domain.Invoice) error {
	b := domain.PaymentBlocksAction(inv, domain.ActionCollectPayment)
	return errs.InvalidState(b.Message).WithCode(b.Code)
}

// errNoAmountDue is Collect's 409 when its charge claim was refused because
// credit covered the invoice after Collect read it. Collect sent again marks
// it paid.
var errNoAmountDue = errs.InvalidState("invoice has no amount due").WithCode("no_amount_due")

// refusedClaim answers Collect after ClaimManualCollect gave it no
// hold. It reads the hold and the invoice again to say why:
//
//   - a charge hold is live: 409 payment_in_flight (ADR-127);
//   - collectRefusal refuses the invoice as it now reads: that 409;
//   - a top-up past its pay window, which the claim refuses on its age, with
//     no hosted payment under way: 409 topup_too_old (TopupPayRefusal);
//   - nothing is due now: 409 no_amount_due;
//   - none of these, so a payment is under way, on the payment page for
//     example: 409 payment_in_progress.
//
// A failed read answers 503 collect_unavailable: the reason is not known, and
// nothing was done.
func (h *Handler) refusedClaim(w http.ResponseWriter, r *http.Request, tenantID, id string) {
	held, err := h.chargeHeld(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	if held {
		respond.ConflictCoded(w, r, "", "payment_in_flight", domain.ChargeHoldRefusalMessage)
		return
	}
	current, err := h.svc.Get(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, collectUnavailable(err), "invoice")
		return
	}
	if err := collectRefusal(current); err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	// A top-up past its pay window says so, unless the customer may be paying
	// it on its page: that payment started before the window closed, and is
	// answered as in progress below.
	if err := h.svc.TopupPayRefusal(r.Context(), current); err != nil {
		live, liveErr := h.svc.PaymentPageLive(r.Context(), tenantID, id)
		if liveErr != nil {
			respond.FromError(w, r, collectUnavailable(liveErr), "invoice")
			return
		}
		if !live {
			respond.FromError(w, r, err, "invoice")
			return
		}
	}
	if current.AmountDueCents <= 0 {
		respond.FromError(w, r, errNoAmountDue, "invoice")
		return
	}
	respond.ConflictCoded(w, r, "", "payment_in_progress", "a payment for this invoice is already in progress (a charge, or the customer paying on the payment page) or it is no longer chargeable — refresh and retry later")
}

// chargeHeld reports whether a live charge hold is on the invoice. Collect
// calls it only after its claim refused, to choose the code it answers.
func (h *Handler) chargeHeld(ctx context.Context, tenantID, id string) (bool, error) {
	state, err := h.svc.ChargeHoldState(ctx, tenantID, id)
	if err != nil {
		return false, collectUnavailable(err)
	}
	return state != domain.ChargeHoldNone, nil
}

// collectUnavailable makes err a 503 collect_unavailable, so the client sends
// the same Collect again with the same Idempotency-Key. Call it only where no
// card can have been charged.
//
// It returns a not-found and a wrong state unchanged: respond.FromError
// answers them 404 and 409.
func collectUnavailable(err error) error {
	if errors.Is(err, errs.ErrNotFound) || errors.Is(err, errs.ErrInvalidState) {
		return err
	}
	return errs.Unavailable("collect_unavailable", "the payment could not be started, and no card was charged — retry the request", err)
}

// collectFromCredit collects a usage invoice from its customer's credit, or
// settles an invoice with nothing due, through Service.CollectFromCredit.
// hold is Collect's charge hold, or domain.ChargeHold{} (no hold) for an
// invoice with nothing due, which takes no claim. No charge is sent, so a
// hold is released on every path. paidWith goes on the audit row: "credit",
// or "nothing_due" when nothing was left to pay when Collect ran
// (credits_applied_cents shows what covered it).
//
// It answers:
//   - 200, with the audit row, only when this call paid the invoice;
//   - 409 paid_from_credit when the credit does not cover it;
//   - the settle's refusal, a 409 that says why;
//   - 409 concurrent_change when Postgres stopped the credit apply or the
//     settle (ADR-136): the stopped transaction wrote nothing, credit
//     applied before it stays applied, and Collect sent again finishes;
//   - 503 collect_unavailable for any other error: no card was charged.
func (h *Handler) collectFromCredit(w http.ResponseWriter, r *http.Request, tenantID, id string, hold domain.ChargeHold, paidWith string) {
	settled, err := h.svc.CollectFromCredit(r.Context(), tenantID, id, h.svc.clock.Now(r.Context()))
	if hold.Held() {
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
	}
	switch {
	case err != nil:
		respond.FromError(w, r, collectUnavailable(respond.ConcurrentChangeAsConflict(r, err)), "invoice")
	case settled.Status != domain.InvoicePaid:
		// No card is charged for a usage invoice. The credit applied stays
		// applied, and the rest is taken from the customer's next credit
		// purchase.
		respond.ConflictCoded(w, r, "", domain.PaidFromCreditCode,
			"this invoice is paid from the customer's prepaid credit, and no card is charged for it. Their credit does not cover it yet: the rest is taken from their next credit purchase")
	default:
		h.auditNoChargeCollect(r.Context(), tenantID, settled, paidWith)
		respond.JSON(w, http.StatusOK, settled)
	}
}

// auditNoChargeCollect writes the collect row for an invoice Collect settled
// with no card charge. It is the row the card path writes too: the one an
// auditor looks for to see how an invoice was paid outside a billing run.
func (h *Handler) auditNoChargeCollect(ctx context.Context, tenantID string, settled domain.Invoice, paidWith string) {
	_ = h.auditLogger.Log(ctx, tenantID, domain.AuditActionCollect, "invoice", settled.ID, settled.InvoiceNumber, map[string]any{
		"invoice_number":        settled.InvoiceNumber,
		"credits_applied_cents": settled.CreditsAppliedCents,
		"currency":              settled.Currency,
		"paid_with":             paidWith,
	})
}

// stripeKeyStored reports whether a Stripe key is stored for ctx's mode, as the
// collect sweep reads it: a key Stripe refused still counts.
func (h *Handler) stripeKeyStored(ctx context.Context, tenantID string) (bool, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return false, err
	}
	key, err := h.svc.stripeReadiness.KeyStateFor(ctx, tenantID, livemode)
	return key != domain.StripeKeyNone, err
}

// releaseCollectHold frees Collect's charge hold on a path that sent no
// charge. The store runs the release even if the operator's request has gone
// away; a failure is logged, and the hold then refuses the invoice until it
// ends, at most 5 minutes after the claim (ADR-127).
func (h *Handler) releaseCollectHold(ctx context.Context, tenantID, invoiceID string, hold domain.ChargeHold) {
	if err := h.svc.ReleaseChargeHold(ctx, tenantID, invoiceID, hold); err != nil {
		slog.WarnContext(ctx, "collect payment: releasing the charge hold failed — the invoice waits until its hold ends, within 5 minutes",
			"invoice_id", invoiceID, "error", err)
	}
}
