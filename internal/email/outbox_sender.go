package email

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
)

// Email type tags written into email_outbox.email_type. Kept stable because
// they live in row data; adding new types is append-only.
//
// payment_setup_request: customer needs to set up a payment method on a
//
//	finalized invoice (no PM on file at finalize). Distinct from
//	payment_failed which means a charge attempt actually went to Stripe
//	and was declined.
//
// payment_failed: a Stripe charge attempt failed (decline, insufficient
//
//	funds, etc.). Used for both immediate post-decline notifications
//	AND dunning retry escalations.
const (
	TypeInvoice             = "invoice"
	TypePaymentReceipt      = "payment_receipt"
	TypeDunningWarning      = "dunning_warning"
	TypeDunningEscalation   = "dunning_escalation"
	TypePaymentFailed       = "payment_failed"
	TypePaymentSetupRequest = "payment_setup_request"
	// TypePaymentSetupLink is the operator-initiated "add a payment
	// method" email (operator clicks Send setup email on a customer
	// page). Distinct from TypePaymentSetupRequest which fires from
	// the engine at invoice finalize when no PM is on file — that
	// one carries invoice context, this one doesn't. Both render via
	// the same unified template (renderPaymentSetupLinkHTML); the
	// type tag is purely for routing + observability.
	TypePaymentSetupLink = "payment_setup_link"
	TypePasswordReset    = "password_reset"
	TypeMemberInvite     = "member_invite"
	// TypeCreditNote is the operator-initiated credit-note document
	// email (ADR-082 rider). No CHECK constraint exists on
	// email_outbox.email_type, so appending a type needs no migration.
	TypeCreditNote = "credit_note"
	// TypeTopupOffer is the link to buy prepaid credit on an unpaid top-up.
	// Its payload names the top-up by invoice_id, because a top-up has no
	// number until it is paid: the staleness gate and the invoice's and
	// customer's email lists find it by that id.
	TypeTopupOffer = "topup_offer"
)

