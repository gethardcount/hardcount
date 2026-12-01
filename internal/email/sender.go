package email

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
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
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
)

// ErrSMTPNotConfigured is returned by every send path when SMTP_HOST
// (and creds) are not set. We surface a real error rather than silently
// pretending success — operator-visible failures beat invisible drops.
// Local dev is expected to run MailHog or similar; the path "no SMTP
// at all" is treated as a misconfiguration, not a graceful mode.
var ErrSMTPNotConfigured = errors.New("email: SMTP not configured (SMTP_HOST unset)")

// Sender sends emails via SMTP. If SMTP is not configured, every send
// returns ErrSMTPNotConfigured — callers must treat that as a real
// failure, not a silent drop. Local dev should run MailHog or set
// SMTP_HOST to a real relay.
//
// Customer-facing emails render as multipart/alternative (text + HTML)
// with tenant-branded chrome pulled via SettingsGetter. Operator emails
// (password reset, member invite) stay plain text —
// they carry security-sensitive tokens and have no tenant branding
// context to begin with.
type Sender struct {
	host     string
	port     string
	username string
	password string
	from     string
	// tlsMode controls the transport security model:
	//   "starttls" — connect plain, upgrade with STARTTLS (port 587).
	//                Default; works with SendGrid, Postmark, Mailgun,
	//                AWS SES port 587.
	//   "implicit" — TLS-from-the-handshake (port 465). Required by
	//                AWS SES port 465 and a few legacy providers.
	//   "none"     — plain SMTP, no TLS. ONLY for local dev with a
	//                tool like Mailpit/MailHog. deliver() rejects this
	//                mode when APP_ENV=production (fail-loud at send).
	tlsMode string
	// prodEnv gates the tlsMode=none rejection (APP_ENV=production).
	prodEnv bool

	// hostedInvoiceBaseURL controls where email CTAs point for the
	// Stripe-parity hosted invoice page (T0-17). When unset, emails
	// still render branded HTML but without the pay/view CTA button.
	hostedInvoiceBaseURL string

	// settings, when non-nil, is consulted on every customer-facing
	// send to fetch the tenant's branding (logo, brand color, company
	// name, support URL, from-name). Nil => no branding: no logo, no
	// seller name.
	settings SettingsGetter

	// bounceReporter, when non-nil, is called on SMTP permanent-failure
	// (5xx) errors so the partner's customer row flips to email_status=
	// 'bounced'. Nil means bounces are still logged but not persisted —
	// acceptable in tests and standalone contexts.
	bounceReporter BounceReporter
	suppression    RecipientSuppressionChecker

	// stripeReady answers whether the customer can pay an invoice online,
	// for the invoice and escalation emails' copy and button. Required:
	// without it those sends fail with ErrNoStripeCheck.
	stripeReady StripeReadiness
}

// StripeReadiness reports whether a tenant has Stripe connected for a mode:
// the check the hosted invoice page makes before it offers Pay. Implemented
// by *payment.StripeClients (HasFor), the same reader the auto-charge
// collector and the dunning retrier use. A read error is an error, never
// "not connected".
type StripeReadiness interface {
	HasFor(ctx context.Context, tenantID string, livemode bool) (bool, error)
}

// ErrNoStripeCheck is the send error when no StripeReadiness is wired. An
// email that would offer to pay online does not guess whether the hosted
// page can take the payment.
var ErrNoStripeCheck = errors.New("email: no Stripe connection check wired")

