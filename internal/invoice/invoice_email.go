package invoice

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// errInvoicePDF means that the invoice's PDF could not be made. The operator
// gets a plain 500, without the error's text.
var errInvoicePDF = errors.New("render invoice PDF")

// TriggerAutoCollectNoCard is the trigger on the audit row of an invoice email
// that Hardcount sent by itself, because no card pays the invoice. An email
// the operator sent has no trigger. Rows from before migration 00274 say
// auto_collect_no_stripe.
const TriggerAutoCollectNoCard = "auto_collect_no_card"

// invoiceEmailRefusal says why the invoice cannot be emailed, or returns nil.
// The operator gets it as a 409. The automatic email logs it, and the next
// billing run tries again.
func (h *Handler) invoiceEmailRefusal(ctx context.Context, inv domain.Invoice) error {
	// The email has a button to pay. While a payment's result is unknown the
	// customer may have paid already, so do not ask again.
	if b := domain.PaymentBlocksAction(inv, domain.ActionEmailInvoice); b.Blocked {
		return errs.InvalidState(b.Message).WithCode(b.Code)
	}
	// The email asks for the amount due. Nobody owes a draft or a voided
	// invoice.
	switch {
	case inv.UnpaidTopup():
		if err := h.topupSendRefusal(ctx, inv); err != nil {
			return err
		}
	case inv.Status == domain.InvoiceDraft:
		return errs.InvalidState("a draft invoice can't be emailed because it isn't issued yet. Finalize it first, then email it").
			WithCode("invoice_not_sendable")
	case inv.Status == domain.InvoiceVoided:
		return errs.InvalidState("a voided invoice can't be emailed because it is cancelled and nothing is owed. To bill the customer, create a new invoice").
			WithCode("invoice_not_sendable")
	}
	// Emails are queued, so without SMTP one would fail later where nobody
	// sees it. Refuse now.
	if !h.emailConfigured {
		return errs.EmailNotConfigured()
	}
	return nil
}

// topupSendRefusal says why an unpaid top-up cannot be emailed, or returns
// nil. The email is only a link to pay the top-up by card on its hosted page.
// So it needs a top-up within its pay window, a working link and a Stripe key
// that works.
func (h *Handler) topupSendRefusal(ctx context.Context, inv domain.Invoice) error {
	if err := h.svc.TopupPayRefusal(ctx, inv); err != nil {
		return err
	}
	if h.svc.hostedPayOff {
		return errs.InvalidState("This top-up's email is a link to its payment page, and the link can't be built: this server has no HOSTED_INVOICE_BASE_URL. Set it to your hosted invoice page's address (for example https://billing.example.com), restart, and send again.")
	}
	if inv.PublicToken == "" {
		return errs.InvalidState("This top-up's email is a link to its payment page, and the link can't be built: its link token could not be read. Withdraw it and create another.")
	}
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return err
	}
	key, err := h.svc.stripeReadiness.KeyStateFor(ctx, inv.TenantID, livemode)
	if err != nil {
		return fmt.Errorf("read the Stripe connection: %w", err)
	}
	switch key {
	case domain.StripeKeyRefused:
		return errs.InvalidState("This top-up's email is a link to pay it by card, and Stripe refused this mode's API key, so the page couldn't take the payment. Update the key under Settings → Payments, then send it again.")
	case domain.StripeKeyNone:
		return errs.InvalidState("This top-up's email is a link to pay it by card, and Stripe isn't connected in this mode, so the page couldn't take the payment. Connect Stripe in Settings for this mode, then send it again.")
	}
	return nil
}