// outboxMessage is the union payload persisted to email_outbox.payload. Each
// email_type populates the subset of fields it needs; unused fields stay zero.
// Keeping it a single struct (not a tagged union of N structs) avoids per-type
// serialisation ceremony — the dispatcher reads the type tag and knows which
// fields are meaningful.
type outboxMessage struct {
	To string `json:"to"`
	// Cc carries the additional billing recipients (ADR-082) for the
	// CC-eligible types. Old rows without the key decode to nil —
	// primary-only delivery, degraded-but-correct during binary skew.
	Cc            []string `json:"cc,omitempty"`
	CustomerName  string   `json:"customer_name,omitempty"`
	InvoiceNumber string   `json:"invoice_number,omitempty"`
	// InvoiceID names the invoice of a row that has no number: a top-up's
	// offer, which the staleness gate drops once the top-up is paid or
	// withdrawn.
	InvoiceID string `json:"invoice_id,omitempty"`
	// CreditNoteNumber names the CN document on TypeCreditNote rows
	// (InvoiceNumber then carries the APPLIED invoice for the body copy).
	CreditNoteNumber string `json:"credit_note_number,omitempty"`
	// CreditTakenBackCents is the credit a TypeCreditNote row's note took
	// back (a top-up's refund). A row without it credited its amount.
	CreditTakenBackCents int64 `json:"credit_taken_back_cents,omitempty"`
	// ReturnedByBank marks a TypeCreditNote row whose note records a dispute
	// the customer's bank won: its amount is what the bank returned.
	ReturnedByBank bool   `json:"returned_by_bank,omitempty"`
	AmountCents    int64  `json:"amount_cents,omitempty"`
	Currency       string `json:"currency,omitempty"`
	// CreditCents and CreditValidDays are the credit a top-up sells, on its
	// offer and its receipt (domain.TopupCredit). A receipt row without
	// credit_cents is an ordinary invoice's receipt.
	CreditCents     int64 `json:"credit_cents,omitempty"`
	CreditValidDays *int  `json:"credit_valid_days,omitempty"`
	// Trigger names WHY this row was enqueued, for rows whose cause an
	// operator cannot infer from the row itself. Two setup-link emails on
	// one invoice — the finalize-time one and an operator's Resend — were
	// byte-identical on the timeline, so "why did this happen twice?" had
	// no answer on the page. The cause is already recorded in the audit
	// log; this carries it onto the row that displays it, the same way
	// AttemptNumber carries the pairing key for dunning reminders.
	// Vocabulary matches the notifier's trigger argument
	// (finalize_no_pm / auto_charge_retry_no_pm / operator_resend).
	Trigger       string `json:"trigger,omitempty"`
	AttemptNumber int    `json:"attempt_number,omitempty"`
	MaxAttempts   int    `json:"max_attempts,omitempty"`
	NextRetryDate string `json:"next_retry_date,omitempty"`
	// Reason is the payment_failed email's reason line: Stripe's message
	// for a card error, or the different-card message
	// (payment.customerFailureReason). The previous release's settle
	// transaction wrote it as failure_reason instead, unfiltered (it could
	// be Hardcount's own "reconciled: requires_payment_method"); the dispatcher
	// never read that for payment_failed, and still doesn't.
	Reason string `json:"reason,omitempty"`
	// FailureReason carries the latest decline message for the
	// dunning_warning template. Surfaced inline so the customer can act
	// (insufficient_funds → top up).
	FailureReason string `json:"failure_reason,omitempty"`
	// DeclineAsk selects the copy of a dunning warning or payment-failed
	// email: "new_card" for a card the bank refused for good (#966),
	// "confirm" for a payment the bank wants the customer to confirm
	// (authentication_required). Empty is the ordinary copy.
	DeclineAsk domain.DeclineAsk `json:"decline_ask,omitempty"`
	// CardNeedsReplacing is the older binary's flag for the dunning
	// warning's "use a different card" copy. It is still written beside
	// DeclineAsk "new_card", so an older replica sending the row picks the
	// same copy, and read when DeclineAsk is empty, for rows the older
	// binary queued. "confirm" has no older-binary flag: an older replica
	// sends a confirm reminder as the ordinary warning, with a retry date,
	// until every copy is upgraded (CHANGELOG, #1360).
	CardNeedsReplacing bool `json:"card_needs_replacing,omitempty"`
	// EscalationOutcome is what dunning's exhaustion actually did to this
	// invoice (ADR-112) — it replaced the single `action` verb, which could
	// not describe a policy that both cancels and writes off. Rows enqueued
	// by the previous binary decode to the zero value, which renders the
	// NEUTRAL sentence: degraded but not false, since neutral copy asserts
	// no state change rather than the wrong one.
	EscalationOutcome domain.DunningEscalationOutcome `json:"escalation_outcome,omitempty"`
	// SetupURL + OperatorNote carry the operator-initiated
	// "add a payment method" email payload (TypePaymentSetupLink).
	// SetupURL is the Stripe Checkout setup-session URL; OperatorNote
	// is the optional free-form prefix the operator typed in the
	// dialog (empty → template falls back to generic copy).
	SetupURL         string `json:"setup_url,omitempty"`
	OperatorNote     string `json:"operator_note,omitempty"`
	UpdateURL        string `json:"update_url,omitempty"`
	PasswordResetURL string `json:"password_reset_url,omitempty"`
	InviteURL        string `json:"invite_url,omitempty"`
	InviterEmail     string `json:"inviter_email,omitempty"`
	TenantName       string `json:"tenant_name,omitempty"`
	// InviteeHasAccount picks the invite email's words: an invitee with a
	// sign-in account is told to sign in, a new one to set a password.
	InviteeHasAccount bool `json:"invitee_has_account,omitempty"`
	// PublicToken is the Stripe-equivalent hosted_invoice_url credential
	// (T0-17). Carried on invoice-related email types so the dispatcher
	// can build the hosted-invoice CTA URL for the rendered HTML body.
	// InvoiceWrittenOff marks an uncollectible invoice. A written-off
	// invoice is never collected by a machine and its hosted page has no
	// Pay button (ADR-110), so the setup-link email asks the customer to
	// contact the seller rather than promising "we'll collect it
	// automatically", and the invoice email offers "View invoice", not
	// "View & pay".
	InvoiceWrittenOff bool   `json:"invoice_written_off,omitempty"`
	PublicToken       string `json:"public_token,omitempty"`
	PDF               []byte `json:"pdf,omitempty"`
}