// SettingsGetter resolves a tenantID to the tenant's public-facing
// settings. Satisfied by *tenant.SettingsStore at runtime; unit tests
// pass a fake.
type SettingsGetter interface {
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// BounceReporter is the callback the Sender invokes when SMTP rejects a
// send with a permanent-failure (5xx) code. The router-side adapter
// resolves email → customer via the blind index and calls
// customer.MarkEmailBounced. Kept behind an interface so the email
// package doesn't import customer.
//
// Called synchronously from the SMTP send path; implementations should
// bound their own latency so a bounce doesn't stall the outbox worker.
type BounceReporter interface {
	ReportBounce(ctx context.Context, tenantID, email, reason string)
}

// RecipientSuppressionChecker reports whether the (tenant, email) is
// known-bounced or known-complained — in which case we soft-skip the
// send instead of pounding a dead inbox. Implementation looks up the
// customer row via email blind index and checks email_status. Wired
// via SetSuppressionChecker on both Sender and OutboxSender so the
// gate covers both direct-SMTP and outbox paths.
//
// A failed check lets the send go ahead: failing closed would block every
// outbound send when the lookup fails. On a transaction it fails the email
// (OutboxSender.enqueueTx), since the failed statement aborted it.
type RecipientSuppressionChecker interface {
	IsSuppressed(ctx context.Context, tenantID, email string) (suppressed bool, reason string, err error)
	// IsSuppressedTx is IsSuppressed on the caller's transaction, for an email
	// enqueued on one: a read on another connection would wait for the pool
	// while the transaction holds its locks and its connection.
	IsSuppressedTx(ctx context.Context, tx *sql.Tx, tenantID, email string) (suppressed bool, reason string, err error)
}

// NewSender creates an email sender from environment variables. When
// SMTP_HOST is unset every send returns ErrSMTPNotConfigured —
// `make dev` should run MailHog (docs/ops/email-setup.md) so the
// dev path exercises the same error contract as production. appEnv is
// config.Config.Env.
func NewSender(appEnv string) *Sender {
	// config.Load refuses to start on an unknown SMTP_TLS, so in the server
	// the mode is one of the three. A caller that skipped Load keeps the
	// value it set, and deliver refuses to send with it: an unknown mode
	// must never become a guessed transport.
	tlsMode, err := config.ParseSMTPTLS(os.Getenv("SMTP_TLS"))
	if err != nil {
		slog.Error("smtp transport: every send will fail", "error", err)
		tlsMode = strings.TrimSpace(os.Getenv("SMTP_TLS"))
	}
	prodEnv := appEnv == "production"
	// One line of boot-time truth about the transport mode: strict
	// STARTTLS is the default, and a stale env pointing at a no-TLS
	// sandbox will now fail loudly at send — this log is how the
	// operator self-diagnoses that flip (P5 rollout rider).
	slog.Info("smtp transport", "mode", tlsMode, "strict_starttls", tlsMode == "starttls", "prod", prodEnv)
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

// NewTestSender builds a Sender with explicit transport parameters —
// test-only constructor (production always goes through NewSender's
// env resolution) used to exercise deliver()'s strict-STARTTLS and
// prod-none refusals against local fake servers.
func NewTestSender(host, port, tlsMode string, prodEnv bool) *Sender {
	return &Sender{host: host, port: port, from: "test@example.com", tlsMode: tlsMode, prodEnv: prodEnv}
}

// DeliverForTest exposes deliver() to tests in this module.
func (s *Sender) DeliverForTest(ctx context.Context, to string, body []byte) error {
	return s.deliver(ctx, "", to, nil, body)
}

func (s *Sender) IsConfigured() bool { return s.host != "" }

// SMTPHost returns the configured SMTP relay host (no port) for
// startup-log diagnostics. Empty string when unconfigured. Only the
// host name is exposed — never the credentials.
func (s *Sender) SMTPHost() string { return s.host }

// FromAddress returns the SMTP_FROM envelope address (or its default), for
// the read-only Settings → Email status. Not a secret.
func (s *Sender) FromAddress() string { return s.from }

// TLSMode returns the transport mode: starttls, implicit or none.
func (s *Sender) TLSMode() string { return s.tlsMode }

// SendTestEmail sends a short plain-text message straight over SMTP (not
// through the outbox), so the operator who asked sees the server's real
// answer: ErrSMTPNotConfigured, a refused login, a dial timeout, or success.
// Used only by Settings → Email "Send test email", which addresses it to the
// signed-in member's own email.
func (s *Sender) SendTestEmail(ctx context.Context, tenantID, to string) error {
	subject := "Hardcount test email"
	body := `This is a test email from Hardcount.

If you can read it, invoices, receipts, payment reminders, password resets
and team invites can be delivered from this server.

— Hardcount
`
	return s.sendPlain(ctx, tenantID, to, "", subject, body)
}

// SetSettingsGetter wires the tenant settings store so Send* methods can
// look up branding per email. Called from wire.go; optional for tests.
func (s *Sender) SetSettingsGetter(g SettingsGetter) { s.settings = g }

// SetBounceReporter wires the bounce-capture callback. Router-side
// adapter resolves email → customer ID → customer.MarkEmailBounced.
func (s *Sender) SetBounceReporter(r BounceReporter) { s.bounceReporter = r }

// SetSuppressionChecker wires the recipient-suppression gate. Without
// it, the Sender skips the check and always attempts SMTP — same
// behavior as before this gate existed (back-compat for tests).
func (s *Sender) SetSuppressionChecker(c RecipientSuppressionChecker) { s.suppression = c }

// SetStripeReadiness wires the check behind the invoice and escalation
// emails' pay wording (canPayOnline). Required in the server.
func (s *Sender) SetStripeReadiness(r StripeReadiness) { s.stripeReady = r }

// canPayOnline reports whether the customer can pay tenantID's invoice on the
// hosted page: Stripe is connected for the mode on ctx. Callers ask only when
// the email has a hosted link, so HOSTED_INVOICE_BASE_URL, the page's other
// condition, is already set. The dispatcher pins
// the outbox row's mode on ctx, which is the invoice's. It is read when the
// email is rendered, the moment closest to the customer's click. A missing
// check, a ctx with no mode, or a failed read is an error: the send fails and
// the outbox retries the row.
func (s *Sender) canPayOnline(ctx context.Context, tenantID string) (bool, error) {
	if s.stripeReady == nil {
		return false, ErrNoStripeCheck
	}
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return false, err
	}
	return s.stripeReady.HasFor(ctx, tenantID, live)
}

// checkSuppression returns true if the send should be soft-skipped.
// Logs the skip at INFO so operators can see it in `make dev` output.
// Errors from the checker fail-open (proceed with the send) so a flaky
// lookup doesn't block all outbound mail. ErrRecipientSuppressed is
// returned to the caller so producers can distinguish "skipped" from
// "delivered" if they care; most callers swallow it.
var ErrRecipientSuppressed = errors.New("email: recipient suppressed (bounced or complained)")

// ErrInvalidRecipient marks a send whose To or Cc address is not one bare
// address (domain.ValidateEmail). Every entry point has refused such an
// address since 2026-10-18, but addresses stored before are not rewritten,
// so the sender checks again: the send fails before any SMTP traffic,
// IsPermanentSendError moves the outbox row to failed at once, and no
// bounce is recorded. The operator fixes the address and sends again.
var ErrInvalidRecipient = errors.New("email: recipient is not a single valid email address")

// checkRecipients applies domain.ValidateEmail to the To address and each
// Cc address. The error names no address: it is stored as the outbox row's
// last_error, which erasure does not scrub.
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

// lookupLimit bounds one database read of a send: suppression, branding.
const lookupLimit = 5 * time.Second

func (s *Sender) checkSuppression(ctx context.Context, tenantID, to string) error {
	if s.suppression == nil || tenantID == "" || to == "" {
		return nil
	}
	// Bounded: this DB lookup is part of the outbox per-row budget —
	// unbounded it invalidated the whole lease arithmetic (P5 panel).
	supCtx, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	suppressed, reason, err := s.suppression.IsSuppressed(supCtx, tenantID, to)
	if err != nil {
		// Fail-open: log + proceed. A bouncing-recipient lookup that
		// errors out shouldn't block legitimate sends to other addresses.
		slog.Warn("email suppression check failed; proceeding with send",
			"tenant_id", tenantID, "to", to, "error", err)
		return nil
	}
	if suppressed {
		slog.Info("email suppressed — recipient is bounced or complained",
			"tenant_id", tenantID, "to", to, "reason", reason)
		return ErrRecipientSuppressed
	}
	return nil
}

// recipientReplyError marks the server's answer to RCPT TO, the one SMTP
// step that names a recipient. deliver wraps that step's error in it; a
// refusal at any other step is about the sender or the message, and
// isPermanentSMTPBounce never reads it as the customer's bounce.
type recipientReplyError struct{ err error }

func (e recipientReplyError) Error() string { return e.err.Error() }
func (e recipientReplyError) Unwrap() error { return e.err }

// isPermanentSMTPBounce checks an SMTP send error for a
// recipient-rejection permanent-failure reply — the recipient address
// itself is bad, so flagging the customer's email as bounced is the
// correct response. Sender-side 5xx codes (authentication failure,
// policy reject, server refusal) are explicitly excluded: those mean
// MY side has a problem, not the recipient's, and flipping the
// customer to bounced would block future legitimate sends as soon as
// the operator fixes their config.
//
// Only the reply to RCPT TO can be a bounce. A refusal after MAIL FROM or
// after the message is about the sender or the message, whatever its
// code: SendGrid answers an unverified sender after the message with
// "550 The from address does not match a verified Sender Identity.", no
// status code, and a 5.1.x status after MAIL FROM (553 5.1.8, the sender's
// domain does not exist) names the sender's address. Read as bounces they
// dead-lettered the email at once and marked every customer bounced, so
// no relay-broken alert fired and fixing the relay did not unblock them.
//
// Classification of the RCPT TO reply, per RFC 5321 + RFC 3463:
//
//	Basic 5xx codes that ARE recipient bounces:
//	  550 - mailbox unavailable / no such user
//	  551 - user not local (rare)
//	  552 - storage quota exceeded
//	  553 - mailbox name not allowed
//
//	Basic 5xx codes that are NOT recipient bounces (sender/server):
//	  521 - server doesn't accept mail
//	  530 - access denied / auth required
//	  534 - auth too weak
//	  535 - authentication failed  (Postmark token mismatch lands here)
//	  538 - encryption required
//	  554 - transaction failed (ambiguous; conservatively excluded)
//
//	Enhanced status (X.Y.Z) at the start of the reply text:
//	  5.1.x - addressing (recipient)   → bounce on any 5xx code
//	  5.2.x - mailbox (recipient)      → bounce on any 5xx code
//	  5.7.x - security/policy (sender) → not a bounce, even on 550-553:
//	          relay denied, SPF/DMARC failure and blocklisted-IP replies
//	          arrive as 550 5.7.1, and one misconfigured relay would
//	          otherwise flag every customer
//	  anything else, or none           → the basic code decides
//
// Pre-2026-05-29 every 5xx was treated as a recipient bounce.
// Surfaced live during Postmark token misconfiguration: a wrong
// Server Token returned 535 → Hardcount flagged the recipient as bounced
// → next send to the same recipient was suppression-gated → operator
// had to manually `UPDATE customers SET email_status='unknown'` to
// recover. The auth failure was a sender-side error all along.
//
// Only a server REPLY can be a bounce, so the verdict is read from the
// typed *textproto.Error (every wrap from deliver up to the outbox uses
// %w) and never from the error text: a dial or read timeout prints
// addresses and ports, and "10.5.1.2:587" or a local port 55012 reads
// like a status or a 550 to a text scan. Bias: false negatives
// (real bounces missed) cost a wasted retry; false positives
// (sender errors marked as recipient bounces) cost the operator a
// manual recovery — much worse, so the classifier is conservative
// toward "not a bounce."
func isPermanentSMTPBounce(err error) (bool, string) {
	var rcpt recipientReplyError
	if !errors.As(err, &rcpt) {
		return false, ""
	}
	var reply *textproto.Error
	if !errors.As(rcpt.err, &reply) {
		return false, ""
	}
	// A 4xx reply is transient even when its text quotes a 5.x.x status.
	if reply.Code < 500 || reply.Code > 599 {
		return false, ""
	}
	var class, subject, detail int
	if n, _ := fmt.Sscanf(reply.Msg, "%d.%d.%d", &class, &subject, &detail); n == 3 && class == 5 {
		switch subject {
		case 1, 2:
			return true, err.Error()
		case 7:
			return false, ""
		}
	}
	// Only the recipient-rejection codes classify as a bounce. Every
	// other 5xx is sender or server-side and is surfaced to the
	// operator without flipping recipient state.
	if reply.Code >= 550 && reply.Code <= 553 {
		return true, err.Error()
	}
	return false, ""
}

// reportBounceIfPermanent forwards a permanent-failure SMTP error to
// the configured BounceReporter. ctx must carry livemode (caller
// inherits it from the request middleware or the dispatcher's per-row
// pin) — bounceReporter eventually opens a TxTenant on customers,
// without livemode the row update would default to live mode and
// either trip the propagation WARN or flip status on the wrong row.
//
// the configured BounceReporter. The report is a run.Record: nothing sends an
// SMTP bounce again, so it is written also when the row's time is used up.
func (s *Sender) reportBounceIfPermanent(ctx context.Context, tenantID, to string, err error) {
	if s.bounceReporter == nil {
		return
	}
	permanent, reason := isPermanentSMTPBounce(err)
	if !permanent {
		return
	}
	ctx, cancel := run.Record(ctx)
	defer cancel()
	s.bounceReporter.ReportBounce(ctx, tenantID, to, reason)
}

// brandingFor resolves branding for tenantID. Never errors: a missing
// tenant, a cold-start settings row or a failed read gets empty branding,
// so the email names no seller rather than a made-up one. ctx
// must carry livemode (set by the request middleware for direct-send,
// or constructed from the email_outbox row's livemode by the
// dispatcher for the durable path).
func (s *Sender) brandingFor(ctx context.Context, tenantID string) Branding {
	if s.settings == nil || tenantID == "" {
		return Branding{}
	}
	// lookupLimit on the settings query, so a slow tenant lookup doesn't stall
	// the send path. Inherits livemode + tenant from the caller's ctx.
	ctx, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	ts, err := s.settings.Get(ctx, tenantID)
	if err != nil {
		if !errors.Is(err, errs.ErrNotFound) {
			slog.Warn("email: branding lookup failed, sending without branding",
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

// hostedInvoiceURL returns the shareable hosted-invoice URL for the
// given public_token, or "" if either the token or the base URL is
// missing. Empty string means "no CTA button" at the render layer.
func (s *Sender) hostedInvoiceURL(publicToken string) string {
	if publicToken == "" || s.hostedInvoiceBaseURL == "" {
		return ""
	}
	link, err := weblink.Build(s.hostedInvoiceBaseURL, nil, "invoice", publicToken)
	if err != nil {
		// Start-up refuses a set HOSTED_INVOICE_BASE_URL that is not a URL,
		// so only a process that skipped that check gets here. The email
		// goes without the link, as with no address.
		slog.Error("hosted invoice link not built", "error", err)
		return ""
	}
	return link
}

// ---- Customer-facing emails (HTML + plaintext multipart) ----

// SendInvoice sends an invoice email with PDF attachment. publicToken
// is the hosted_invoice_url credential (T0-17) — empty means no pay CTA.
// ctx must carry livemode for the branding lookup and the Stripe check;
// the request handler sets it via auth middleware, the outbox dispatcher
// derives it from the email_outbox row.
//
// An owed invoice that is not written off and has a hosted page offers
// "View & pay" only when that page will offer Pay (canPayOnline). The check
// is read only then, so a failed read never holds up a settled or
// written-off invoice's email.
func (s *Sender) SendInvoice(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, totalCents int64, currency string, pdfBytes []byte, publicToken string, writtenOff bool) error {
	brand := s.brandingFor(ctx, tenantID)
	hostedURL := s.hostedInvoiceURL(publicToken)
	amount := formatAmount(totalCents, currency)
	zeroDue := totalCents == 0

	payOnline := false
	if hostedURL != "" && !zeroDue && !writtenOff {
		var err error
		if payOnline, err = s.canPayOnline(ctx, tenantID); err != nil {
			return fmt.Errorf("invoice email: read the Stripe connection: %w", err)
		}
	}

	subject, contentHTML, ctaURL, ctaLabel := renderInvoiceHTML(customerName, invoiceNumber, amount, hostedURL, zeroDue, writtenOff, payOnline)
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML),
		CTAURL:  ctaURL, CTALabel: ctaLabel,
	})
	if err != nil {
		return fmt.Errorf("render invoice html: %w", err)
	}
	textBody := invoiceTextBody(customerName, invoiceNumber, amount, currency, hostedURL, zeroDue, writtenOff, payOnline)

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

// SendTopupOffer sends the link to buy prepaid credit on an unpaid top-up:
// payCents is what the customer pays, credit what they get. It attaches no
// PDF, because a top-up has no document until it is paid.
func (s *Sender) SendTopupOffer(ctx context.Context, tenantID, to string, cc []string, customerName string, payCents int64, credit domain.TopupCredit, currency, publicToken string) error {
	brand := s.brandingFor(ctx, tenantID)
	hostedURL := s.hostedInvoiceURL(publicToken)

	subject, contentHTML, ctaURL, ctaLabel := renderTopupOfferHTML(customerName, brand.CompanyName, payCents, credit, currency, hostedURL)
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML), CTAURL: ctaURL, CTALabel: ctaLabel,
	})
	if err != nil {
		return fmt.Errorf("render topup offer html: %w", err)
	}
	textBody := topupOfferTextBody(customerName, brand.CompanyName, payCents, credit, currency, hostedURL)

	return s.sendRich(ctx, richMessage{
		TenantID: tenantID, To: to, Cc: cc, Subject: subject,
		TextBody: textBody, HTMLBody: htmlBody, FromName: brand.CompanyName,
	})
}

