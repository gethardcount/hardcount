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

	// Collect takes a finalized invoice or an unpaid top-up. A written-off
	// invoice is not charged here: its debt comes back through a new invoice,
	// or is settled by a recorded payment (ADR-113).
	if err := collectRefusal(inv); err != nil {
		respond.FromError(w, r, err, "invoice")
		return
	}
	if inv.AmountDueCents <= 0 {
		// Credit covered the invoice, but marking it paid failed or has not
		// run yet. Do it now. This needs no card, and so no charge hold.
		h.collectFromCredit(w, r, tenantID, id, domain.ChargeHold{}, "nothing_due")
		return
	}

	// Take the same charge hold as the automatic charge, so the two never
	// charge this invoice at once. The claim also checks on the current row
	// that the invoice can still be charged, because the read above may be
	// old.
	hold, err := h.svc.ClaimManualCollect(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, collectUnavailable(err), "invoice")
		return
	}
	if !hold.Held() {
		h.refusedClaim(w, r, tenantID, id)
		return
	}

	// Credit pays usage invoices only. An operator's invoice and a top-up are
	// paid with money, so they go on to the card (ADR-088). An invoice never
	// changes its kind, so the earlier read is enough.
	if inv.PaidFromCreditOnly() {
		h.collectFromCredit(w, r, tenantID, id, hold, "credit")
		return
	}
	// Read the invoice again under the hold. The charge uses the amount due
	// and the attempt counter of the invoice it is given, so they must be
	// current.
	if inv, err = h.svc.Get(r.Context(), tenantID, id); err != nil {
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		respond.FromError(w, r, collectUnavailable(err), "invoice")
		return
	}

	ps, err := h.paymentSetups.GetPaymentSetup(r.Context(), tenantID, inv.CustomerID)
	if err != nil {
		// A failed read answers 503. Only when the read found no card may this
		// answer no_payment_method.
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		respond.FromError(w, r, collectUnavailable(err), "customer")
		return
	}
	if ps.SetupStatus != domain.PaymentSetupReady || ps.StripeCustomerID == "" {
		// Nothing was sent to Stripe, so release the hold. Otherwise the
		// automatic charge would have to wait until it ends.
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
		// Without a Stripe key no card can be added either, so name that
		// first.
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

	// Do not charge a card that the bank refused for good on this invoice
	// (domain.IsHardDecline). It cannot succeed, and the card networks charge
	// for retrying it. When this cannot be read, refuse too. Nothing was sent
	// to Stripe, so the hold is released.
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

	charged, err := h.charger.ChargeInvoiceNow(r.Context(), tenantID, inv, hold, ps.StripeCustomerID, ps.StripePaymentMethodID)
	if err != nil {
		// When the charge stopped before asking Stripe to take money, answer
		// 503 collect_unavailable: no card was charged, and the client may
		// send the request again. Any other error keeps its own answer, such
		// as 402 for a declined card and 502 for another Stripe error
		// (ADR-026).
		if errors.Is(err, domain.ErrChargeNotConfirmed) {
			err = collectUnavailable(err)
		}
		respond.FromError(w, r, err, "payment")
		return
	}

	// Record that the operator collected this payment. The row is written also
	// when Stripe has not finished, because nothing writes one later;
	// payment_status says which it was. A declined charge returned above. It
	// has no row here, but its charge attempt names the actor.
	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionCollect, "invoice", charged.ID, charged.InvoiceNumber, map[string]any{
		"invoice_number": charged.InvoiceNumber,
		"amount_cents":   inv.AmountDueCents,
		"currency":       inv.Currency,
		"payment_status": string(charged.PaymentStatus),
	})

	respond.JSON(w, http.StatusOK, charged)
}

// collectRefusal returns the 409 that says why inv cannot be collected, or nil
// when it is open, unpaid, and has no charge whose result is unknown.
func collectRefusal(inv domain.Invoice) error {
	switch {
	case inv.Status == domain.InvoicePaid || inv.PaymentStatus == domain.PaymentSucceeded:
		return errAlreadyPaid
	case !inv.OpenForPayment():
		return errNotPayable
	case inv.PaymentStatus == domain.PaymentUnknown:
		// The charge may have succeeded, so a second one could charge twice.
		return paymentInFlightRefusal(inv)
	}
	return nil
}

// The refusals for a paid invoice, and for one that takes no payment. Settling
// an invoice with nothing due answers them too.
var (
	errAlreadyPaid = errs.InvalidState("invoice is already paid").WithCode(domain.InvoiceAlreadyPaidCode)
	errNotPayable  = errs.InvalidState("can only collect payment on a finalized invoice or an unpaid top-up — for a written-off debt, record an offline payment or create a new invoice").WithCode("not_payable")
)

// paymentInFlightRefusal is the 409 for a payment whose result is not known
// yet. Sending the invoice answers the same code and message
// (PaymentBlocksAction).
func paymentInFlightRefusal(inv domain.Invoice) error {
	b := domain.PaymentBlocksAction(inv, domain.ActionCollectPayment)
	return errs.InvalidState(b.Message).WithCode(b.Code)
}

// errNoAmountDue is the 409 when credit covered the invoice after Collect read
// it. Sending Collect again marks it paid.
var errNoAmountDue = errs.InvalidState("invoice has no amount due").WithCode("no_amount_due")