// declineAsk is the copy the row asks for: DeclineAsk, or for a row an older
// binary queued, "new_card" when it set CardNeedsReplacing.
func (m outboxMessage) declineAsk() domain.DeclineAsk {
	if m.DeclineAsk == domain.DeclineAskNone && m.CardNeedsReplacing {
		return domain.DeclineAskNewCard
	}
	return m.DeclineAsk
}

// topupCredit is the credit a receipt names: nil unless the row is a
// top-up's receipt.
func (m outboxMessage) topupCredit() *domain.TopupCredit {
	if m.CreditCents == 0 {
		return nil
	}
	return &domain.TopupCredit{CreditCents: m.CreditCents, ValidDays: m.CreditValidDays}
}

// scrubbedPayloadKeys are the outboxMessage keys removed from a row's
// payload once the row will not be sent again (status dispatched or
// skipped). Each one is a credential or a document copy that only the
// send itself needs: a link whose token grants access (setup, payment
// update, password reset, invite), the hosted-invoice token, and the
// rendered PDF. Sent rows are kept as the delivery record, so without
// this these values would stay readable in the database for as long as
// the row exists. Every other key stays; the invoice timeline, the
// Sent-emails panel and the Postmark webhook read to, invoice_number,
// attempt_number and trigger from sent rows.
//
// A new outboxMessage field must be added here or to the kept list in
// TestOutboxMessage_EveryPayloadKeyIsClassified.
var scrubbedPayloadKeys = []string{
	"setup_url",
	"update_url",
	"password_reset_url",
	"invite_url",
	"public_token",
	"pdf",
}

// scrubbedPayloadSQL is the payload expression the terminal marks assign:
// jsonb minus a text[] of keys. The keys are the constants above, never
// input, so building the literal is safe.
var scrubbedPayloadSQL = `payload - '{` + strings.Join(scrubbedPayloadKeys, ",") + `}'::text[]`

// OutboxSender satisfies the four domain email interfaces (invoice.EmailSender,
// dunning.EmailNotifier, payment.EmailReceipt, payment.EmailPaymentUpdate) by
// enqueueing a row into email_outbox instead of calling SMTP directly. The
// dispatcher drains the queue asynchronously.
//
// It requires a tenantID on every call because the outbox is tenant-scoped
// via RLS (and operators need per-tenant visibility on failures). Callers
// already know the tenant at every site — they just weren't passing it
// through.
type OutboxSender struct {
	store       *OutboxStore
	suppression RecipientSuppressionChecker
}

func NewOutboxSender(store *OutboxStore) *OutboxSender {
	return &OutboxSender{store: store}
}

// SetSuppressionChecker wires the recipient-suppression gate. Without
// it, the OutboxSender skips the check and always enqueues. Mirrors
// Sender.SetSuppressionChecker so both code paths gate identically.
func (s *OutboxSender) SetSuppressionChecker(c RecipientSuppressionChecker) { s.suppression = c }

