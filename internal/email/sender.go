// Package email sends the emails that Hardcount writes to customers and to users
// of the dashboard. An email waits in email_outbox and is tried again after a
// failure.
package email

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"strings"
	"time"

	gomail "github.com/wneessen/go-mail"

	"github.com/gethardcount/hardcount/internal/config"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
)

// ErrSMTPNotConfigured is returned by every send when SMTP_HOST is not set. It
// is an error because an email that is silently dropped would look sent.
var ErrSMTPNotConfigured = errors.New("email: SMTP not configured (SMTP_HOST unset)")

// Sender sends emails over SMTP. Emails to customers have a text and an HTML
// part, with the tenant's name and logo. The password reset is plain text,
// because it goes to a user of the dashboard.
type Sender struct {
	host     string
	port     string
	username string
	password string
	from     string
	// tlsMode is how the connection is encrypted:
	//
	//   - "starttls": connect, then switch to TLS. The default, usually port
	//     587.
	//   - "implicit": TLS from the start, usually port 465.
	//   - "none": no encryption, for local development. deliver refuses it in
	//     production.
	tlsMode string
	// prodEnv is true when APP_ENV is production. deliver then refuses "none".
	prodEnv bool

	// hostedInvoiceBaseURL is where the hosted invoice page is. Without it,
	// emails have no button.
	hostedInvoiceBaseURL string

	// settings holds the tenant's name, logo, color and support link. Without
	// it, emails show none of them.
	settings SettingsReader

	// stripeReady tells whether the customer can pay online. Without it, an
	// invoice email with a pay link fails with ErrNoStripeCheck.
	stripeReady StripeReadiness
}

// StripeReadiness reports whether a tenant's Stripe key for a mode can take a
// payment, as the hosted invoice page asks before it offers Pay.
// *payment.StripeClients implements it. A failed read is an error, never "not
// connected".
type StripeReadiness interface {
	KeyStateFor(ctx context.Context, tenantID string, livemode bool) (domain.StripeKeyState, error)
}

// ErrNoStripeCheck means that no StripeReadiness is set. The email must not
// guess whether the customer can pay online.
var ErrNoStripeCheck = errors.New("email: no Stripe connection check wired")

// SettingsReader reads a tenant's settings. *tenant.SettingsStore implements
// it.
type SettingsReader interface {
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// NewSender returns a sender that is set up from the SMTP_* environment
// variables. appEnv is config.Config.Env. docs/ops/email-setup.md says how to
// run a mail server for development.
func NewSender(appEnv string) *Sender {
	// The server does not start with an unknown SMTP_TLS (config.Load). A
	// program that skips that check keeps the unknown value, and deliver
	// refuses to send with it. Never guess how to connect.
	tlsMode, err := config.ParseSMTPTLS(os.Getenv("SMTP_TLS"))
	if err != nil {
		slog.Error("smtp transport: every send will fail", "error", err)
		tlsMode = strings.TrimSpace(os.Getenv("SMTP_TLS"))
	}
	prodEnv := appEnv == "production"
	// Log the mode at start-up. An operator whose mail server has no TLS can
	// then see why sending fails.
	slog.Info("smtp transport", "tls_mode", tlsMode, "strict_starttls", tlsMode == "starttls", "prod", prodEnv)
	return &Sender{
		host:                 strings.TrimSpace(os.Getenv("SMTP_HOST")),
		port:                 envOr("SMTP_PORT", "587"),
		username:             strings.TrimSpace(os.Getenv("SMTP_USERNAME")),
		password:             strings.TrimSpace(os.Getenv("SMTP_PASSWORD")),
		from:                 envOr("SMTP_FROM", "billing@hardcount.local"),
		tlsMode:              tlsMode,
		prodEnv:              prodEnv,
		hostedInvoiceBaseURL: strings.TrimSpace(os.Getenv("HOSTED_INVOICE_BASE_URL")),
	}
}

// NewTestSender returns a sender with the given connection settings, for
// tests.
func NewTestSender(host, port, tlsMode string, prodEnv bool) *Sender {
	return &Sender{host: host, port: port, from: "test@example.com", tlsMode: tlsMode, prodEnv: prodEnv}
}

// DeliverForTest calls deliver, for tests.
func (s *Sender) DeliverForTest(ctx context.Context, to string, body []byte) error {
	return s.deliver(ctx, to, nil, body)
}

func (s *Sender) IsConfigured() bool { return s.host != "" }

// SMTPHost returns the mail server's host name, or "" when none is set.
func (s *Sender) SMTPHost() string { return s.host }

// FromAddress returns the address that emails are sent from, for Settings →
// Email.
func (s *Sender) FromAddress() string { return s.from }

// TLSMode returns starttls, implicit or none.
func (s *Sender) TLSMode() string { return s.tlsMode }

// SendTestEmail sends a short test message, for Settings → Email. It does not
// go through the outbox, so the operator sees the mail server's own answer.
func (s *Sender) SendTestEmail(ctx context.Context, to string) error {
	subject := "Hardcount test email"
	body := `This is a test email from Hardcount.

If you can read it, invoices, receipts, payment-failed emails and password
resets can be delivered from this server.

— Hardcount
`
	return s.sendPlain(ctx, to, "", subject, body)
}

// SetSettingsGetter sets where the tenant's settings are read from.
func (s *Sender) SetSettingsGetter(g SettingsReader) { s.settings = g }

// SetStripeReadiness sets the check that canPayOnline uses. The server must
// set it.
func (s *Sender) SetStripeReadiness(r StripeReadiness) { s.stripeReady = r }

// canPayOnline reports whether the hosted page will let the customer pay: the
// tenant has a Stripe key for ctx's mode that Stripe has not refused. It is
// read when the email is sent, as close as possible to the customer's click.
// If it cannot be known, the send fails and is tried again. Ask only for an
// email that links to the page.
func (s *Sender) canPayOnline(ctx context.Context, tenantID string) (bool, error) {
	if s.stripeReady == nil {
		return false, ErrNoStripeCheck
	}
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return false, err
	}
	state, err := s.stripeReady.KeyStateFor(ctx, tenantID, livemode)
	return state == domain.StripeKeyConnected, err
}

