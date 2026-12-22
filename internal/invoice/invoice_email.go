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

// errInvoicePDF marks a failure to render the invoice PDF, which the
// operator's "Email invoice" answers with a plain 500 (the render error's
// text never reaches the operator).
var errInvoicePDF = errors.New("render invoice PDF")

// TriggerAutoCollectNoCard labels the invoice email the auto-charge collector
// sends, recorded on that send's audit row. It sends one when no card pays
// the invoice: a usage invoice, which credit pays, or a customer with no card.
// The operator's "Email invoice" row carries no trigger. Rows written before
// migration 00274 say auto_collect_no_stripe, from when the email went only to
// accounts without Stripe.
const TriggerAutoCollectNoCard = "auto_collect_no_card"

// invoiceEmailRefusal is why the invoice email cannot be sent for inv, or nil.
// Both senders refuse the same way: the operator's "Email invoice" answers
// with the error (a 409), and the collector's automatic send logs it and
// tries again on its next visit.
func (h *Handler) invoiceEmailRefusal(ctx context.Context, inv domain.Invoice) error {
	// This email carries a "View & pay invoice" button. Sending it for an
	// invoice whose payment is unresolved asks the customer to pay something we
	// may already have taken from them.
	if b := domain.PaymentBlocksAction(inv, domain.ActionEmailInvoice); b.Blocked {
		return errs.InvalidState(b.Message).WithCode(b.Code)
	}
	// The email says "Your invoice is ready" over the amount due and a pay
	// button. A draft is not issued yet and its lines can still change; a
	// voided invoice is cancelled. Either way the customer would be asked for
	// money they do not owe.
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
	// Sends are queued, so a queued email on a server with no SMTP would fail
	// later, out of sight. Refuse up front instead.
	if !h.emailConfigured {
		return errs.EmailNotConfigured()
	}
	return nil
}

// topupSendRefusal is why an unpaid top-up's email cannot be sent, or nil.
// The email is only a link to its hosted page, where it is paid by card:
// past the top-up's pay window, without the link, or without Stripe to take the
// card, it would offer credit the customer cannot buy.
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
	if h.svc.stripeChecker == nil {
		return nil
	}
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return err
	}
	key, err := h.svc.stripeChecker.KeyStateFor(ctx, inv.TenantID, live)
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

// emailInvoice is the invoice email's one body, shared by the operator's
// "Email invoice" (sendEmail) and the collector's automatic send (Emailer):
// the refusals, the CC list (ADR-082: nil ccOverride means the customer's
// stored additional_emails), the PDF from the shared context builder, the
// send, and the audit row. ctx carries the time its caller decided; trigger
// is empty for the operator's send.
func (h *Handler) emailInvoice(ctx context.Context, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem, to string, ccOverride *[]string, trigger string) error {
	if err := h.invoiceEmailRefusal(ctx, inv); err != nil {
		return err
	}

	cc, err := resolveSendCC(ctx, h.customers, tenantID, inv.CustomerID, to, ccOverride)
	if err != nil {
		return err
	}

	// One shared context builder across emailed/downloaded/hosted PDFs —
	// this path previously hand-rolled a THINNER context (no buyer
	// address/tax id, no credit notes), so the emailed document diverged
	// from the downloaded one.
	// An unpaid top-up's email is a link to pay, with no PDF: it reads no
	// credit notes, so a failed read of them cannot stop it.
	notes := h.pdfCreditNotes
	if inv.UnpaidTopup() {
		notes = nil
	}
	bt, ci, cnInfos, err := BuildPDFContext(ctx, h.customers, h.settings, notes, tenantID, inv)
	if err != nil {
		return err
	}

	if inv.UnpaidTopup() {
		// "Buy prepaid credit": no bill and no document yet, only the link.
		credit, ok := domain.TopupCreditOf(items)
		if !ok {
			return fmt.Errorf("top-up %s has no commit line", inv.ID)
		}
		if err := h.emailSender.SendTopupOffer(ctx, tenantID, inv.ID, to, cc, bt.Name, domain.TopupPayOf(inv), credit, inv.Currency, inv.PublicToken); err != nil {
			return err
		}
	} else {
		pdfBytes, err := RenderPDF(ctx, inv, items, bt, cnInfos, ci)
		if err != nil {
			return fmt.Errorf("%w: %w", errInvoicePDF, err)
		}
		// AmountDueCents, not Total: the email template labels this figure
		// "Amount due", and credits/partial payments make the two differ —
		// telling a customer they owe the pre-credit total is wrong.
		if err := h.emailSender.SendInvoice(ctx, tenantID, to, cc, bt.Name, inv.InvoiceNumber, inv.AmountDueCents, inv.Currency, pdfBytes, inv.PublicToken, inv.Status == domain.InvoiceUncollectible, inv.PaidFromCreditOnly()); err != nil {
			return err
		}
	}

	// Explicit audit row so a send is recorded as "Emailed INV-NNN". (It used
	// to also displace the catch-all middleware's generic "create" row; that
	// middleware is deleted — ADR-090 — so this row is now the only record.)
	// No recipient address in the append-only row (GDPR erasure) — the email
	// outbox is the delivery record; the row links the invoice + customer.
	if h.auditLogger != nil {
		meta := map[string]any{
			"invoice_number": inv.InvoiceNumber,
			"customer_id":    inv.CustomerID,
		}
		if trigger != "" {
			meta["trigger"] = trigger
		}
		if inv.UnpaidTopup() {
			// It has no number to name it: the audit log reads the row as
			// sending a top-up's link.
			meta["billing_reason"] = string(domain.BillingReasonTopup)
		}
		_ = h.auditLogger.Log(ctx, tenantID, domain.AuditActionSend, "invoice", inv.ID, inv.InvoiceNumber, meta)
	}
	return nil
}

// Emailer sends the invoice email on the auto-charge collector's behalf
// (billing.InvoiceEmailer): when no card pays an owed invoice (a usage
// invoice, which credit pays, or a customer with no card), the customer is
// emailed the invoice itself, once. It is the operator's "Email invoice" with
// no override: To is the customer's email address and CC their stored list.
// It reads the handler's collaborators at send time, so it sends exactly what
// the operator's action sends.
type Emailer struct{ h *Handler }

// Emailer returns the handler's invoice email for the collector.
func (h *Handler) Emailer() *Emailer { return &Emailer{h: h} }

// EmailInvoice emails the invoice to its customer. NotifySkippedNoEmail: the
// customer has no email address, nothing was sent. An error sent nothing: a
// refusal (no SMTP on this server, a draft, a void, a payment in flight) or a
// failed read, render or enqueue.
func (m *Emailer) EmailInvoice(ctx context.Context, tenantID, invoiceID string) (domain.NotifyOutcome, error) {
	h := m.h
	inv, items, err := h.svc.GetWithLineItems(ctx, tenantID, invoiceID)
	if err != nil {
		return "", fmt.Errorf("load invoice %s: %w", invoiceID, err)
	}
	if h.customers == nil {
		return "", errors.New("invoice email: no customer reader wired")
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