// SendPaymentReceipt sends a receipt after successful payment. credit is set
// only for a top-up, whose receipt also says what credit was added.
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

// SendDunningWarning notifies a customer about a failed retry. Body
// includes the latest decline reason (so the customer can act —
// insufficient_funds → top up; lost_card → swap card). There is no
// final-attempt tone: the dunning service skips the warning on the
// exhausting attempt (N-1 warnings, then ONE escalation email — see
// willExhaustThisAttempt in internal/dunning/service.go).
// CTA is a "Pay invoice" button on the hosted invoice page (Stripe
// Checkout there handles both PM update and pay).
func (s *Sender) SendDunningWarning(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, attemptNumber, maxAttempts int, nextRetryDate, failureReason, publicToken string, ask domain.DeclineAsk) error {
	brand := s.brandingFor(ctx, tenantID)
	hostedURL := s.hostedInvoiceURL(publicToken)

	// A card the bank refused for good (#966), a payment the bank wants the
	// customer to confirm, and a retry that found no card on file get their
	// own copy: no retry date is promised, because no retry can succeed.
	subject, contentHTML, ctaURL, ctaLabel := renderDunningWarningHTML(customerName, invoiceNumber, attemptNumber, maxAttempts, nextRetryDate, failureReason, hostedURL)
	textBody := dunningWarningTextBody(customerName, invoiceNumber, attemptNumber, maxAttempts, nextRetryDate, failureReason, hostedURL)
	switch ask {
	case domain.DeclineAskNewCard:
		subject, contentHTML, ctaURL, ctaLabel = renderCardRefusedWarningHTML(customerName, invoiceNumber, hostedURL)
		textBody = cardRefusedWarningTextBody(customerName, invoiceNumber, hostedURL)
	case domain.DeclineAskConfirm:
		subject, contentHTML, ctaURL, ctaLabel = renderConfirmPaymentHTML(customerName, invoiceNumber, hostedURL)
		textBody = confirmPaymentTextBody(customerName, invoiceNumber, hostedURL)
	case domain.DeclineAskAddCard:
		subject, contentHTML, ctaURL, ctaLabel = renderNoCardWarningHTML(customerName, invoiceNumber, hostedURL)
		textBody = noCardWarningTextBody(customerName, invoiceNumber, hostedURL)
	case domain.DeclineAskPayInvoice:
		subject, contentHTML, ctaURL, ctaLabel = renderPayInvoiceReminderHTML(customerName, invoiceNumber, hostedURL)
		textBody = payInvoiceReminderTextBody(customerName, invoiceNumber, hostedURL)
	}
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML), CTAURL: ctaURL, CTALabel: ctaLabel,
	})
	if err != nil {
		return fmt.Errorf("render dunning warning html: %w", err)
	}

	return s.sendRich(ctx, richMessage{
		TenantID: tenantID, To: to, Cc: cc, Subject: subject,
		TextBody: textBody, HTMLBody: htmlBody, FromName: brand.CompanyName,
	})
}

