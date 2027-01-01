package email

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"log/slog"
	"slices"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

// DispatcherConfig sets how the Dispatcher runs.
type DispatcherConfig struct {
	// Interval is the wait between two batches, 5 s if zero. Sending an email
	// takes long enough that a shorter wait would gain nothing.
	Interval time.Duration
	// BatchSize is the most emails claimed at once, 5 if zero.
	BatchSize int
	// BatchTimeout limits one batch, BatchSize times PerRowBudget if zero. It
	// must be long enough for every row, and shorter than
	// ClaimLease(BatchSize).
	BatchTimeout time.Duration
}

// EmailDeliverer sends an email. *Sender implements it. ctx must carry the
// email's mode, because the seller's name and logo are read for that mode.
type EmailDeliverer interface {
	SendInvoice(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, totalCents int64, currency string, pdfBytes []byte, publicToken string, writtenOff, paidFromCredit bool) error
	SendTopupOffer(ctx context.Context, tenantID, to string, cc []string, customerName string, pay domain.TopupPay, credit domain.TopupCredit, currency, publicToken string) error
	SendPaymentReceipt(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber string, amountCents int64, currency, publicToken string, credit *domain.TopupCredit) error
	SendPaymentFailed(ctx context.Context, tenantID, to string, cc []string, customerName, invoiceNumber, reason, publicToken string, ask domain.DeclineAsk) error
	SendCreditNote(ctx context.Context, tenantID, to string, cc []string, customerName, creditNoteNumber, invoiceNumber string, amountCents, revokedCreditCents int64, returnedByBank bool, currency string, pdfBytes []byte) error
	SendPaymentSetupLink(ctx context.Context, tenantID, to, customerName, operatorNote, setupURL string) error
	SendPasswordReset(ctx context.Context, tenantID, to, displayName, resetURL string) error
}

// Dispatcher sends the emails that wait in email_outbox. Each is marked
// dispatched once its Send method returns no error.
type Dispatcher struct {
	settled InvoiceSettledChecker
	outbox  *OutboxStore
	sender  EmailDeliverer
	cfg     DispatcherConfig
	gate    leader.Gate
}

// NewDispatcher returns a dispatcher. gate lets it run only on the leader
// (ADR-114). It is a required argument, so that it cannot be forgotten; tests
// pass leader.AlwaysLead{}.
func NewDispatcher(outbox *OutboxStore, sender EmailDeliverer, cfg DispatcherConfig, gate leader.Gate) *Dispatcher {
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.BatchSize <= 0 {
		// 5 rows at 60 s each fit in BatchTimeout (300 s), which is shorter
		// than the lease (360 s). One process then sends 20 to 30 emails a
		// minute, not 60: the wait starts when the last batch ends.
		cfg.BatchSize = 5
	}
	if cfg.BatchTimeout <= 0 {
		cfg.BatchTimeout = time.Duration(cfg.BatchSize) * PerRowBudget
	}
	return &Dispatcher{outbox: outbox, sender: sender, cfg: cfg, gate: gate}
}

// Config returns the configuration with its defaults filled in.
func (d *Dispatcher) Config() DispatcherConfig { return d.cfg }

// Start runs the dispatcher until ctx ends.
func (d *Dispatcher) Start(ctx context.Context) {
	slog.InfoContext(ctx, "email outbox dispatcher started",
		"interval", d.cfg.Interval.String(),
		"batch_size", d.cfg.BatchSize,
	)
	scheduler.Run(ctx, leader.RoleEmailOutbox, d.cfg.Interval, d.gate, d.tick)
}

// tick works through one batch. An error is logged, and the next tick tries
// again.
func (d *Dispatcher) tick(ctx context.Context) {
	batchCtx, cancel := context.WithTimeout(ctx, d.cfg.BatchTimeout)
	defer cancel()

	n, err := d.outbox.ProcessBatch(batchCtx, d.cfg.BatchSize, d.handle)
	if err != nil {
		slog.ErrorContext(ctx, "email outbox dispatcher: batch error", "error", err)
		return
	}
	if n > 0 {
		slog.DebugContext(ctx, "email outbox dispatcher: batch processed", "count", n)
	}
}

// InvoiceSettledChecker tells whether the invoice of a waiting email is paid,
// voided, uncollectible or gone. Without one, no email is skipped.
type InvoiceSettledChecker interface {
	// InvoiceTerminalState returns "paid", "voided", "uncollectible", "gone",
	// or "" for an invoice in any other state. obsoleteStates says which of
	// them make an email pointless.
	InvoiceTerminalState(ctx context.Context, tenantID, invoiceNumber string) (string, error)
	// InvoiceTerminalStateByID is the same by the invoice's ID, for a top-up,
	// which has no number until it is paid.
	InvoiceTerminalStateByID(ctx context.Context, tenantID, invoiceID string) (string, error)
}

// SetSettledChecker sets the check that lets handle skip an email.
func (d *Dispatcher) SetSettledChecker(c InvoiceSettledChecker) { d.settled = c }

// obsoleteStates lists, for each email type, the invoice states in which a
// queued email is skipped. A type not listed (a receipt, a credit note) is
// always sent.
var obsoleteStates = map[string][]string{
	TypePaymentFailed: SkipReasons(),
	// Once a top-up is paid or withdrawn, its link sells nothing.
	TypeTopupOffer: SkipReasons(),
	// A voided invoice is no longer owed. After any other end, the PDF is
	// still the customer's record.
	TypeInvoice: {SkipReasonVoided},
}