// preparePayload runs the shared half of every enqueue — the argument
// guards, the suppression gate and the tag-driven payload derivation —
// so the post-commit path (enqueue, tx nil) and the in-tx path (enqueueTx)
// cannot drift apart.
func (s *OutboxSender) preparePayload(ctx context.Context, tx *sql.Tx, tenantID, emailType string, msg outboxMessage) (map[string]any, error) {
	if tenantID == "" {
		return nil, fmt.Errorf("email outbox sender: tenant_id required for %s", emailType)
	}
	// Write no row for a recipient that bounced or complained: the dispatcher
	// would retry it to the end. A failed check is logged and the email goes
	// ahead (Sender.checkSuppression does the same), except on a transaction:
	// the failed statement aborted it, so the insert would fail too.
	if s.suppression != nil && msg.To != "" {
		var suppressed bool
		var reason string
		var err error
		if tx != nil {
			suppressed, reason, err = s.suppression.IsSuppressedTx(ctx, tx, tenantID, msg.To)
		} else {
			suppressed, reason, err = s.suppression.IsSuppressed(ctx, tenantID, msg.To)
		}
		switch {
		case err != nil && tx != nil:
			return nil, fmt.Errorf("email outbox: check %s recipient for a bounce: %w", emailType, err)
		case err != nil:
			slog.Warn("email outbox: suppression check failed; proceeding with enqueue",
				"tenant_id", tenantID, "to", msg.To, "email_type", emailType, "error", err)
		case suppressed:
			slog.Info("email outbox: recipient suppressed — skipping enqueue",
				"tenant_id", tenantID, "to", msg.To, "email_type", emailType, "reason", reason)
			return nil, ErrRecipientSuppressed
		}
	}
	// Marshal-then-unmarshal-to-map: drives the wire payload off the
	// outboxMessage struct's `json:` tags so adding a new field to the
	// struct can't silently drop on the way out. Pre-2026-05-29 this
	// was a hand-written map[string]any of 18 keys — when SetupURL +
	// OperatorNote were added to the struct, nobody updated the map,
	// and the operator-initiated "Send setup email" path silently
	// dropped the Stripe Checkout URL → customers received an email
	// promising "use the secure link below" with no link.
	// feedback_no_silent_fallbacks + feedback_audit_overlapping_flows.
	payloadBytes, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal outbox payload: %w", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return nil, fmt.Errorf("unmarshal outbox payload: %w", err)
	}
	// ctx must carry livemode (set by caller's auth middleware or, for
	// system-initiated emails fired from background workers, derived
	// from the originating row). EnqueueStandalone opens TxTenant; the
	// email_outbox BEFORE INSERT trigger reads app.livemode from the
	// session and stamps it on the row, so emails enqueued in test mode
	// land on test-mode rows and the dispatcher routes them correctly.
	// Pre-fix this used context.Background() and every email_outbox row
	// got stamped livemode=true regardless of the actual mode.
	return payload, nil
}

func (s *OutboxSender) enqueue(ctx context.Context, tenantID, emailType string, msg outboxMessage) error {
	payload, err := s.preparePayload(ctx, nil, tenantID, emailType, msg)
	if err != nil {
		return err
	}
	_, err = s.store.EnqueueStandalone(ctx, tenantID, emailType, payload)
	return err
}

// enqueueTx is enqueue on the caller's transaction (ADR-040 amendment): the
// email rides the state-change tx, so a process death or failover between
// "state committed" and "email row committed" cannot lose the email with the
// state standing. A money email's caller wraps this in a SAVEPOINT, because
// an email failure must never veto the money write. The team invite does
// not: an invitation without its email is a dead end, so its failure rolls
// the invitation back.
func (s *OutboxSender) enqueueTx(ctx context.Context, tx *sql.Tx, tenantID, emailType string, msg outboxMessage) error {
	payload, err := s.preparePayload(ctx, tx, tenantID, emailType, msg)
	if err != nil {
		return err
	}
	_, err = s.store.Enqueue(ctx, tx, tenantID, emailType, payload)
	return err
}

// SendInvoice enqueues an invoice email. Satisfies invoice.EmailSender.
func (s *OutboxSender) SendInvoice(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, totalCents int64, currency string, pdfBytes []byte, publicToken string, writtenOff bool) error {
	return s.enqueue(ctx, tenantID, TypeInvoice, outboxMessage{
		To:            to,
		Cc:            cc,
		CustomerName:  customerName,
		InvoiceNumber: invoiceNumber,
		AmountCents:   totalCents,
		Currency:      currency,
		PublicToken:   publicToken,
		PDF:           pdfBytes,
		// Rows an older binary queued decode to false: the ordinary copy.
		InvoiceWrittenOff: writtenOff,
	})
}

// SendTopupOffer enqueues the link to buy prepaid credit on an unpaid top-up.
// It carries no PDF: a top-up has no document until it is paid. Satisfies
// invoice.EmailSender.
func (s *OutboxSender) SendTopupOffer(ctx context.Context, tenantID, invoiceID, to string, cc []string, customerName string, payCents int64, credit domain.TopupCredit, currency, publicToken string) error {
	return s.enqueue(ctx, tenantID, TypeTopupOffer, outboxMessage{
		InvoiceID:       invoiceID,
		To:              to,
		Cc:              cc,
		CustomerName:    customerName,
		AmountCents:     payCents,
		Currency:        currency,
		CreditCents:     credit.CreditCents,
		CreditValidDays: credit.ValidDays,
		PublicToken:     publicToken,
	})
}