// emailInvoice emails an invoice: it checks that it may, reads who gets a
// copy, makes the PDF, queues the email and writes the audit row. ccOverride
// is as in resolveSendCC. trigger is empty when an operator sends it. ctx has
// the time that the email gets.
func (h *Handler) emailInvoice(ctx context.Context, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem, to string, ccOverride *[]string, trigger string) error {
	if err := h.invoiceEmailRefusal(ctx, inv); err != nil {
		return err
	}

	cc, err := resolveSendCC(ctx, h.customers, tenantID, inv.CustomerID, to, ccOverride)
	if err != nil {
		return err
	}

	// An unpaid top-up's email has no PDF. So do not read its credit notes,
	// which could fail and stop the email.
	notes := h.pdfCreditNotes
	if inv.UnpaidTopup() {
		notes = nil
	}
	bt, ci, cnInfos, err := BuildPDFContext(ctx, h.customers, h.settings, notes, tenantID, inv)
	if err != nil {
		return err
	}

	if inv.UnpaidTopup() {
		// Only the link to buy the credit. There is no document yet.
		credit, ok := domain.TopupCreditOf(items)
		if !ok {
			return fmt.Errorf("top-up %s has no commit line", inv.ID)
		}
		if err := h.emailSender.SendTopupOffer(ctx, tenantID, inv.ID, to, cc, bt.Name, domain.TopupPayOf(inv), credit, inv.Currency, inv.PublicToken); err != nil {
			return err
		}
	} else {
		pdfBytes, err := RenderPDF(inv, items, bt, cnInfos, ci)
		if err != nil {
			return fmt.Errorf("%w: %w", errInvoicePDF, err)
		}
		// The email calls this figure "Amount due". It is less than the total
		// when credit paid a part.
		if err := h.emailSender.SendInvoice(ctx, tenantID, to, cc, bt.Name, inv.InvoiceNumber, inv.AmountDueCents, inv.Currency, pdfBytes, inv.PublicToken, inv.Status == domain.InvoiceUncollectible, inv.PaidFromCreditOnly()); err != nil {
			return err
		}
	}

	// Leave the recipient's address out. An audit row can never be deleted,
	// and the customer may ask for their data to be erased. The email outbox
	// records who got it.
	meta := map[string]any{
		"invoice_number": inv.InvoiceNumber,
		"customer_id":    inv.CustomerID,
	}
	if trigger != "" {
		meta["trigger"] = trigger
	}
	if inv.UnpaidTopup() {
		// It has no number. This lets the audit log say that a top-up's link
		// was sent.
		meta["billing_reason"] = string(domain.BillingReasonTopup)
	}
	_ = h.auditLogger.Log(ctx, tenantID, domain.AuditActionSend, "invoice", inv.ID, inv.InvoiceNumber, meta)
	return nil
}

// Emailer sends the invoice email for the automatic charge, when no card pays
// the invoice (billing.InvoiceEmailer). It is the same email as the operator's
// "Email invoice", to the customer's own address, with a copy to their stored
// list.
type Emailer struct{ h *Handler }

// Emailer returns the handler's Emailer.
func (h *Handler) Emailer() *Emailer { return &Emailer{h: h} }

// EmailInvoice queues the email. It returns NotifySkippedNoEmail when the
// customer has no email address. On an error no email was queued: it was
// refused (invoiceEmailRefusal), or a read, the PDF or the queueing failed.
func (m *Emailer) EmailInvoice(ctx context.Context, tenantID, invoiceID string) (domain.NotifyOutcome, error) {
	h := m.h
	inv, items, err := h.svc.GetWithLineItems(ctx, tenantID, invoiceID)
	if err != nil {
		return "", fmt.Errorf("load invoice %s: %w", invoiceID, err)
	}
	cust, err := h.customers.Get(ctx, tenantID, inv.CustomerID)
	if err != nil {
		return "", fmt.Errorf("read the customer's email address: %w", err)
	}
	to := strings.TrimSpace(cust.Email)
	if to == "" {
		return domain.NotifySkippedNoEmail, nil
	}
	if err := h.emailInvoice(ctx, tenantID, inv, items, to, nil, TriggerAutoCollectNoCard); err != nil {
		return "", err
	}
	return domain.NotifySent, nil
}