// SendDunningEscalation emails the "retries exhausted" escalation. An invoice
// that is not written off is still owed, and the email asks the customer to
// pay it through the link only when the hosted page will offer Pay
// (canPayOnline). A run with no Stripe connected still ends here (ADR-060
// amendment 2026-10-30), so the check is read for every such invoice.
func (s *Sender) SendDunningEscalation(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, outcome domain.DunningEscalationOutcome, publicToken string) error {
	brand := s.brandingFor(ctx, tenantID)
	hostedURL := s.hostedInvoiceURL(publicToken)

	payOnline := false
	if !outcome.InvoiceWrittenOff {
		var err error
		if payOnline, err = s.canPayOnline(ctx, tenantID); err != nil {
			return fmt.Errorf("dunning escalation email: read the Stripe connection: %w", err)
		}
	}

	subject, contentHTML, ctaURL, ctaLabel := renderDunningEscalationHTML(customerName, invoiceNumber, outcome, hostedURL, payOnline)
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML), CTAURL: ctaURL, CTALabel: ctaLabel,
	})
	if err != nil {
		return fmt.Errorf("render dunning escalation html: %w", err)
	}
	textBody := dunningEscalationTextBody(customerName, invoiceNumber, outcome, hostedURL, payOnline)

	return s.sendRich(ctx, richMessage{
		TenantID: tenantID, To: to, Cc: cc, Subject: subject,
		TextBody: textBody, HTMLBody: htmlBody, FromName: brand.CompanyName,
	})
}

