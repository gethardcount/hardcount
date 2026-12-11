package email

import (
	"bytes"
	"html"
	"html/template"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
)

// Branding is the per-tenant visual identity a sender pulls from
// TenantSettings before rendering an outbound email. Every field is
// optional, and an unset field stays empty: no logo means no <img>, no
// company name means no seller name in the header or the From name. The
// email never fills in "Hardcount" as the seller, because Hardcount is the
// software, not the business billing the customer.
type Branding struct {
	CompanyName string
	LogoURL     string
	BrandColor  string // 7-char hex, e.g. #1f6feb. Empty = fall back to neutral.
	SupportURL  string
	FromName    string // Appears as "From: FromName <from@address>" when set.
}

// layoutTemplate is the shared chrome every customer-facing HTML email
// wraps around its specific content. Mirrors the hosted invoice page
// aesthetic (T0-17.5) so a customer landing on the page from an email
// CTA sees visual continuity. Inline styles throughout because email
// clients (Outlook especially) strip <style> blocks inconsistently —
// industry best practice is inline everything.
//
// Structure:
//   - optional 3px brand_color accent bar at the very top
//   - header: tenant logo + company name, each only when set
//   - content: per-email HTML (injected as template.HTML, pre-rendered)
//   - optional CTA button
//   - footer: support link + "Powered by Hardcount Billing" micro-credit
const layoutHTML = `<!DOCTYPE html>
<html>
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{{.Subject}}</title>
</head>
<body style="margin:0;padding:0;background-color:#f5f6f8;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;color:#1f2937;">
  <table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="background-color:#f5f6f8;">
    <tr>
      <td align="center" style="padding:32px 16px;">
        <table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="max-width:600px;background:#ffffff;border-radius:8px;overflow:hidden;box-shadow:0 1px 3px rgba(0,0,0,0.04);">
          {{if .BrandColor}}<tr><td style="height:3px;background-color:{{.BrandColor}};line-height:0;font-size:0;">&nbsp;</td></tr>{{end}}
          {{if or .LogoURL .CompanyName}}<tr>
            <td style="padding:24px 32px;border-bottom:1px solid #e5e7eb;">
              <table role="presentation" cellpadding="0" cellspacing="0">
                <tr>
                  {{if .LogoURL}}<td style="padding-right:12px;vertical-align:middle;"><img src="{{.LogoURL}}" alt="" height="32" style="display:block;max-height:32px;"></td>{{end}}
                  {{if .CompanyName}}<td style="vertical-align:middle;font-size:16px;font-weight:600;color:#111827;">{{.CompanyName}}</td>{{end}}
                </tr>
              </table>
            </td>
          </tr>{{end}}
          <tr>
            <td style="padding:32px;font-size:15px;line-height:1.6;color:#1f2937;">
              {{.Content}}
              {{if .CTAURL}}
              <table role="presentation" cellpadding="0" cellspacing="0" style="margin:24px 0 8px;">
                <tr>
                  <td style="border-radius:6px;background-color:{{if .BrandColor}}{{.BrandColor}}{{else}}#111827{{end}};">
                    <a href="{{.CTAURL}}" style="display:inline-block;padding:12px 24px;color:#ffffff;text-decoration:none;font-weight:500;font-size:15px;">{{.CTALabel}}</a>
                  </td>
                </tr>
              </table>
              {{end}}
            </td>
          </tr>
          <tr>
            <td style="padding:20px 32px;border-top:1px solid #e5e7eb;font-size:13px;color:#6b7280;">
              {{if .SupportURL}}Need help? <a href="{{.SupportURL}}" style="color:#6b7280;text-decoration:underline;">Contact support</a><br>{{end}}
              <span style="color:#9ca3af;">Powered by Hardcount Billing</span>
            </td>
          </tr>
        </table>
      </td>
    </tr>
  </table>
</body>
</html>`

// layoutInputs is the view model fed into layoutHTML. Content is
// pre-rendered HTML (template.HTML marks it pre-escaped) so per-email
// templates can inject their own safe markup without html/template
// double-escaping it.
type layoutInputs struct {
	Subject     string
	CompanyName string
	LogoURL     string
	BrandColor  string
	SupportURL  string
	Content     template.HTML
	CTAURL      string
	CTALabel    string
}