// ErrInvalidRecipient means that a To or Cc address is not one plain address
// (domain.ValidateEmail). Addresses are checked when they are saved, but an
// older version may have stored a bad one. The email is given up at once, and
// the operator has to correct the address.
var ErrInvalidRecipient = errors.New("email: recipient is not a single valid email address")

// checkRecipients checks the To address and each Cc address. The error does
// not name the address. It is stored in last_error, which stays when a
// customer's data is erased.
func checkRecipients(to string, cc []string) error {
	if _, err := domain.ValidateEmail("to", to); err != nil {
		return fmt.Errorf("%w (the To address)", ErrInvalidRecipient)
	}
	for _, a := range cc {
		if _, err := domain.ValidateEmail("cc", a); err != nil {
			return fmt.Errorf("%w (a Cc address)", ErrInvalidRecipient)
		}
	}
	return nil
}

// lookupLimit is how long reading the tenant's settings may take.
const lookupLimit = 5 * time.Second

// recipientReplyError is the mail server's refusal of a recipient (RCPT TO).
// isPermanentSMTPBounce looks only at these, because any other refusal is
// about the sender or the message.
type recipientReplyError struct{ err error }

func (e recipientReplyError) Error() string { return e.err.Error() }
func (e recipientReplyError) Unwrap() error { return e.err }

// isPermanentSMTPBounce reports whether the mail server refused the address
// itself. The email is then given up at once. Any other refusal means that the
// mail server or its settings are wrong, and the email is tried again until
// the operator has fixed that. When in doubt it says no: a wasted try costs
// less than an email given up for a wrong setting.
//
// It reads only the answer to RCPT TO, because other answers can look the
// same. SendGrid, for example, answers 550 after the message when it does not
// accept the sender.
//
// The codes that mean a bad address (RFC 5321, RFC 3463):
//
//   - 550, 551, 552 and 553.
//   - Any 5xx whose text starts with 5.1.x (address) or 5.2.x (mailbox).
//   - Never 5.7.x, even with 550 to 553. It means that the sender is not
//     allowed, and one wrong setting would otherwise give up every email.
//   - No other code: 530, 534, 535 and 538 are about the login, 521 is about
//     the server, and 554 can mean anything.
//
// The code comes from the typed reply, never from the error's text. In a text,
// an address such as "10.5.1.2:587" could pass for a status.
func isPermanentSMTPBounce(err error) bool {
	var rcpt recipientReplyError
	if !errors.As(err, &rcpt) {
		return false
	}
	var reply *textproto.Error
	if !errors.As(rcpt.err, &reply) {
		return false
	}
	// A 4xx answer is temporary, even when its text quotes a 5.x.x status.
	if reply.Code < 500 || reply.Code > 599 {
		return false
	}
	var class, subject, detail int
	if n, _ := fmt.Sscanf(reply.Msg, "%d.%d.%d", &class, &subject, &detail); n == 3 && class == 5 {
		switch subject {
		case 1, 2:
			return true
		case 7:
			return false
		}
	}
	// Only these codes are about the recipient.
	if reply.Code >= 550 && reply.Code <= 553 {
		return true
	}
	return false
}