// SendPaymentFailed notifies a customer about a failed charge. ask
// DeclineAskConfirm sends the "confirm your payment" copy instead: the bank
// wants the customer to confirm it, and nothing was declined.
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

// SendPaymentSetupLink emails the operator-initiated "add a payment
// method" link. Distinct from SendPaymentSetupRequest (which fires
// at invoice finalize with no PM on file and carries the failing
// invoice context). This variant is for an operator clicking "Send
// Setup Link" on a customer page when there's no specific invoice
// pressure — the customer just needs a card on file. operatorNote
// is an optional free-form prefix the operator typed into the
// dashboard dialog (e.g. "Your card on file expired last week —
// here's a link to update it.").
func (s *Sender) SendPaymentSetupLink(ctx context.Context, tenantID, to, customerName, operatorNote, setupURL string) error {
	// Required: the email body promises "use the secure link below" —
	// without the URL we'd render a CTA-less email with that copy and
	// no actionable button (silent template fallback via
	// `{{if .CTAURL}}` in renderLayout). Surfaced 2026-05-29: an
	// older outbox row written by a pre-SetupURL binary dispatched
	// with empty CTA and the customer received a useless email.
	// Per feedback_no_silent_fallbacks — fail loud at the boundary
	// instead of producing a broken email.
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

// SendPaymentSetupRequest emails the tokenized payment-method-setup
// link. CTA points at updateURL (NOT the hosted invoice URL — this
// flow sets up the saved payment method, a separate concern from
// charging an invoice). Sent at finalize when the customer has no PM
// on file. Distinct from SendPaymentFailed which fires after a charge
// has already been attempted and declined.
func (s *Sender) SendPaymentSetupRequest(ctx context.Context, tenantID, to, customerName, invoiceNumber string, amountDueCents int64, currency, updateURL string, writtenOff bool, _ string) error {
	if updateURL == "" {
		return fmt.Errorf("update_url required: refusing to send payment-setup-request email with no link")
	}
	brand := s.brandingFor(ctx, tenantID)
	amount := formatAmount(amountDueCents, currency)

	subject, contentHTML, ctaURL, ctaLabel := renderPaymentUpdateRequestHTML(customerName, invoiceNumber, amount, updateURL, writtenOff)
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML), CTAURL: ctaURL, CTALabel: ctaLabel,
	})
	if err != nil {
		return fmt.Errorf("render payment update request html: %w", err)
	}
	textBody := paymentUpdateRequestTextBody(customerName, invoiceNumber, amount, updateURL, writtenOff)

	return s.sendRich(ctx, richMessage{
		TenantID: tenantID, To: to, Subject: subject,
		TextBody: textBody, HTMLBody: htmlBody, FromName: brand.CompanyName,
	})
}

// SendCreditNote emails the credit-note document (ADR-082 rider).
// invoiceNumber is the APPLIED invoice, named in the body so finance
// can match the credit against the bill it adjusts. creditTakenBackCents is
// the credit the note took back (on a top-up), 0 for any other note;
// returnedByBank marks the note of a dispute the customer's bank won.
// No CTA — no hosted CN page exists; the attached PDF is the document.
func (s *Sender) SendCreditNote(ctx context.Context, tenantID, to string, cc []string, customerName, creditNoteNumber, invoiceNumber string, amountCents, creditTakenBackCents int64, returnedByBank bool, currency string, pdfBytes []byte) error {
	brand := s.brandingFor(ctx, tenantID)
	subject, contentHTML := renderCreditNoteHTML(customerName, creditNoteNumber, invoiceNumber, amountCents, creditTakenBackCents, returnedByBank, currency, brand.CompanyName)
	htmlBody, err := renderLayout(layoutInputs{
		Subject: subject, CompanyName: brand.CompanyName, LogoURL: brand.LogoURL,
		BrandColor: brand.BrandColor, SupportURL: brand.SupportURL,
		Content: template.HTML(contentHTML),
	})
	if err != nil {
		return fmt.Errorf("render credit note html: %w", err)
	}
	textBody := creditNoteTextBody(customerName, creditNoteNumber, invoiceNumber, amountCents, creditTakenBackCents, returnedByBank, currency)

	return s.sendRich(ctx, richMessage{
		TenantID: tenantID, To: to, Cc: cc, Subject: subject,
		TextBody: textBody, HTMLBody: htmlBody, FromName: brand.CompanyName,
		AttachmentName: creditNoteNumber + ".pdf",
		AttachmentData: pdfBytes,
	})
}

// ---- Operator-facing emails (plain text; carry security tokens, no
// tenant branding context) ----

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
	return s.sendPlain(ctx, tenantID, to, "", subject, body)
}

// SendMemberInvite emails a team invitation's accept link. hasAccount is
// whether the invitee already has a sign-in account. The accept page asks
// only a new person for a password, and the email says the same.
func (s *Sender) SendMemberInvite(ctx context.Context, tenantID, to, inviterEmail, tenantName, acceptURL string, hasAccount bool) error {
	if acceptURL == "" {
		return fmt.Errorf("accept_url required: refusing to send member-invite email with no link")
	}
	// The name is empty when the invite could not read it.
	if strings.TrimSpace(tenantName) == "" {
		tenantName = "your team"
	}
	subject := fmt.Sprintf("You've been invited to %s on Hardcount", tenantName)
	nextStep := "Open the link below within the next 7 days to set a password and join:"
	if hasAccount {
		nextStep = "You already have a Hardcount account. Open the link below within the next 7 days to accept, then sign in with your existing password. An address can belong to only one workspace: if yours is in another, the page will say so:"
	}
	body := fmt.Sprintf(`Hi,

%s invited you to join %s on Hardcount. %s

%s

If you weren't expecting this invitation, you can safely ignore this email.

— Hardcount
`, inviterEmail, tenantName, nextStep, acceptURL)
	return s.sendPlain(ctx, tenantID, to, "", subject, body)
}