var layoutTmpl = template.Must(template.New("layout").Parse(layoutHTML))

// renderLayout assembles the final HTML email by wrapping pre-rendered
// content in the shared chrome.
func renderLayout(inputs layoutInputs) (string, error) {
	var buf bytes.Buffer
	if err := layoutTmpl.Execute(&buf, inputs); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// escape wraps html.EscapeString so per-email helpers can build
// template.HTML content without dragging in the full html/template
// pipeline for single-field interpolation.
func escape(s string) string { return html.EscapeString(s) }

// --- Per-email content builders ---

// Each builder returns a (subject, html-content, cta-url, cta-label)
// tuple. The caller renders through renderLayout then ships via the
// multipart pipeline alongside the plaintext fallback.

// zeroDue is the plumbed fact `amount_due_cents == 0` (paid or fully
// credit-covered at send time). The copy adapts: the old rendering titled
// a settled invoice "Invoice X — USD 0.00" with a "View & pay" CTA —
// asking the customer to pay nothing (2026-07-19 FLOW E copy finding).
//
// writtenOff is the invoice's uncollectible status. Its hosted page has no
// Pay button (ADR-110), so the email offers "View invoice" and asks the
// customer to contact the seller, never "View & pay".
//
// paidFromCredit marks a usage invoice (domain.Invoice.PaidFromCreditOnly):
// no card is charged for it and its hosted page has no Pay button, so the
// email says the next credit purchase pays it and offers "View invoice".
//
// payOnline is whether the hosted page will offer Pay: the seller has Stripe
// connected for the invoice's mode (Sender.canPayOnline), and the amount is
// not below Stripe's minimum charge. Without it the email asks the customer
// to pay as arranged and offers "View invoice". It is read only for an owed
// invoice that is not written off and has a hosted page; the other branches
// ignore it.
func renderInvoiceHTML(customerName, invoiceNumber, amount string, hostedURL string, zeroDue, writtenOff, paidFromCredit, payOnline bool) (subject, contentHTML, ctaURL, ctaLabel string) {
	subject = "Invoice " + invoiceNumber + " — " + amount
	if zeroDue {
		subject = "Invoice " + invoiceNumber + " — no payment due"
	}
	heading := "Your invoice is ready"
	if writtenOff && !zeroDue {
		heading = "Your invoice"
	}
	var b strings.Builder
	b.WriteString(`<h1 style="margin:0 0 12px;font-size:20px;color:#111827;">` + heading + `</h1>`)
	b.WriteString(`<p style="margin:0 0 8px;color:#4b5563;">Hi ` + escape(customerName) + `,</p>`)
	b.WriteString(`<p style="margin:0 0 20px;color:#4b5563;">Invoice <strong style="color:#111827;">` + escape(invoiceNumber) + `</strong> is now available.</p>`)
	b.WriteString(`<div style="background:#f9fafb;border-radius:8px;padding:16px 20px;margin:8px 0 16px;">`)
	if zeroDue {
		b.WriteString(`<div style="font-size:13px;color:#6b7280;text-transform:uppercase;letter-spacing:0.05em;">Amount due</div>`)
		b.WriteString(`<div style="font-size:24px;font-weight:600;color:#111827;margin-top:4px;font-variant-numeric:tabular-nums;">` + escape(amount) + ` — settled</div>`)
	} else {
		b.WriteString(`<div style="font-size:13px;color:#6b7280;text-transform:uppercase;letter-spacing:0.05em;">Amount due</div>`)
		b.WriteString(`<div style="font-size:24px;font-weight:600;color:#111827;margin-top:4px;font-variant-numeric:tabular-nums;">` + escape(amount) + `</div>`)
	}
	b.WriteString(`</div>`)
	switch {
	case zeroDue && hostedURL != "":
		b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">This invoice is settled — no payment is needed. The PDF is attached for your records.</p>`)
		ctaURL = hostedURL
		ctaLabel = "View invoice"
	case zeroDue:
		b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">This invoice is settled — no payment is needed. The PDF is attached for your records.</p>`)
	case writtenOff:
		b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">` + escape(closedForOnlinePayment) + ` The PDF is attached for your records.</p>`)
		if hostedURL != "" {
			ctaURL = hostedURL
			ctaLabel = "View invoice"
		}
	case paidFromCredit:
		b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">` + escape(paidFromCreditCopy) + ` The PDF is attached for your records.</p>`)
		if hostedURL != "" {
			ctaURL = hostedURL
			ctaLabel = "View invoice"
		}
	case hostedURL != "" && payOnline:
		b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">Tap the button below to view or pay your invoice. The PDF is also attached for your records.</p>`)
		ctaURL = hostedURL
		ctaLabel = "View & pay invoice"
	case hostedURL != "":
		b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">Tap the button below to view your invoice. ` + escape(payAsArranged) + ` The PDF is also attached for your records.</p>`)
		ctaURL = hostedURL
		ctaLabel = "View invoice"
	default:
		b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">Please find the invoice PDF attached.</p>`)
	}
	return subject, b.String(), ctaURL, ctaLabel
}

// renderTopupOfferHTML is the link to buy prepaid credit on an unpaid top-up.
// The top-up has no invoice number and no PDF until it is paid, and nothing
// is owed before then, so the email shows no amount due and no due date.
func renderTopupOfferHTML(customerName, companyName string, pay domain.TopupPay, credit domain.TopupCredit, currency, hostedURL string) (subject, contentHTML, ctaURL, ctaLabel string) {
	subject = "Buy prepaid credit from " + sellerName(companyName)
	var b strings.Builder
	b.WriteString(`<h1 style="margin:0 0 12px;font-size:20px;color:#111827;">Buy prepaid credit</h1>`)
	b.WriteString(`<p style="margin:0 0 8px;color:#4b5563;">Hi ` + escape(customerName) + `,</p>`)
	for _, p := range topupOfferCopy(companyName, pay, credit, currency) {
		b.WriteString(`<p style="margin:0 0 8px;color:#4b5563;">` + escape(p) + `</p>`)
	}
	if hostedURL != "" {
		ctaURL = hostedURL
		ctaLabel = "Buy credit"
	}
	return subject, b.String(), ctaURL, ctaLabel
}

// topupOfferCopy is the top-up offer's body, one paragraph a line, shared by
// its HTML and plain-text parts so the two cannot drift: what the customer
// buys and for how much, with the tax in it, when the credit arrives and how
// long it lasts, and that nothing is owed.
func topupOfferCopy(companyName string, pay domain.TopupPay, credit domain.TopupCredit, currency string) []string {
	seller := sellerName(companyName)
	if companyName == "" {
		// The fallback starts the sentence; a company name keeps its own case.
		seller = strings.ToUpper(seller[:1]) + seller[1:]
	}
	return []string{
		seller + " sent you a link to buy " + formatAmount(credit.CreditCents, currency) +
			" of prepaid credit for " + formatAmount(pay.TotalCents, currency) + taxPart(pay, currency) + ".",
		"The credit is added to your account as soon as your payment goes through. " + domain.CreditValidityLine(credit.ValidDays),
		"This is not a bill: you pay only if you want the credit.",
	}
}

// taxPart is the tax in a top-up offer's price, as " (USD 100.00 plus USD
// 20.00 VAT)", or "" when it has none.
func taxPart(pay domain.TopupPay, currency string) string {
	if pay.TaxCents <= 0 {
		return ""
	}
	name := pay.TaxName
	if name == "" {
		name = "tax"
	}
	return " (" + formatAmount(pay.TotalCents-pay.TaxCents, currency) + " plus " + formatAmount(pay.TaxCents, currency) + " " + name + ")"
}

// sellerName names the seller in an email's words: the tenant's company
// name, or "your billing team" when none is set. Never Hardcount, which is
// the software, not the business billing the customer.
func sellerName(companyName string) string {
	if companyName == "" {
		return "your billing team"
	}
	return companyName
}

// topupReceiptLines is what a top-up's receipt adds after the payment
// sentence, in both parts: the credit added and how long it lasts. It is nil
// for every other receipt, which then renders unchanged.
func topupReceiptLines(credit *domain.TopupCredit, currency string) []string {
	if credit == nil {
		return nil
	}
	return []string{"Credit added: " + formatAmount(credit.CreditCents, currency), domain.CreditValidityLine(credit.ValidDays)}
}

func renderReceiptHTML(customerName, invoiceNumber, amount, hostedURL string, creditLines []string) (subject, contentHTML, ctaURL, ctaLabel string) {
	subject = "Payment received for invoice " + invoiceNumber
	var b strings.Builder
	b.WriteString(`<h1 style="margin:0 0 12px;font-size:20px;color:#111827;">Payment received</h1>`)
	b.WriteString(`<p style="margin:0 0 8px;color:#4b5563;">Hi ` + escape(customerName) + `,</p>`)
	b.WriteString(`<p style="margin:0 0 20px;color:#4b5563;">Thanks — we've received your payment of <strong style="color:#111827;">` + escape(amount) + `</strong> for invoice <strong style="color:#111827;">` + escape(invoiceNumber) + `</strong>.</p>`)
	for _, line := range creditLines {
		b.WriteString(`<p style="margin:0 0 8px;color:#4b5563;">` + escape(line) + `</p>`)
	}
	if hostedURL != "" {
		ctaURL = hostedURL
		ctaLabel = "View receipt"
	}
	return subject, b.String(), ctaURL, ctaLabel
}

// renderConfirmPaymentHTML is the email for a payment the customer's bank
// wants them to confirm (domain.DeclineAskConfirm: Stripe's
// authentication_required, usually 3-D Secure). Nothing was declined, so it
// says nothing about a decline, and no retry date: a charge made without the
// customer cannot pass the bank's check.
// The hosted invoice page runs the confirmation when the customer pays.
func renderConfirmPaymentHTML(customerName, invoiceNumber, hostedURL string) (subject, contentHTML, ctaURL, ctaLabel string) {
	subject = "Action required — confirm your payment for invoice " + invoiceNumber
	var b strings.Builder
	b.WriteString(`<h1 style="margin:0 0 12px;font-size:20px;color:#111827;">Please confirm your payment</h1>`)
	b.WriteString(`<p style="margin:0 0 8px;color:#4b5563;">Hi ` + escape(customerName) + `,</p>`)
	b.WriteString(`<p style="margin:0 0 12px;color:#4b5563;">` + escape(confirmPaymentSentence(invoiceNumber)) + `</p>`)
	b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">` + escape(confirmPaymentAsk(hostedURL != "")) + `</p>`)
	if hostedURL != "" {
		ctaURL = hostedURL
		ctaLabel = "Pay invoice"
	}
	return subject, b.String(), ctaURL, ctaLabel
}

// confirmPaymentSentence and confirmPaymentAsk are the confirm email's copy,
// shared by its HTML and plain-text parts so the two cannot drift.
func confirmPaymentSentence(invoiceNumber string) string {
	return "Your bank asked you to confirm the payment for invoice " + invoiceNumber + " before it can go through."
}

func confirmPaymentAsk(hasLink bool) string {
	if hasLink {
		return "Please pay the invoice using the link below. Your bank may ask you to confirm the payment."
	}
	return "Please contact us to pay the invoice."
}

// closedForOnlinePayment is what a customer is told about a written-off
// invoice: the hosted page offers no Pay button (ADR-110) and nothing charges
// it, but the money is still owed.
const closedForOnlinePayment = "This invoice is closed for online payment. Please contact us to arrange payment."

// paidFromCreditCopy tells the customer how a usage invoice is paid: no card
// is charged for it, and what their credit did not cover comes out of their
// next credit purchase. The hosted page says the same.
const paidFromCreditCopy = "Your prepaid credit does not cover this invoice yet. Your next credit purchase pays the amount due."

// payAsArranged asks the customer to pay an owed invoice that can't be paid
// online: the seller has no Stripe connected for the invoice's mode, or the
// amount is below Stripe's minimum charge, so the hosted page shows the
// invoice with no Pay button. Used in both parts of the invoice email.
const payAsArranged = "Please pay as arranged with us, or contact us to arrange payment."

func renderPaymentFailedHTML(customerName, invoiceNumber, reason, hostedURL string) (subject, contentHTML, ctaURL, ctaLabel string) {
	subject = "Payment failed for invoice " + invoiceNumber
	var b strings.Builder
	b.WriteString(`<h1 style="margin:0 0 12px;font-size:20px;color:#111827;">Payment unsuccessful</h1>`)
	b.WriteString(`<p style="margin:0 0 8px;color:#4b5563;">Hi ` + escape(customerName) + `,</p>`)
	b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">We weren't able to process the charge for invoice <strong style="color:#111827;">` + escape(invoiceNumber) + `</strong>.</p>`)
	if strings.TrimSpace(reason) != "" {
		b.WriteString(`<div style="background:#fef2f2;border-left:3px solid #fca5a5;padding:12px 16px;margin:8px 0 16px;color:#7f1d1d;font-size:14px;">` + escape(reason) + `</div>`)
	}
	b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">Pay the invoice or update your payment method to avoid service interruption.</p>`)
	if hostedURL != "" {
		ctaURL = hostedURL
		ctaLabel = "Pay invoice"
	}
	return subject, b.String(), ctaURL, ctaLabel
}

// paymentSetupLinkContext is the operator-initiated "add a payment
// method" email's content.
type paymentSetupLinkContext struct {
	CustomerName string
	OperatorNote string // optional free-form operator note
	SetupURL     string
}

// renderPaymentSetupLinkHTML renders the "add a payment method" email.
func renderPaymentSetupLinkHTML(ctx paymentSetupLinkContext) (subject, contentHTML, ctaURL, ctaLabel string) {
	subject = "Add a payment method"
	var b strings.Builder
	b.WriteString(`<h1 style="margin:0 0 12px;font-size:20px;color:#111827;">Add a payment method</h1>`)
	b.WriteString(`<p style="margin:0 0 8px;color:#4b5563;">Hi ` + escape(ctx.CustomerName) + `,</p>`)
	if ctx.OperatorNote != "" {
		// Operator's custom note renders verbatim — they may have
		// added billing context ("your card on file expired") that
		// the template shouldn't try to autocompose.
		b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">` + escape(ctx.OperatorNote) + `</p>`)
	} else {
		b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">Please add a payment method on file so we can process your billing. Use the secure link below — your card details go directly to our payment processor and never touch our servers.</p>`)
	}
	b.WriteString(`<p style="margin:0 0 16px;color:#6b7280;font-size:13px;">The link expires in 24 hours and can only be used once.</p>`)
	return subject, b.String(), ctx.SetupURL, "Add payment method"
}

// renderCreditNoteHTML is the credit-note document email (ADR-082
// rider). No CTA — no hosted CN page exists; the PDF is the document.
// invoiceNumber names the APPLIED invoice so finance can match the
// credit to the bill it adjusts. A note that took credit back (a top-up's
// refund, creditTakenBackCents > 0) states the refund and the credit taken
// back, never that an amount was credited; the note of a lost dispute
// (returnedByBank) says the customer's bank returned it.
func renderCreditNoteHTML(customerName, creditNoteNumber, invoiceNumber string, amountCents, creditTakenBackCents int64, returnedByBank bool, currency, companyName string) (subject, contentHTML string) {
	subject = "Credit note " + creditNoteNumber + " from " + sellerName(companyName)
	var b strings.Builder
	b.WriteString(`<h1 style="margin:0 0 12px;font-size:20px;color:#111827;">Credit note issued</h1>`)
	b.WriteString(`<p style="margin:0 0 8px;color:#4b5563;">Hi ` + escape(customerName) + `,</p>`)
	b.WriteString(`<p style="margin:0 0 20px;color:#4b5563;">Credit note <strong style="color:#111827;">` + escape(creditNoteNumber) + `</strong> has been issued against invoice <strong style="color:#111827;">` + escape(invoiceNumber) + `</strong>.</p>`)
	b.WriteString(`<div style="background:#f9fafb;border-radius:8px;padding:16px 20px;margin:8px 0 16px;">`)
	for i, f := range creditNoteFigures(amountCents, creditTakenBackCents, returnedByBank, currency) {
		top := ""
		if i > 0 {
			top = "margin-top:12px;"
		}
		b.WriteString(`<div style="font-size:13px;color:#6b7280;text-transform:uppercase;letter-spacing:0.05em;` + top + `">` + escape(f.label) + `</div>`)
		b.WriteString(`<div style="font-size:24px;font-weight:600;color:#111827;margin-top:4px;font-variant-numeric:tabular-nums;">` + escape(f.amount) + `</div>`)
	}
	b.WriteString(`</div>`)
	b.WriteString(`<p style="margin:0 0 16px;color:#4b5563;">The credit note PDF is attached for your records.</p>`)
	return subject, b.String()
}