// SendDunningWarningTx enqueues a dunning-warning email on the caller's
// transaction, so the dunning reschedule and its email commit together
// (ADR-040). Satisfies dunning.EmailNotifier.
func (s *OutboxSender) SendDunningWarningTx(ctx context.Context, tx *sql.Tx, tenantID, to string, cc []string, customerName, invoiceNumber string, attemptNumber, maxAttempts int, nextRetryDate, failureReason, publicToken string, ask domain.DeclineAsk) error {
	return s.enqueueTx(ctx, tx, tenantID, TypeDunningWarning, outboxMessage{
		To:                 to,
		Cc:                 cc,
		CustomerName:       customerName,
		InvoiceNumber:      invoiceNumber,
		AttemptNumber:      attemptNumber,
		MaxAttempts:        maxAttempts,
		NextRetryDate:      nextRetryDate,
		FailureReason:      failureReason,
		PublicToken:        publicToken,
		DeclineAsk:         ask,
		CardNeedsReplacing: ask == domain.DeclineAskNewCard,
	})
}

// SendDunningEscalationTx enqueues a dunning-escalation email on the caller's
// transaction, so the escalation write and its email commit together
// (ADR-040). Satisfies dunning.EmailNotifier.
func (s *OutboxSender) SendDunningEscalationTx(ctx context.Context, tx *sql.Tx, tenantID, to string, cc []string, customerName, invoiceNumber string, outcome domain.DunningEscalationOutcome, publicToken string) error {
	return s.enqueueTx(ctx, tx, tenantID, TypeDunningEscalation, outboxMessage{
		To:                to,
		Cc:                cc,
		CustomerName:      customerName,
		InvoiceNumber:     invoiceNumber,
		EscalationOutcome: outcome,
		PublicToken:       publicToken,
	})
}

// SendPaymentReceiptTx enqueues a receipt email on the caller's transaction,
// so the paid-flip and its receipt commit together (ADR-040 amendment).
// credit is set only for a top-up, whose receipt says what credit was added.
// Satisfies payment.EmailReceipt.
func (s *OutboxSender) SendPaymentReceiptTx(ctx context.Context, tx *sql.Tx, tenantID, to string, cc []string, customerName, invoiceNumber string, amountCents int64, currency, publicToken string, credit *domain.TopupCredit) error {
	msg := outboxMessage{
		To:            to,
		Cc:            cc,
		CustomerName:  customerName,
		InvoiceNumber: invoiceNumber,
		AmountCents:   amountCents,
		Currency:      currency,
		PublicToken:   publicToken,
	}
	if credit != nil {
		msg.CreditCents, msg.CreditValidDays = credit.CreditCents, credit.ValidDays
	}
	return s.enqueueTx(ctx, tx, tenantID, TypePaymentReceipt, msg)
}

// SendPaymentFailedTx enqueues a payment-failed email on the caller's
// transaction, so the failed-stamp and its notice commit together (ADR-040
// amendment). Satisfies payment.EmailPaymentFailed.
func (s *OutboxSender) SendPaymentFailedTx(ctx context.Context, tx *sql.Tx, tenantID, to string, cc []string, customerName, invoiceNumber, reason, publicToken string, ask domain.DeclineAsk) error {
	return s.enqueueTx(ctx, tx, tenantID, TypePaymentFailed, outboxMessage{
		To:            to,
		Cc:            cc,
		CustomerName:  customerName,
		InvoiceNumber: invoiceNumber,
		Reason:        reason,
		PublicToken:   publicToken,
		DeclineAsk:    ask,
	})
}

// SendPaymentSetupRequest enqueues a payment-setup-request email
// (customer must set up a PM on a finalized invoice).
func (s *OutboxSender) SendPaymentSetupRequest(ctx context.Context, tenantID, to, customerName, invoiceNumber string, amountDueCents int64, currency, updateURL string, writtenOff bool, trigger string) error {
	if updateURL == "" {
		return fmt.Errorf("update_url required: refusing to enqueue payment-setup-request email with no link")
	}
	return s.enqueue(ctx, tenantID, TypePaymentSetupRequest, outboxMessage{
		To:                to,
		CustomerName:      customerName,
		InvoiceNumber:     invoiceNumber,
		AmountCents:       amountDueCents,
		Currency:          currency,
		UpdateURL:         updateURL,
		InvoiceWrittenOff: writtenOff,
		Trigger:           trigger,
	})
}