// ---- Plaintext fallback bodies (multipart/alternative text part) ----

func invoiceTextBody(customerName, invoiceNumber, amount, currency, hostedURL string, zeroDue, writtenOff, payOnline bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n", customerName)
	if zeroDue {
		// Plumbed amount_due==0: same fact the HTML twin adapts on —
		// never ask the customer to pay a settled invoice.
		fmt.Fprintf(&b, "Invoice %s is ready. It is settled — no payment is needed.\n\n", invoiceNumber)
		if hostedURL != "" {
			fmt.Fprintf(&b, "View online: %s\n\n", hostedURL)
		}
	} else if writtenOff {
		// Same fact the HTML twin adapts on: no Pay button on the hosted page.
		fmt.Fprintf(&b, "Invoice %s is now available.\n\nAmount due: %s\nCurrency: %s\n\n%s\n\n", invoiceNumber, amount, strings.ToUpper(currency), closedForOnlinePayment)
		if hostedURL != "" {
			fmt.Fprintf(&b, "View online: %s\n\n", hostedURL)
		}
	} else {
		fmt.Fprintf(&b, "Invoice %s is ready.\n\nAmount due: %s\nCurrency: %s\n\n", invoiceNumber, amount, strings.ToUpper(currency))
		switch {
		case hostedURL != "" && payOnline:
			fmt.Fprintf(&b, "View or pay online: %s\n\n", hostedURL)
		case hostedURL != "":
			// Same fact the HTML twin adapts on: no Pay button on the hosted
			// page without Stripe for the invoice's mode.
			fmt.Fprintf(&b, "%s\n\nView online: %s\n\n", payAsArranged, hostedURL)
		}
	}
	b.WriteString("The invoice PDF is attached for your records.\n")
	return b.String()
}