// refusedClaim answers Collect when ClaimManualCollect gave no hold. It reads
// the hold and the invoice again to say why. The first that holds is answered:
//
//   - a charge hold is live: 409 payment_in_flight (ADR-127);
//   - the invoice can no longer be collected: the 409 of collectRefusal;
//   - a top-up is past its pay window and no payment page is open: 409
//     topup_too_old;
//   - nothing is due now: 409 no_amount_due;
//   - else a payment is under way, for example on the payment page: 409
//     payment_in_progress.
//
// When a read fails it answers 503 collect_unavailable, because the reason is
// not known and nothing was done.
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
	// Say that a top-up is past its pay window, unless the customer may be
	// paying it on its page. That payment started in time, and is answered as
	// in progress below.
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

// chargeHeld reports whether a charge hold is live on the invoice. Use it only
// to choose the answer after a claim was refused.
func (h *Handler) chargeHeld(ctx context.Context, tenantID, id string) (bool, error) {
	state, err := h.svc.ChargeHoldState(ctx, tenantID, id)
	if err != nil {
		return false, collectUnavailable(err)
	}
	return state != domain.ChargeHoldNone, nil
}

// collectUnavailable turns err into a 503 collect_unavailable, so the client
// sends the same request again. Call it only where no card can have been
// charged. Not found and a wrong state are returned as they are, for a 404 or
// 409.
func collectUnavailable(err error) error {
	if errors.Is(err, errs.ErrNotFound) || errors.Is(err, errs.ErrInvalidState) {
		return err
	}
	return errs.Unavailable("collect_unavailable", "the payment could not be started, and no card was charged — retry the request", err)
}

// collectFromCredit pays a usage invoice from the customer's credit, or
// settles an invoice with nothing due (Service.CollectFromCredit). It sends no
// charge, so it always releases hold; for an invoice with nothing due there is
// none. paidWith goes on the audit row: "credit", or "nothing_due" when
// nothing was left to pay.
//
// It answers:
//
//   - 200, with an audit row, only when this call paid the invoice;
//   - 409 paid_from_credit when the credit does not cover it;
//   - the 409 of a refused settle, which says why;
//   - 409 concurrent_change when Postgres stopped the transaction (ADR-136).
//     Credit applied earlier stays, and sending Collect again finishes it;
//   - 503 collect_unavailable for any other error.
func (h *Handler) collectFromCredit(w http.ResponseWriter, r *http.Request, tenantID, id string, hold domain.ChargeHold, paidWith string) {
	settled, err := h.svc.CollectFromCredit(r.Context(), tenantID, id, h.svc.clock.Now(r.Context()))
	if hold.Held() {
		h.releaseCollectHold(r.Context(), tenantID, id, hold)
	}
	switch {
	case err != nil:
		respond.FromError(w, r, collectUnavailable(respond.ConcurrentChangeAsConflict(r, err)), "invoice")
	case settled.Status != domain.InvoicePaid:
		// No card is charged for a usage invoice. What credit there was stays
		// applied, and the next purchase pays the rest.
		respond.ConflictCoded(w, r, "", domain.PaidFromCreditCode,
			"this invoice is paid from the customer's prepaid credit, and no card is charged for it. Their credit does not cover it yet: the rest is taken from their next credit purchase")
	default:
		h.auditNoChargeCollect(r.Context(), tenantID, settled, paidWith)
		respond.JSON(w, http.StatusOK, settled)
	}
}

// auditNoChargeCollect writes the audit row of a Collect that charged no card.
// It is the same row as for a card, so an auditor finds both.
func (h *Handler) auditNoChargeCollect(ctx context.Context, tenantID string, settled domain.Invoice, paidWith string) {
	_ = h.auditLogger.Log(ctx, tenantID, domain.AuditActionCollect, "invoice", settled.ID, settled.InvoiceNumber, map[string]any{
		"invoice_number":        settled.InvoiceNumber,
		"credits_applied_cents": settled.CreditsAppliedCents,
		"currency":              settled.Currency,
		"paid_with":             paidWith,
	})
}

// stripeKeyStored reports whether the tenant has a Stripe key for ctx's mode.
// A key that Stripe refused counts, as it does for the automatic charge.
func (h *Handler) stripeKeyStored(ctx context.Context, tenantID string) (bool, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return false, err
	}
	key, err := h.svc.stripeReadiness.KeyStateFor(ctx, tenantID, livemode)
	return key != domain.StripeKeyNone, err
}

// releaseCollectHold releases Collect's charge hold when no charge was sent.
// The store does it even if the operator's request has ended. A failure is
// logged, and the invoice is then refused until the hold ends, at most 5
// minutes after the claim (ADR-127).
func (h *Handler) releaseCollectHold(ctx context.Context, tenantID, invoiceID string, hold domain.ChargeHold) {
	if err := h.svc.ReleaseChargeHold(ctx, tenantID, invoiceID, hold); err != nil {
		slog.WarnContext(ctx, "collect payment: releasing the charge hold failed — the invoice waits until its hold ends, within 5 minutes",
			"invoice_id", invoiceID, "error", err)
	}
}