// brandingFor returns the tenant's name, logo, color and support link. When
// they cannot be read it returns none, and the email names no seller. ctx must
// carry the mode.
func (s *Sender) brandingFor(ctx context.Context, tenantID string) Branding {
	if s.settings == nil || tenantID == "" {
		return Branding{}
	}
	// Do not let a slow read hold up the send.
	ctx, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	ts, err := s.settings.Get(ctx, tenantID)
	if err != nil {
		if !errors.Is(err, errs.ErrNotFound) {
			slog.WarnContext(ctx, "email: branding lookup failed, sending without branding",
				"tenant_id", tenantID, "error", err)
		}
		return Branding{}
	}
	return Branding{
		CompanyName: ts.CompanyName,
		LogoURL:     ts.LogoURL,
		BrandColor:  ts.BrandColor,
		SupportURL:  ts.SupportURL,
	}
}

// hostedInvoiceURL returns the link to the hosted invoice page, or "" without
// a token or a base URL. The email then has no button.
func (s *Sender) hostedInvoiceURL(publicToken string) string {
	if publicToken == "" || s.hostedInvoiceBaseURL == "" {
		return ""
	}
	link, err := weblink.Build(s.hostedInvoiceBaseURL, nil, "invoice", publicToken)
	if err != nil {
		// The server does not start with an invalid HOSTED_INVOICE_BASE_URL,
		// so only a program that skipped that check gets here. Send the email
		// without the link.
		slog.Error("hosted invoice link not built", "error", err)
		return ""
	}
	return link
}

// ---- Emails to customers (text and HTML) ----

// SendInvoice sends an invoice with its PDF. Without publicToken it has no
// link. ctx must carry the mode.
//
// It offers "View & pay" only when the hosted page will offer Pay: the invoice
// is owed, is not written off, is not paid from credit, and Stripe is
// connected. Stripe is asked last, and only if the rest holds, so a failed
// read cannot hold up an email that does not need it.
func (s *Sender) SendInvoice(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, totalCents int64, currency string, pdfBytes []byte, publicToken string, writtenOff, paidFromCredit bool) error {
	brand := s.brandingFor(ctx, tenantID)
	hostedURL := s.hostedInvoiceURL(publicToken)
	amount := formatAmount(totalCents, currency)
	zeroDue := totalCents == 0

	payOnline := false
	if hostedURL != "" && !zeroDue && !writtenOff && !paidFromCredit {
		var err error
		if payOnline, err = s.canPayOnline(ctx, tenantID); err != nil {
			return fmt.Errorf("invoice email: read the Stripe connection: %w", err)
		}
	}

	subject, contentHTML, ctaURL, ctaLabel := renderInvoiceHTML(customerName, invoiceNumber, amount, hostedURL, zeroDue, writtenOff, paidFromCredit, payOnline)
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML),
		CTAURL:  ctaURL, CTALabel: ctaLabel,
	})
	if err != nil {
		return fmt.Errorf("render invoice html: %w", err)
	}
	textBody := invoiceTextBody(customerName, invoiceNumber, amount, currency, hostedURL, zeroDue, writtenOff, paidFromCredit, payOnline)

	return s.sendRich(ctx, richMessage{
		TenantID:       tenantID,
		To:             to,
		Cc:             cc,
		Subject:        subject,
		TextBody:       textBody,
		HTMLBody:       htmlBody,
		FromName:       brand.CompanyName,
		AttachmentName: invoiceNumber + ".pdf",
		AttachmentData: pdfBytes,
	})
}

