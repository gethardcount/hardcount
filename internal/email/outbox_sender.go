package email

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The values of email_outbox.email_type. Rows keep them, so never rename one.
const (
	TypeInvoice        = "invoice"
	TypePaymentReceipt = "payment_receipt"
	TypePaymentFailed  = "payment_failed"
	// TypePaymentSetupLink asks a customer to add a payment method. An
	// operator sends it from the customer page.
	TypePaymentSetupLink = "payment_setup_link"
	TypePasswordReset    = "password_reset"
	// TypeCreditNote sends a credit note's PDF.
	TypeCreditNote = "credit_note"
	// TypeTopupOffer is the link to buy prepaid credit on an unpaid top-up.
	// Its payload names the top-up by invoice_id, because a top-up has no
	// number until it is paid.
	TypeTopupOffer = "topup_offer"
)

// outboxMessage is the payload of an email_outbox row. Each email type fills
// the fields it needs.
type outboxMessage struct {
	To string `json:"to"`
	// Cc is the customer's other billing addresses. Only emails about an
	// invoice or a credit note have any.
	Cc            []string `json:"cc,omitempty"`
	CustomerName  string   `json:"customer_name,omitempty"`
	InvoiceNumber string   `json:"invoice_number,omitempty"`
	// InvoiceID is set instead of InvoiceNumber for a top-up offer.
	InvoiceID string `json:"invoice_id,omitempty"`
	// CreditNoteNumber is set for TypeCreditNote. InvoiceNumber is then the
	// invoice that the note is for.
	CreditNoteNumber string `json:"credit_note_number,omitempty"`
	// RevokedCreditCents is the credit that a refund of a top-up took back.
	// Zero for any other credit note.
	RevokedCreditCents int64 `json:"revoked_credit_cents,omitempty"`
	// ReturnedByBank is true for the credit note of a dispute that the
	// customer's bank won. AmountCents is then what the bank returned.
	ReturnedByBank bool   `json:"returned_by_bank,omitempty"`
	AmountCents    int64  `json:"amount_cents,omitempty"`
	Currency       string `json:"currency,omitempty"`
	// CreditCents and CreditValidDays are the credit that a top-up sells, for
	// its offer and its receipt (domain.TopupCredit). A receipt without them
	// is for an ordinary invoice.
	CreditCents     int64 `json:"credit_cents,omitempty"`
	CreditValidDays *int  `json:"credit_valid_days,omitempty"`
	// TaxCents and TaxName are the tax within a top-up offer's AmountCents.
	TaxCents int64  `json:"tax_cents,omitempty"`
	TaxName  string `json:"tax_name,omitempty"`
	// Reason is why a payment failed, in words for the customer
	// (payment.customerFailureReason). Rows from an older version have
	// failure_reason instead. It is not read, because it may hold Hardcount's
	// own words, such as "reconciled: requires_payment_method".
	Reason string `json:"reason,omitempty"`
	// DeclineAsk chooses the text of a payment-failed email: "new_card" when
	// the bank refused the card for good, "confirm" when the bank wants the
	// customer to confirm the payment. Empty is the ordinary text.
	DeclineAsk domain.DeclineAsk `json:"decline_ask,omitempty"`
	// SetupURL is the Stripe Checkout page where the customer adds a payment
	// method, for TypePaymentSetupLink. OperatorNote is what the operator
	// wrote to go with it, or empty.
	SetupURL         string `json:"setup_url,omitempty"`
	OperatorNote     string `json:"operator_note,omitempty"`
	PasswordResetURL string `json:"password_reset_url,omitempty"`
	// InvoiceWrittenOff is true for an uncollectible invoice. Nothing charges
	// it and its hosted page has no Pay button (ADR-110), so the invoice email
	// offers "View invoice", not "View & pay".
	InvoiceWrittenOff bool `json:"invoice_written_off,omitempty"`
	// InvoicePaidFromCredit is true for a usage invoice, which only prepaid
	// credit can pay (domain.Invoice.PaidFromCreditOnly). Its hosted page has
	// no Pay button either, so the email says that the next credit purchase
	// pays it.
	InvoicePaidFromCredit bool `json:"invoice_paid_from_credit,omitempty"`
	// PublicToken gives access to the hosted invoice page. The email's link is
	// made from it.
	PublicToken string `json:"public_token,omitempty"`
	PDF         []byte `json:"pdf,omitempty"`
}

// topupCredit returns the credit that a top-up's receipt names, or nil for
// another receipt.
func (m outboxMessage) topupCredit() *domain.TopupCredit {
	if m.CreditCents == 0 {
		return nil
	}
	return &domain.TopupCredit{CreditCents: m.CreditCents, ValidDays: m.CreditValidDays}
}

// scrubbedPayloadKeys are removed from a row's payload once the email is sent
// or skipped: links and tokens that give access, and the PDF. Sent rows are
// kept as a record, so these would otherwise stay readable in the database.
// The other keys stay, because the invoice timeline and the list of sent
// emails show them.
//
// Add a new outboxMessage field here or to the list in
// TestOutboxMessage_EveryPayloadKeyIsClassified.
var scrubbedPayloadKeys = []string{
	"setup_url",
	"password_reset_url",
	"public_token",
	"pdf",
}