// handle sends one email. Its error decides what happens to the row: with
// ErrEmailObsolete it is skipped, after a permanent error
// (IsPermanentSendError) it is given up, and after any other it is tried
// again, until MaxOutboxAttempts.
func (d *Dispatcher) handle(ctx context.Context, row OutboxRow) error {
	msg, err := decodeMessage(row.EmailType, row.Payload)
	if err != nil {
		// It would fail the same way each time, so ErrPayloadDecode gives the
		// row up now.
		return fmt.Errorf("%w: %v", ErrPayloadDecode, err)
	}

	// Skip an email that has become pointless while it waited, such as "update
	// your payment method" after the customer paid. If the state cannot be
	// read, send it: a database error must not lose an email.
	if skipIn := obsoleteStates[row.EmailType]; d.settled != nil && len(skipIn) > 0 && (msg.InvoiceNumber != "" || msg.InvoiceID != "") {
		livemodeCtx := postgres.WithLivemode(ctx, row.Livemode)
		invoice := msg.InvoiceNumber
		var state string
		var cerr error
		if invoice != "" {
			state, cerr = d.settled.InvoiceTerminalState(livemodeCtx, row.TenantID, invoice)
		} else {
			invoice = msg.InvoiceID
			state, cerr = d.settled.InvoiceTerminalStateByID(livemodeCtx, row.TenantID, invoice)
		}
		if cerr != nil {
			slog.WarnContext(ctx, "email staleness check failed — sending anyway (fail-open)",
				"outbox_id", row.ID, "email_type", row.EmailType,
				"invoice", invoice, "error", cerr)
		} else if slices.Contains(skipIn, state) {
			return &ObsoleteError{InvoiceNumber: invoice, State: state}
		}
	}

	// The dispatcher has no mode of its own, so use the row's. Without one,
	// the email would go out with no seller name or logo, and an invoice email
	// with a pay link would fail.
	ctx = postgres.WithLivemode(ctx, row.Livemode)

	switch row.EmailType {
	case TypeInvoice:
		return d.sender.SendInvoice(ctx, row.TenantID, msg.To, msg.Cc, msg.CustomerName, msg.InvoiceNumber,
			msg.AmountCents, msg.Currency, msg.PDF, msg.PublicToken, msg.InvoiceWrittenOff, msg.InvoicePaidFromCredit)
	case TypeTopupOffer:
		return d.sender.SendTopupOffer(ctx, row.TenantID, msg.To, msg.Cc, msg.CustomerName,
			domain.TopupPay{TotalCents: msg.AmountCents, TaxCents: msg.TaxCents, TaxName: msg.TaxName}, domain.TopupCredit{CreditCents: msg.CreditCents, ValidDays: msg.CreditValidDays}, msg.Currency, msg.PublicToken)
	case TypePaymentReceipt:
		return d.sender.SendPaymentReceipt(ctx, row.TenantID, msg.To, msg.Cc, msg.CustomerName, msg.InvoiceNumber,
			msg.AmountCents, msg.Currency, msg.PublicToken, msg.topupCredit())
	case TypePaymentFailed:
		// Use only msg.Reason. An email that an older version queued has a
		// failure_reason instead, which may hold Hardcount's own words
		// (outboxMessage.Reason).
		return d.sender.SendPaymentFailed(ctx, row.TenantID, msg.To, msg.Cc, msg.CustomerName, msg.InvoiceNumber,
			msg.Reason, msg.PublicToken, msg.DeclineAsk)
	case TypePaymentSetupLink:
		return d.sender.SendPaymentSetupLink(ctx, row.TenantID, msg.To, msg.CustomerName,
			msg.OperatorNote, msg.SetupURL)
	case TypePasswordReset:
		return d.sender.SendPasswordReset(ctx, row.TenantID, msg.To, msg.CustomerName, msg.PasswordResetURL)
	case TypeCreditNote:
		return d.sender.SendCreditNote(ctx, row.TenantID, msg.To, msg.Cc, msg.CustomerName,
			msg.CreditNoteNumber, msg.InvoiceNumber, msg.AmountCents, msg.RevokedCreditCents, msg.ReturnedByBank, msg.Currency, msg.PDF)
	default:
		// Try again later (ErrUnknownEmailType).
		slog.WarnContext(ctx, "email outbox: unknown email_type in this binary — retrying so a newer replica can claim it (rolling-deploy skew?)",
			"outbox_id", row.ID, "tenant_id", row.TenantID, "email_type", row.EmailType, "attempts", row.Attempts)
		return fmt.Errorf("%w — no dispatcher case in this binary", ErrUnknownEmailType)
	}
}

// decodeMessage reads a row's payload. All email types share one struct.
func decodeMessage(emailType string, payload map[string]any) (outboxMessage, error) {
	var msg outboxMessage
	if payload == nil {
		return msg, fmt.Errorf("empty payload")
	}
	// Go through JSON, so that the json tags and number types apply.
	raw, err := json.Marshal(payload)
	if err != nil {
		return msg, err
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return msg, err
	}
	if msg.To == "" {
		return msg, fmt.Errorf("%s: missing 'to'", emailType)
	}
	return msg, nil
}