// SendTopupOffer sends the link to buy prepaid credit. pay is what the
// customer pays, and credit what they get. It has no PDF, because a top-up has
// no document until it is paid.
func (s *Sender) SendTopupOffer(ctx context.Context, tenantID, to string, cc []string, customerName string, pay domain.TopupPay, credit domain.TopupCredit, currency, publicToken string) error {
	brand := s.brandingFor(ctx, tenantID)
	hostedURL := s.hostedInvoiceURL(publicToken)

	subject, contentHTML, ctaURL, ctaLabel := renderTopupOfferHTML(customerName, brand.CompanyName, pay, credit, currency, hostedURL)
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML), CTAURL: ctaURL, CTALabel: ctaLabel,
	})
	if err != nil {
		return fmt.Errorf("render topup offer html: %w", err)
	}
	textBody := topupOfferTextBody(customerName, brand.CompanyName, pay, credit, currency, hostedURL)

	return s.sendRich(ctx, richMessage{
		TenantID: tenantID, To: to, Cc: cc, Subject: subject,
		TextBody: textBody, HTMLBody: htmlBody, FromName: brand.CompanyName,
	})
}

// SendPaymentReceipt sends a receipt. credit is set only for a top-up, whose
// receipt also says what credit was added.
func (s *Sender) SendPaymentReceipt(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, amountCents int64, currency, publicToken string, credit *domain.TopupCredit) error {
	brand := s.brandingFor(ctx, tenantID)
	hostedURL := s.hostedInvoiceURL(publicToken)
	amount := formatAmount(amountCents, currency)
	creditLines := topupReceiptLines(credit, currency)

	subject, contentHTML, ctaURL, ctaLabel := renderReceiptHTML(customerName, invoiceNumber, amount, hostedURL, creditLines)
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML), CTAURL: ctaURL, CTALabel: ctaLabel,
	})
	if err != nil {
		return fmt.Errorf("render receipt html: %w", err)
	}
	textBody := receiptTextBody(customerName, invoiceNumber, amount, hostedURL, creditLines)

	return s.sendRich(ctx, richMessage{
		TenantID: tenantID, To: to, Cc: cc, Subject: subject,
		TextBody: textBody, HTMLBody: htmlBody, FromName: brand.CompanyName,
	})
}

// SendPaymentFailed tells a customer that a charge failed. With
// DeclineAskConfirm it asks them to confirm the payment instead, because
// nothing was declined.
func (s *Sender) SendPaymentFailed(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber, reason, publicToken string, ask domain.DeclineAsk) error {
	brand := s.brandingFor(ctx, tenantID)
	hostedURL := s.hostedInvoiceURL(publicToken)

	subject, contentHTML, ctaURL, ctaLabel := renderPaymentFailedHTML(customerName, invoiceNumber, reason, hostedURL)
	textBody := paymentFailedTextBody(customerName, invoiceNumber, reason, hostedURL)
	if ask == domain.DeclineAskConfirm {
		subject, contentHTML, ctaURL, ctaLabel = renderConfirmPaymentHTML(customerName, invoiceNumber, hostedURL)
		textBody = confirmPaymentTextBody(customerName, invoiceNumber, hostedURL)
	}
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML), CTAURL: ctaURL, CTALabel: ctaLabel,
	})
	if err != nil {
		return fmt.Errorf("render payment failed html: %w", err)
	}

	return s.sendRich(ctx, richMessage{
		TenantID: tenantID, To: to, Cc: cc, Subject: subject,
		TextBody: textBody, HTMLBody: htmlBody, FromName: brand.CompanyName,
	})
}

// SendPaymentSetupLink asks a customer to add a payment method, when an
// operator sends it from the customer page. operatorNote is what the operator
// wrote, or empty.
func (s *Sender) SendPaymentSetupLink(ctx context.Context, tenantID, to, customerName, operatorNote, setupURL string) error {
	// The text says "use the secure link below". Refuse to send it without
	// one.
	if setupURL == "" {
		return fmt.Errorf("setup_url required: refusing to send payment-setup email with no link")
	}
	brand := s.brandingFor(ctx, tenantID)

	subject, contentHTML, ctaURL, ctaLabel := renderPaymentSetupLinkHTML(paymentSetupLinkContext{
		CustomerName: customerName,
		OperatorNote: operatorNote,
		SetupURL:     setupURL,
	})
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML), CTAURL: ctaURL, CTALabel: ctaLabel,
	})
	if err != nil {
		return fmt.Errorf("render payment setup link html: %w", err)
	}
	textBody := paymentSetupLinkTextBody(customerName, operatorNote, setupURL)

	return s.sendRich(ctx, richMessage{
		TenantID: tenantID, To: to, Subject: subject,
		TextBody: textBody, HTMLBody: htmlBody, FromName: brand.CompanyName,
	})
}