// topupOfferTextBody is the plain-text part of the top-up offer
// (renderTopupOfferHTML).
func topupOfferTextBody(customerName, companyName string, payCents int64, credit domain.TopupCredit, currency, hostedURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n%s\n\n", customerName, strings.Join(topupOfferCopy(companyName, payCents, credit, currency), "\n\n"))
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

func dunningWarningTextBody(customerName, invoiceNumber string, attemptNumber, maxAttempts int, nextRetryDate, failureReason, hostedURL string) string {
	// No final-attempt branch — mirrors renderDunningWarningHTML: the
	// dunning service never sends a warning on the exhausting attempt.
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n", customerName)
	fmt.Fprintf(&b, "%s\n", retryFailedSentence(invoiceNumber, attemptNumber, maxAttempts))
	if strings.TrimSpace(failureReason) != "" {
		fmt.Fprintf(&b, "Reason: %s\n", failureReason)
	}
	fmt.Fprintf(&b, "\n%s\n\n", retryNextSentence(nextRetryDate))
	if hostedURL != "" {
		fmt.Fprintf(&b, "Pay invoice: %s\n", hostedURL)
	}
	return b.String()
}

// noCardWarningTextBody is the plain-text part of the no-card warning
// (renderNoCardWarningHTML).
func noCardWarningTextBody(customerName, invoiceNumber, hostedURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n", customerName)
	fmt.Fprintf(&b, "%s\n%s\n\n", noCardSentence(invoiceNumber), payOrContactAsk(hostedURL != ""))
	if hostedURL != "" {
		fmt.Fprintf(&b, "Pay invoice: %s\n", hostedURL)
	}
	return b.String()
}

// payInvoiceReminderTextBody is the plain-text part of the pay-the-invoice
// reminder (renderPayInvoiceReminderHTML).
func payInvoiceReminderTextBody(customerName, invoiceNumber, hostedURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n", customerName)
	fmt.Fprintf(&b, "%s\n%s\n\n", unpaidSentence(invoiceNumber), payInvoiceAsk(hostedURL != ""))
	if hostedURL != "" {
		fmt.Fprintf(&b, "View invoice: %s\n", hostedURL)
	}
	return b.String()
}

// cardRefusedWarningTextBody is the plain-text part of the "use a different
// card" warning (renderCardRefusedWarningHTML).
func cardRefusedWarningTextBody(customerName, invoiceNumber, hostedURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n", customerName)
	fmt.Fprintf(&b, "%s\n%s\n\n", cardRefusedSentence(invoiceNumber), cardRefusedAsk)
	if hostedURL != "" {
		fmt.Fprintf(&b, "Pay invoice: %s\n", hostedURL)
	}
	return b.String()
}

// confirmPaymentTextBody is the plain-text part of the "confirm your
// payment" email (renderConfirmPaymentHTML).
func confirmPaymentTextBody(customerName, invoiceNumber, hostedURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n", customerName)
	fmt.Fprintf(&b, "%s\n%s\n\n", confirmPaymentSentence(invoiceNumber), confirmPaymentAsk(hostedURL != ""))
	if hostedURL != "" {
		fmt.Fprintf(&b, "Pay invoice: %s\n", hostedURL)
	}
	return b.String()
}

func dunningEscalationTextBody(customerName, invoiceNumber string, outcome domain.DunningEscalationOutcome, hostedURL string, payOnline bool) string {
	// Same customer copy as the HTML alternative (dunningEscalationCopy).
	// Pre-fix this text part still rendered the raw internal enum —
	// "Action taken: mark_uncollectible", the exact P13 symptom, shown to
	// every text-only client — and offered a "Resolve invoice" link even
	// for invoices the hosted page refuses payment on.
	sentence, offerPay := dunningEscalationCopy(outcome, payOnline)
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n%s\n\n%s\n\n", customerName, escalationLead(invoiceNumber), sentence)
	if hostedURL != "" {
		if offerPay {
			fmt.Fprintf(&b, "Pay invoice: %s\n", hostedURL)
		} else {
			fmt.Fprintf(&b, "View invoice: %s\n", hostedURL)
		}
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

func paymentUpdateRequestTextBody(customerName, invoiceNumber, amount, updateURL string, writtenOff bool) string {
	// No-PM path only (see renderPaymentSetupLinkHTML) — never claim a
	// decline the customer didn't have. Same copy as the HTML part.
	lead, ask := setupLinkInvoiceCopy(invoiceNumber, amount, writtenOff)
	return fmt.Sprintf(`Hi %s,

%s %s

The link expires in 24 hours and can only be used once.

%s
`, customerName, lead, ask, updateURL)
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

// ---- Low-level send helpers ----

// richMessage is a multipart/alternative-or-mixed email payload. When
// AttachmentData is set the envelope becomes multipart/mixed containing
// a multipart/alternative (text+html) part plus the attachment; otherwise
// it's multipart/alternative directly.
type richMessage struct {
	TenantID string
	To       string
	// Cc are the additional billing recipients (ADR-082) — rendered as a
	// visible Cc: header and RCPT'd in the same SMTP transaction. Only
	// billing-document/billing-state emails populate it; the
	// credential-bearing types have no cc parameter by construction.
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
	if err := s.checkSuppression(ctx, msg.TenantID, msg.To); err != nil {
		// Primary suppressed = the whole send is blocked, never
		// downgraded to a CC-only delivery — the CC list is an audience,
		// not an alternate recipient.
		return err
	}
	cc := s.filterSuppressedCC(ctx, msg.TenantID, msg.Cc)

	body, err := s.buildRich(ctx, msg, cc)
	if err != nil {
		return fmt.Errorf("build email: %w", err)
	}
	if err := s.deliver(ctx, msg.TenantID, msg.To, cc, body); err != nil {
		// deliver never returns a CC-only rejection (those are handled
		// and bounce-attributed internally), so attributing this error's
		// bounce to the PRIMARY recipient stays correct.
		slog.Error("send email failed", "to", msg.To, "subject", msg.Subject, "error", err)
		s.reportBounceIfPermanent(ctx, msg.TenantID, msg.To, err)
		return fmt.Errorf("send email: %w", err)
	}
	slog.Info("email sent", "to", msg.To, "cc_count", len(cc), "subject", msg.Subject, "html", true)
	return nil
}

// filterSuppressedCC drops suppressed addresses from the CC list —
// dispatch-time so a bounce recorded between enqueue and send is still
// honored. Drops are logged, never errors: a dead CC must not block the
// primary recipient's billing email (and failing the outbox row would
// re-deliver to the primary on retry). One shared timeout bounds the
// whole set so a slow lookup can't multiply into the per-row budget.
func (s *Sender) filterSuppressedCC(ctx context.Context, tenantID string, cc []string) []string {
	if len(cc) == 0 || s.suppression == nil || tenantID == "" {
		return cc
	}
	supCtx, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	kept := make([]string, 0, len(cc))
	for _, addr := range cc {
		suppressed, reason, err := s.suppression.IsSuppressed(supCtx, tenantID, addr)
		if err != nil {
			// Fail-open per address, same posture as the primary check.
			slog.Warn("cc suppression check failed; keeping recipient",
				"tenant_id", tenantID, "cc", addr, "error", err)
			kept = append(kept, addr)
			continue
		}
		if suppressed {
			slog.Info("cc recipient suppressed — dropped from send",
				"tenant_id", tenantID, "cc", addr, "reason", reason)
			continue
		}
		kept = append(kept, addr)
	}
	return kept
}

// deliver dispatches the rendered RFC-5322 message via SMTP. ONE code
// path for all three transport modes (P5 — the previous split routed
// starttls/none through smtp.SendMail, which had NO dial timeout, NO
// exchange deadline, and — critically — upgraded to TLS only
// OPPORTUNISTICALLY: a MITM stripping the STARTTLS advertisement
// silently downgraded invoice traffic to plaintext):
//
//   - dial: DialContext with a 10s cap (honors ctx cancellation);
//   - deadline: the whole SMTP exchange bounded by min(30s, ctx
//     remaining) so a stalled server can't out-live the per-row budget;
//   - starttls: STRICT — a server that doesn't advertise STARTTLS is a
//     hard error (set SMTP_TLS=none explicitly for local sandboxes);
//   - none: forbidden in production (fails loudly at send; the config
//     comment used to CLAIM this check existed);
//   - AUTH: only when credentials are configured AND the server
//     advertises AUTH (Mailpit and friends advertise none — the old
//     implicit path always authed and broke no-auth sandboxes).
//
// Per-recipient policy (ADR-082): the primary `to` RCPT keeps today's
// semantics — any rejection is a hard error (sendRich attributes its
// bounce to the primary). A CC RCPT *protocol* rejection (a
// *textproto.Error reply) is handled INTERNALLY: WARN + bounce-report
// for the FAILING address, drop it, continue — it must never surface as
// deliver's return error or the primary customer would be wrongly
// flipped to bounced. A CC *transport* error (dial/deadline/IO) aborts
// the whole send: DATA hasn't been sent yet, so the retry is safe and
// nothing was delivered.
func (s *Sender) deliver(ctx context.Context, tenantID, to string, cc []string, body []byte) error {
	switch s.tlsMode {
	case "starttls", "implicit", "none":
	default:
		// Nothing below may run with a mode it does not know: an unknown one
		// would take the plain-text dial and skip STARTTLS.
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
		// TLS-from-handshake (port 465 / SMTPS).
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: &tls.Config{ServerName: s.host}}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp dial (%s): %w", s.tlsMode, err)
	}

	// Bound the whole exchange: 30s, clamped to the caller's remaining
	// budget so the per-row ctx (outbox dispatcher) is authoritative.
	deadline := time.Now().Add(30 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)

	// Close the raw conn unconditionally: Quit's command fails on a
	// dead/deadline-expired server BEFORE the transport closes, leaking
	// one fd per stalled row per tick (verifier catch). Close after a
	// clean Quit is an idempotent no-op error.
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
	// Only RCPT TO errors are wrapped as recipientReplyError: no other
	// step's refusal is the recipient's bounce (see isPermanentSMTPBounce).
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("smtp rcpt to: %w", recipientReplyError{err})
	}
	for _, addr := range cc {
		if err := c.Rcpt(addr); err != nil {
			var proto *textproto.Error
			if errors.As(err, &proto) {
				// The server REPLIED rejecting this one recipient — the
				// transaction is intact and the remaining recipients
				// still receive. Attribute the bounce to the CC address,
				// never to the primary.
				slog.Warn("smtp rcpt rejected for cc recipient — dropped from this send",
					"cc", addr, "code", proto.Code, "error", err)
				s.reportBounceIfPermanent(ctx, tenantID, addr, recipientReplyError{err})
				continue
			}
			// Transport/IO failure: nothing has been delivered (DATA not
			// sent) — abort so the outbox retry re-drives the whole send.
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

// sendPlain is the text-only path for operator emails that stay simple.
func (s *Sender) sendPlain(ctx context.Context, tenantID, to, fromName, subject, body string) error {
	if !s.IsConfigured() {
		return ErrSMTPNotConfigured
	}
	if err := checkRecipients(to, nil); err != nil {
		return err
	}
	if err := s.checkSuppression(ctx, tenantID, to); err != nil {
		return err
	}
	msg, err := s.buildPlain(ctx, to, fromName, subject, body)
	if err != nil {
		return fmt.Errorf("build email: %w", err)
	}
	if err := s.deliver(ctx, tenantID, to, nil, msg); err != nil {
		slog.Error("send email failed", "to", to, "subject", subject, "error", err)
		s.reportBounceIfPermanent(ctx, tenantID, to, err)
		return fmt.Errorf("send email: %w", err)
	}
	slog.Info("email sent", "to", to, "subject", subject, "html", false)
	return nil
}

// ---- Message building ----
//
// go-mail builds the message bytes; deliver() sends them. Building by hand
// had left out the Date and Message-ID headers (RFC 5322 §3.6), labelled
// UTF-8 text "7bit", and sent long HTML and operator-note lines whole,
// past SMTP's 1,000-octet limit (RFC 5321 §4.5.3.1.6). go-mail encodes
// text parts as quoted-printable and the attachment as base64, both in
// lines of at most 76 octets, and encodes non-ASCII header text.

// buildRich renders a multipart/alternative (text + HTML) message, wrapped
// in multipart/mixed when it carries the PDF attachment. cc is the list
// after suppression filtering, so a suppressed address is not shown.
func (s *Sender) buildRich(ctx context.Context, msg richMessage, cc []string) ([]byte, error) {
	m, err := s.newMessage(ctx, msg.FromName, msg.To, cc, msg.Subject)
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

// buildPlain renders a single text/plain message.
func (s *Sender) buildPlain(ctx context.Context, to, fromName, subject, body string) ([]byte, error) {
	m, err := s.newMessage(ctx, fromName, to, nil, subject)
	if err != nil {
		return nil, err
	}
	m.SetBodyString(gomail.TypeTextPlain, body)
	return writeMessage(m)
}

// newMessage sets the headers every Hardcount email carries.
//
// Addresses go in as net/mail values, never as "Name <addr>" text to
// parse: FromFormat would mangle a tenant name holding quotes or
// backslashes. net/mail encodes the display name, so a name carrying
// CR/LF cannot start a header line, but it writes the domain part of an
// address as given; an address with a control character is refused here
// rather than written into a header.
//
// The Message-ID is a random 130-bit value on the SMTP_FROM domain, the
// domain the operator authenticates with SPF and DKIM. go-mail adds the
// Date (the time the bytes are built) and MIME-Version headers itself. No
// User-Agent header names the library.
func (s *Sender) newMessage(ctx context.Context, fromName, to string, cc []string, subject string) (*gomail.Msg, error) {
	for _, addr := range append([]string{s.from, to}, cc...) {
		if strings.IndexFunc(addr, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return nil, fmt.Errorf("email address %q contains a control character", addr)
		}
	}
	m := gomail.NewMsg(gomail.WithNoDefaultUserAgent())
	m.FromMailAddress(&mail.Address{Name: fromName, Address: s.from})
	m.ToMailAddress(&mail.Address{Address: to})
	if len(cc) > 0 {
		// Visible Cc (ADR-082): one header listing every kept address.
		addrs := make([]*mail.Address, len(cc))
		for i, a := range cc {
			addrs[i] = &mail.Address{Address: a}
		}
		m.CcMailAddress(addrs...)
	}
	m.Subject(subject)
	m.SetMessageIDWithValue(rand.Text() + "@" + s.from[strings.LastIndex(s.from, "@")+1:])
	if id := correlationID(ctx); id != "" {
		m.SetGenHeader(gomail.Header(correlationHeaderName), id)
	}
	return m, nil
}

func writeMessage(m *gomail.Msg) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := m.WriteTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---- Utilities ----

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

func creditNoteTextBody(customerName, creditNoteNumber, invoiceNumber string, amountCents, creditTakenBackCents int64, returnedByBank bool, currency string) string {
	var figures strings.Builder
	for _, f := range creditNoteFigures(amountCents, creditTakenBackCents, returnedByBank, currency) {
		figures.WriteString(f.label + ": " + f.amount + "\n")
	}
	return fmt.Sprintf(`Hi %s,

Credit note %s has been issued against invoice %s.

%s
The credit note PDF is attached for your records.
`, customerName, creditNoteNumber, invoiceNumber, figures.String())
}

type creditNoteFigure struct{ label, amount string }

// creditNoteFigures are the amounts a credit-note email states. A note that
// took credit back refunds its total for that credit; any other credited its
// total. The refund is named without a tense: the email can be sent at any
// time after the note is issued, whatever its card refund's state, and the
// attached PDF says that state. The note of a dispute the customer's bank won
// says the bank returned its total, and the credit taken back if any.
func creditNoteFigures(amountCents, creditTakenBackCents int64, returnedByBank bool, currency string) []creditNoteFigure {
	if returnedByBank {
		figures := []creditNoteFigure{{"Returned by your bank in a dispute", formatAmount(amountCents, currency)}}
		if creditTakenBackCents > 0 {
			figures = append(figures, creditNoteFigure{"Credit taken back", formatAmount(creditTakenBackCents, currency)})
		}
		return figures
	}
	if creditTakenBackCents > 0 {
		return []creditNoteFigure{
			{"Refund", formatAmount(amountCents, currency)},
			{"Credit taken back", formatAmount(creditTakenBackCents, currency)},
		}
	}
	return []creditNoteFigure{{"Amount credited", formatAmount(amountCents, currency)}}
}