// scrubbedPayloadSQL is the payload without those keys, as SQL. It is built
// only from the constants above, so it cannot carry input.
var scrubbedPayloadSQL = `payload - '{` + strings.Join(scrubbedPayloadKeys, ",") + `}'::text[]`

// OutboxSender queues an email in email_outbox instead of sending it, and the
// Dispatcher sends it later. It implements invoice.EmailSender,
// payment.EmailReceipt and payment.EmailPaymentFailed.
type OutboxSender struct {
	store *OutboxStore
}

func NewOutboxSender(store *OutboxStore) *OutboxSender {
	return &OutboxSender{store: store}
}

// preparePayload checks the tenant and turns msg into the row's payload, for
// enqueue and enqueueTx.
func preparePayload(tenantID, emailType string, msg outboxMessage) (map[string]any, error) {
	if tenantID == "" {
		return nil, fmt.Errorf("email outbox sender: tenant_id required for %s", emailType)
	}
	// Go through JSON, so that a new field of outboxMessage is always in the
	// payload. A list of keys written by hand could miss one, and the customer
	// would get an email without its link.
	payloadBytes, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal outbox payload: %w", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return nil, fmt.Errorf("unmarshal outbox payload: %w", err)
	}
	return payload, nil
}

// enqueue queues an email in a transaction of its own. ctx must carry the
// mode, which the database writes on the row.
func (s *OutboxSender) enqueue(ctx context.Context, tenantID, emailType string, msg outboxMessage) error {
	payload, err := preparePayload(tenantID, emailType, msg)
	if err != nil {
		return err
	}
	_, err = s.store.EnqueueStandalone(ctx, tenantID, emailType, payload)
	return err
}

// enqueueTx queues an email in the caller's transaction, so a crash cannot
// keep the change and lose its email (ADR-040). The caller must use a
// savepoint, because a failed email must not undo a payment.
func (s *OutboxSender) enqueueTx(ctx context.Context, tx *sql.Tx, tenantID, emailType string, msg outboxMessage) error {
	payload, err := preparePayload(tenantID, emailType, msg)
	if err != nil {
		return err
	}
	_, err = s.store.Enqueue(ctx, tx, tenantID, emailType, payload)
	return err
}

// SendInvoice implements invoice.EmailSender.
func (s *OutboxSender) SendInvoice(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, totalCents int64, currency string, pdfBytes []byte, publicToken string, writtenOff, paidFromCredit bool) error {
	return s.enqueue(ctx, tenantID, TypeInvoice, outboxMessage{
		To:                    to,
		Cc:                    cc,
		CustomerName:          customerName,
		InvoiceNumber:         invoiceNumber,
		AmountCents:           totalCents,
		Currency:              currency,
		PublicToken:           publicToken,
		PDF:                   pdfBytes,
		InvoiceWrittenOff:     writtenOff,
		InvoicePaidFromCredit: paidFromCredit,
	})
}

// SendTopupOffer implements invoice.EmailSender. It has no PDF, because a
// top-up has no document until it is paid.
func (s *OutboxSender) SendTopupOffer(ctx context.Context, tenantID, invoiceID, to string, cc []string, customerName string, pay domain.TopupPay, credit domain.TopupCredit, currency, publicToken string) error {
	return s.enqueue(ctx, tenantID, TypeTopupOffer, outboxMessage{
		InvoiceID:       invoiceID,
		To:              to,
		Cc:              cc,
		CustomerName:    customerName,
		AmountCents:     pay.TotalCents,
		TaxCents:        pay.TaxCents,
		TaxName:         pay.TaxName,
		Currency:        currency,
		CreditCents:     credit.CreditCents,
		CreditValidDays: credit.ValidDays,
		PublicToken:     publicToken,
	})
}

// SendPaymentReceiptTx implements payment.EmailReceipt. credit is set only for
// a top-up, whose receipt says what credit was added.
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

// SendPaymentFailedTx implements payment.EmailPaymentFailed.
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

// SendPaymentSetupLink queues the email that asks a customer to add a payment
// method. operatorNote, when set, replaces the standard text.
func (s *OutboxSender) SendPaymentSetupLink(ctx context.Context, tenantID, to, customerName, operatorNote, setupURL string) error {
	// Refuse now, while the operator sees the error. Without the link, the
	// customer would get an email that promises one.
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

// SendCreditNote queues a credit note's email. invoiceNumber is the invoice
// that the note is for. There is no link, because a credit note has no hosted
// page.
func (s *OutboxSender) SendCreditNote(ctx context.Context, tenantID, to string, cc []string, customerName, creditNoteNumber, invoiceNumber string, amountCents, revokedCreditCents int64, returnedByBank bool, currency string, pdfBytes []byte) error {
	return s.enqueue(ctx, tenantID, TypeCreditNote, outboxMessage{
		To:                 to,
		Cc:                 cc,
		CustomerName:       customerName,
		CreditNoteNumber:   creditNoteNumber,
		InvoiceNumber:      invoiceNumber,
		AmountCents:        amountCents,
		RevokedCreditCents: revokedCreditCents,
		ReturnedByBank:     returnedByBank,
		Currency:           currency,
		PDF:                pdfBytes,
	})
}

// SendPasswordReset queues a password-reset email. resetURL holds the token,
// which works once.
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