// SendCreditNote sends a credit note's PDF. invoiceNumber is the invoice that
// the note is for. revokedCreditCents is the credit that a refund of a top-up
// took back, or 0. returnedByBank is true for a dispute that the customer's
// bank won. There is no link, because a credit note has no hosted page.
func (s *Sender) SendCreditNote(ctx context.Context, tenantID, to string, cc []string, customerName, creditNoteNumber, invoiceNumber string, amountCents, revokedCreditCents int64, returnedByBank bool, currency string, pdfBytes []byte) error {
	brand := s.brandingFor(ctx, tenantID)
	subject, contentHTML := renderCreditNoteHTML(customerName, creditNoteNumber, invoiceNumber, amountCents, revokedCreditCents, returnedByBank, currency, brand.CompanyName)
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML),
	})
	if err != nil {
		return fmt.Errorf("render credit note html: %w", err)
	}
	textBody := creditNoteTextBody(customerName, creditNoteNumber, invoiceNumber, amountCents, revokedCreditCents, returnedByBank, currency)

	return s.sendRich(ctx, richMessage{
		TenantID: tenantID, To: to, Cc: cc, Subject: subject,
		TextBody: textBody, HTMLBody: htmlBody, FromName: brand.CompanyName,
		AttachmentName: creditNoteNumber + ".pdf",
		AttachmentData: pdfBytes,
	})
}

// ---- Emails to users of the dashboard (plain text) ----

func (s *Sender) SendPasswordReset(ctx context.Context, tenantID, to, displayName, resetURL string) error {
	if resetURL == "" {
		return fmt.Errorf("reset_url required: refusing to send password-reset email with no link")
	}
	subject := "Reset your Hardcount password"
	body := fmt.Sprintf(`Hi %s,

We received a request to reset the password on your Hardcount account. Use the link below within the next hour to choose a new one:

%s

If you didn't request this, you can safely ignore this email — your current password keeps working, and nobody can sign in without the link.

— Hardcount
`, displayName, resetURL)
	return s.sendPlain(ctx, to, "", subject, body)
}

// ---- The text part of each email ----

func invoiceTextBody(customerName, invoiceNumber, amount, currency, hostedURL string, zeroDue, writtenOff, paidFromCredit, payOnline bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n", customerName)
	if zeroDue {
		// Nothing is owed, so do not ask for a payment.
		fmt.Fprintf(&b, "Invoice %s is ready. It is settled — no payment is needed.\n\n", invoiceNumber)
		if hostedURL != "" {
			fmt.Fprintf(&b, "View online: %s\n\n", hostedURL)
		}
	} else if writtenOff {
		// The hosted page has no Pay button for a written-off invoice.
		fmt.Fprintf(&b, "Invoice %s is now available.\n\nAmount due: %s\nCurrency: %s\n\n%s\n\n", invoiceNumber, amount, strings.ToUpper(currency), closedForOnlinePayment)
		if hostedURL != "" {
			fmt.Fprintf(&b, "View online: %s\n\n", hostedURL)
		}
	} else if paidFromCredit {
		// The hosted page has no Pay button for a usage invoice.
		fmt.Fprintf(&b, "Invoice %s is ready.\n\nAmount due: %s\nCurrency: %s\n\n%s\n\n", invoiceNumber, amount, strings.ToUpper(currency), paidFromCreditCopy)
		if hostedURL != "" {
			fmt.Fprintf(&b, "View online: %s\n\n", hostedURL)
		}
	} else {
		fmt.Fprintf(&b, "Invoice %s is ready.\n\nAmount due: %s\nCurrency: %s\n\n", invoiceNumber, amount, strings.ToUpper(currency))
		switch {
		case hostedURL != "" && payOnline:
			fmt.Fprintf(&b, "View or pay online: %s\n\n", hostedURL)
		case hostedURL != "":
			// Without Stripe, the hosted page has no Pay button.
			fmt.Fprintf(&b, "%s\n\nView online: %s\n\n", payAsArranged, hostedURL)
		}
	}
	b.WriteString("The invoice PDF is attached for your records.\n")
	return b.String()
}