// SendPaymentSetupLink enqueues the operator-initiated "add a payment
// method" email. Distinct from SendPaymentSetupRequest (invoice
// context, engine-fired); this one is the operator's "Send setup
// email" dashboard action. Routes through the unified template
// (renderPaymentSetupLinkHTML) with operatorNote prefacing the body
// when set. Industry standard — every other operator-action email
// goes through the outbox for resilience; this brings the setup-link
// path into parity.
func (s *OutboxSender) SendPaymentSetupLink(ctx context.Context, tenantID, to, customerName, operatorNote, setupURL string) error {
	// Required at enqueue time — see Sender.SendPaymentSetupLink for
	// rationale. A row written with empty SetupURL would dispatch
	// successfully (the outbox layer doesn't know what each email type
	// needs) and produce a button-less email at render time. Reject
	// here so the operator sees a clear error on their dashboard click
	// instead of the customer receiving broken mail.
	if setupURL == "" {
		return fmt.Errorf("setup_url required: refusing to enqueue payment-setup email with no link")
	}
	return s.enqueue(ctx, tenantID, TypePaymentSetupLink, outboxMessage{
		To:           to,
		CustomerName: customerName,
		OperatorNote: operatorNote,
		SetupURL:     setupURL,
	})
}

// SendCreditNote enqueues a credit-note document email (ADR-082
// rider). invoiceNumber is the APPLIED invoice — named in the body so
// finance can match the credit to the bill it adjusts. No CTA link: no
// hosted CN page exists, the PDF is the document.
func (s *OutboxSender) SendCreditNote(ctx context.Context, tenantID, to string, cc []string, customerName, creditNoteNumber, invoiceNumber string, amountCents, creditTakenBackCents int64, returnedByBank bool, currency string, pdfBytes []byte) error {
	return s.enqueue(ctx, tenantID, TypeCreditNote, outboxMessage{
		To:                   to,
		Cc:                   cc,
		CustomerName:         customerName,
		CreditNoteNumber:     creditNoteNumber,
		InvoiceNumber:        invoiceNumber,
		AmountCents:          amountCents,
		CreditTakenBackCents: creditTakenBackCents,
		ReturnedByBank:       returnedByBank,
		Currency:             currency,
		PDF:                  pdfBytes,
	})
}

// SendPasswordReset enqueues a password-reset email. The URL carries the
// one-time-use raw reset token that lands the dashboard user on the
// frontend password-reset confirmation page.
func (s *OutboxSender) SendPasswordReset(ctx context.Context, tenantID, to, displayName, resetURL string) error {
	if resetURL == "" {
		return fmt.Errorf("reset_url required: refusing to enqueue password-reset email with no link")
	}
	return s.enqueue(ctx, tenantID, TypePasswordReset, outboxMessage{
		To:               to,
		CustomerName:     displayName,
		PasswordResetURL: resetURL,
	})
}

// SendMemberInviteTx enqueues a team-invite email on the caller's
// transaction, so the invitation and its email commit together. The URL
// carries the raw invite token. hasAccount is whether the invitee already
// has a sign-in account (Sender.SendMemberInvite). Unlike the other flows
// this is tenant-initiated (inviter sits inside tenantID) rather than
// system-initiated. Satisfies dashmembers.InviteEmailSender.
func (s *OutboxSender) SendMemberInviteTx(ctx context.Context, tx *sql.Tx, tenantID, to, inviterEmail, tenantName, acceptURL string, hasAccount bool) error {
	if acceptURL == "" {
		return fmt.Errorf("accept_url required: refusing to enqueue member-invite email with no link")
	}
	return s.enqueueTx(ctx, tx, tenantID, TypeMemberInvite, outboxMessage{
		To:                to,
		InviterEmail:      inviterEmail,
		TenantName:        tenantName,
		InviteURL:         acceptURL,
		InviteeHasAccount: hasAccount,
	})
}