// topupOfferTextBody is the text part of renderTopupOfferHTML.
func topupOfferTextBody(customerName, companyName string, pay domain.TopupPay, credit domain.TopupCredit, currency, hostedURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n%s\n\n", customerName, strings.Join(topupOfferCopy(companyName, pay, credit, currency), "\n\n"))
	if hostedURL != "" {
		fmt.Fprintf(&b, "Buy credit: %s\n", hostedURL)
	}
	return b.String()
}

func receiptTextBody(customerName, invoiceNumber, amount, hostedURL string, creditLines []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\nThanks — we received your payment of %s for invoice %s.\n\n", customerName, amount, invoiceNumber)
	if len(creditLines) > 0 {
		fmt.Fprintf(&b, "%s\n\n", strings.Join(creditLines, "\n"))
	}
	if hostedURL != "" {
		fmt.Fprintf(&b, "View receipt: %s\n", hostedURL)
	}
	return b.String()
}

// confirmPaymentTextBody is the text part of renderConfirmPaymentHTML.
func confirmPaymentTextBody(customerName, invoiceNumber, hostedURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n", customerName)
	fmt.Fprintf(&b, "%s\n%s\n\n", confirmPaymentSentence(invoiceNumber), confirmPaymentAsk(hostedURL != ""))
	if hostedURL != "" {
		fmt.Fprintf(&b, "Pay invoice: %s\n", hostedURL)
	}
	return b.String()
}

func paymentFailedTextBody(customerName, invoiceNumber, reason, hostedURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\nWe couldn't process payment for invoice %s.\n", customerName, invoiceNumber)
	if strings.TrimSpace(reason) != "" {
		fmt.Fprintf(&b, "Reason: %s\n", reason)
	}
	if hostedURL != "" {
		fmt.Fprintf(&b, "\nPay invoice: %s\n", hostedURL)
	}
	return b.String()
}

func paymentSetupLinkTextBody(customerName, operatorNote, setupURL string) string {
	intro := operatorNote
	if intro == "" {
		intro = "Please add a payment method on file so we can process your billing. Use the secure link below — your card details go directly to our payment processor and never touch our servers."
	}
	return fmt.Sprintf(`Hi %s,

%s

%s

The link expires in 24 hours and can only be used once.
`, customerName, intro, setupURL)
}

// ---- Sending ----

// richMessage is an email with a text and an HTML part, and a PDF if
// AttachmentData is set.
type richMessage struct {
	TenantID string
	To       string
	// Cc is the customer's other billing addresses. Everyone sees them in the
	// email. An email that carries a secret link has no cc parameter.
	Cc             []string
	Subject        string
	TextBody       string
	HTMLBody       string
	FromName       string
	AttachmentName string
	AttachmentData []byte
}

func (s *Sender) sendRich(ctx context.Context, msg richMessage) error {
	if !s.IsConfigured() {
		return ErrSMTPNotConfigured
	}
	if err := checkRecipients(msg.To, msg.Cc); err != nil {
		return err
	}
	cc := msg.Cc

	body, err := s.buildRich(msg, cc)
	if err != nil {
		return fmt.Errorf("build email: %w", err)
	}
	if err := s.deliver(ctx, msg.To, cc, body); err != nil {
		slog.ErrorContext(ctx, "send email failed", "to", msg.To, "subject", msg.Subject, "error", err)
		return fmt.Errorf("send email: %w", err)
	}
	slog.InfoContext(ctx, "email sent", "to", msg.To, "cc_count", len(cc), "subject", msg.Subject, "html", true)
	return nil
}

// deliver sends a finished message over SMTP:
//
//   - Connecting takes at most 10 s. All that follows takes at most 30 s, or
//     what is left of ctx.
//   - "starttls" fails when the server does not offer STARTTLS. Otherwise
//     someone between the two could remove the offer, and the email would go
//     out unencrypted.
//   - "none" is refused in production.
//   - It logs in only when a user or password is set and the server offers a
//     login, because test mail servers offer none.
//
// If the server refuses the To address, that is an error. If it refuses a Cc
// address, that address is dropped with a warning and the others still get the
// email. An error for it would make the outbox send the whole email again, or
// give it up. If the connection fails at a Cc address, the send is an error;
// nothing has been sent by then, so trying again is safe.
func (s *Sender) deliver(ctx context.Context, to string, cc []string, body []byte) error {
	switch s.tlsMode {
	case "starttls", "implicit", "none":
	default:
		// An unknown mode would connect without encryption below, so refuse
		// it.
		return fmt.Errorf("SMTP_TLS=%q is not a transport (starttls, implicit or none), so nothing was sent", s.tlsMode)
	}
	if s.tlsMode == "none" && s.prodEnv {
		return fmt.Errorf("SMTP_TLS=none is forbidden in production — use starttls or implicit")
	}
	addr := fmt.Sprintf("%s:%s", s.host, s.port)

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var conn net.Conn
	var err error
	if s.tlsMode == "implicit" {
		// TLS from the start, usually port 465.
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: &tls.Config{ServerName: s.host}}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp dial (%s): %w", s.tlsMode, err)
	}

	// Limit the whole exchange to 30 s, or to what is left of ctx.
	deadline := time.Now().Add(30 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)

	// Close the connection in any case. Quit returns before it closes when the
	// server no longer answers, and the connection would stay open. Closing
	// twice does no harm.
	defer func() { _ = conn.Close() }()
	c, err := smtp.NewClient(conn, s.host)
	if err != nil {
		return fmt.Errorf("smtp client: %w", err)
	}
	defer func() { _ = c.Quit() }()

	if s.tlsMode == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return fmt.Errorf("smtp server %s does not advertise STARTTLS (strict mode) — for local no-TLS sandboxes set SMTP_TLS=none explicitly", s.host)
		}
		if err := c.StartTLS(&tls.Config{ServerName: s.host}); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
	}

	if s.username != "" || s.password != "" {
		if ok, _ := c.Extension("AUTH"); ok {
			if err := c.Auth(smtp.PlainAuth("", s.username, s.password, s.host)); err != nil {
				return fmt.Errorf("smtp auth: %w", err)
			}
		}
	}
	if err := c.Mail(s.from); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	// Only this step's refusal can mean a bad address (isPermanentSMTPBounce).
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("smtp rcpt to: %w", recipientReplyError{err})
	}
	for _, addr := range cc {
		if err := c.Rcpt(addr); err != nil {
			var proto *textproto.Error
			if errors.As(err, &proto) {
				// The server refused this one address. The others still get
				// the email.
				slog.WarnContext(ctx, "smtp rcpt rejected for cc recipient — dropped from this send",
					"cc", addr, "code", proto.Code, "error", err)
				continue
			}
			// The connection failed. Nothing has been sent, so the outbox can
			// safely try again.
			return fmt.Errorf("smtp rcpt cc: %w", err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err := w.Write(body); err != nil {
		_ = w.Close()
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp data close: %w", err)
	}
	return nil
}

// sendPlain sends an email that has only text.
func (s *Sender) sendPlain(ctx context.Context, to, fromName, subject, body string) error {
	if !s.IsConfigured() {
		return ErrSMTPNotConfigured
	}
	if err := checkRecipients(to, nil); err != nil {
		return err
	}
	msg, err := s.buildPlain(to, fromName, subject, body)
	if err != nil {
		return fmt.Errorf("build email: %w", err)
	}
	if err := s.deliver(ctx, to, nil, msg); err != nil {
		slog.ErrorContext(ctx, "send email failed", "to", to, "subject", subject, "error", err)
		return fmt.Errorf("send email: %w", err)
	}
	slog.InfoContext(ctx, "email sent", "to", to, "subject", subject, "html", false)
	return nil
}

// ---- Building the message ----
//
// go-mail builds the message. It sets the Date and Message-ID headers, which
// the standard asks for, and breaks long lines, which SMTP limits to 1,000
// bytes.

// buildRich builds a message with a text and an HTML part, and the PDF if
// there is one.
func (s *Sender) buildRich(msg richMessage, cc []string) ([]byte, error) {
	m, err := s.newMessage(msg.FromName, msg.To, cc, msg.Subject)
	if err != nil {
		return nil, err
	}
	m.SetBodyString(gomail.TypeTextPlain, msg.TextBody)
	m.AddAlternativeString(gomail.TypeTextHTML, msg.HTMLBody)
	if len(msg.AttachmentData) > 0 {
		m.AttachReadSeeker(msg.AttachmentName, bytes.NewReader(msg.AttachmentData),
			gomail.WithFileContentType("application/pdf"))
	}
	return writeMessage(m)
}

// buildPlain builds a message that has only text.
func (s *Sender) buildPlain(to, fromName, subject, body string) ([]byte, error) {
	m, err := s.newMessage(fromName, to, nil, subject)
	if err != nil {
		return nil, err
	}
	m.SetBodyString(gomail.TypeTextPlain, body)
	return writeMessage(m)
}

// newMessage sets the headers that every email has.
//
// Names and addresses go in as net/mail values, because go-mail's FromFormat
// would garble a name with quotes or backslashes. net/mail encodes the name,
// so a line break in it cannot start another header. It does not encode the
// address, so an address with a control character is refused here.
//
// The Message-ID is random and on the domain of SMTP_FROM, which the operator
// sets up SPF and DKIM for. go-mail adds the Date header itself.
func (s *Sender) newMessage(fromName, to string, cc []string, subject string) (*gomail.Msg, error) {
	for _, addr := range append([]string{s.from, to}, cc...) {
		if strings.IndexFunc(addr, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return nil, fmt.Errorf("email address %q contains a control character", addr)
		}
	}
	m := gomail.NewMsg(gomail.WithNoDefaultUserAgent())
	m.FromMailAddress(&mail.Address{Name: fromName, Address: s.from})
	m.ToMailAddress(&mail.Address{Address: to})
	if len(cc) > 0 {
		// One Cc header with every address.
		addrs := make([]*mail.Address, len(cc))
		for i, a := range cc {
			addrs[i] = &mail.Address{Address: a}
		}
		m.CcMailAddress(addrs...)
	}
	m.Subject(subject)
	m.SetMessageIDWithValue(rand.Text() + "@" + s.from[strings.LastIndex(s.from, "@")+1:])
	return m, nil
}

func writeMessage(m *gomail.Msg) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := m.WriteTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---- Helpers ----

func formatAmount(cents int64, currency string) string {
	return fmt.Sprintf("%s %d.%02d", strings.ToUpper(currency), cents/100, cents%100)
}

func envOr(key, fallback string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	return v
}

func creditNoteTextBody(customerName, creditNoteNumber, invoiceNumber string, amountCents, revokedCreditCents int64, returnedByBank bool, currency string) string {
	var figures strings.Builder
	for _, f := range creditNoteFigures(amountCents, revokedCreditCents, returnedByBank, currency) {
		figures.WriteString(f.label + ": " + f.amount + "\n")
	}
	return fmt.Sprintf(`Hi %s,

Credit note %s has been issued against invoice %s.

%s
The credit note PDF is attached for your records.
`, customerName, creditNoteNumber, invoiceNumber, figures.String())
}

type creditNoteFigure struct{ label, amount string }

// creditNoteFigures returns the amounts that a credit note's email names. A
// note that took credit back refunds its total for that credit. The note of a
// dispute that the bank won says that the bank returned it. Any other note
// credits it. The email does not say whether the card refund has arrived,
// because that can change after it is sent. The PDF says so.
func creditNoteFigures(amountCents, revokedCreditCents int64, returnedByBank bool, currency string) []creditNoteFigure {
	if returnedByBank {
		figures := []creditNoteFigure{{"Returned by your bank in a dispute", formatAmount(amountCents, currency)}}
		if revokedCreditCents > 0 {
			figures = append(figures, creditNoteFigure{"Credit removed", formatAmount(revokedCreditCents, currency)})
		}
		return figures
	}
	if revokedCreditCents > 0 {
		return []creditNoteFigure{
			{"Refund", formatAmount(amountCents, currency)},
			{"Credit removed", formatAmount(revokedCreditCents, currency)},
		}
	}
	return []creditNoteFigure{{"Amount credited", formatAmount(amountCents, currency)}}
}
