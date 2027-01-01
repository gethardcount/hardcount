// Package creditnote issues credit notes and keeps the refunds they record:
// the refund of a top-up's unused credit, a refund made in Stripe, and a
// payment lost in a dispute. It sends the card refund to Stripe, makes the
// note's PDF and reverses its share of the tax.
package creditnote

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/activity"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/money"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/tax"
)

// withoutEmpty removes the keys of md whose value is an empty string, so an
// audit row has an optional key only when there is something to say.
func withoutEmpty(md map[string]any) map[string]any {
	for k, v := range md {
		if s, ok := v.(string); ok && s == "" {
			delete(md, k)
		}
	}
	return md
}

// moneyText is an amount as this package's messages show it, such as "$60.00".
// The dashboard uses the same format.
func moneyText(cents int64, currency string) string {
	return activity.FormatMoney(activity.Money{Cents: cents, Currency: currency})
}

// createdMetadata is the metadata of a note's create audit row: what every
// path writes, and facts, the keys of this path. Empty strings are left out.
func createdMetadata(cn domain.CreditNote, facts map[string]any) map[string]any {
	md := map[string]any{
		"invoice_id":  cn.InvoiceID,
		"customer_id": cn.CustomerID,
		"total_cents": cn.TotalCents,
		"reason":      cn.Reason,
		"currency":    cn.Currency,
	}
	maps.Copy(md, facts)
	return withoutEmpty(md)
}

// issuedMetadata is the metadata of a note's credit_note.issued audit row:
// what every path writes, and facts, the keys of this path.
func issuedMetadata(cn domain.CreditNote, facts map[string]any) map[string]any {
	md := map[string]any{
		"credit_note_number":       cn.CreditNoteNumber,
		"invoice_id":               cn.InvoiceID,
		"customer_id":              cn.CustomerID,
		"total_cents":              cn.TotalCents,
		"out_of_band_amount_cents": cn.OutOfBandAmountCents,
		"revoked_credit_cents":     cn.RevokedCreditCents,
		"reason":                   cn.Reason,
		"currency":                 cn.Currency,
	}
	maps.Copy(md, facts)
	return md
}

// auditNoteTx writes an audit row about cn on tx, so it commits with the
// change it records (ADR-090). It returns the logger's error unwrapped,
// because the store that calls an emit callback wraps it.
func (s *Service) auditNoteTx(ctx context.Context, tx *sql.Tx, action string, cn domain.CreditNote, md map[string]any) error {
	return s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        action,
		ResourceType:  "credit_note",
		ResourceID:    cn.ID,
		ResourceLabel: cn.CreditNoteNumber,
		Metadata:      md,
	})
}

// InvoiceReader reads the invoices that credit notes are on.
type InvoiceReader interface {
	Get(ctx context.Context, tenantID, id string) (domain.Invoice, error)
	// LockInvoiceRowTx locks the invoice row and returns the invoice as it is
	// under the lock. Every path that records a refund made in Stripe takes
	// this lock first.
	LockInvoiceRowTx(ctx context.Context, tx *sql.Tx, tenantID, id string) (domain.Invoice, error)
	// DisputesTx returns every dispute of the payment paymentIntentID on the
	// invoice, without a lock.
	DisputesTx(ctx context.Context, tx *sql.Tx, invoiceID, paymentIntentID string) ([]domain.InvoiceDispute, error)
}

// UnbilledUsageReader reads the value of a customer's usage that no invoice
// has billed yet, per currency. internal/api gets it from the billing engine,
// so this package does not import billing.
type UnbilledUsageReader interface {
	UnbilledUsage(ctx context.Context, tenantID, customerID string) (map[string]int64, error)
}

// Refunder makes and reads card refunds at Stripe. *payment.StripeRefunder
// implements it.
//
// An idempotency key stops a repeated request from refunding twice only while
// Stripe keeps the key, which can be as little as 24 hours. So before asking
// for a refund again, look for the one that an earlier request may have made.
type Refunder interface {
	// CreateRefund asks Stripe to refund amountCents of the payment. It
	// returns the refund's ID and its status now; a pending refund settles
	// later, by webhook. creditNoteID goes into the refund's metadata as
	// hardcount_cn_id.
	//
	// An error does not always mean that no refund was made.
	// refundOutcomeUnknown and refundRequestNotRun tell which errors leave it
	// open.
	CreateRefund(ctx context.Context, paymentIntentID string, amountCents int64, idempotencyKey, creditNoteID string) (string, domain.RefundStatus, error)
	// GetRefund returns the refund's current status at Stripe.
	GetRefund(ctx context.Context, refundID string) (domain.RefundStatus, error)
	// FindRefundForCreditNote finds a succeeded or pending refund of the
	// payment that was made for the credit note (hardcount_cn_id). It returns
	// "", "" when there is none. It leaves out failed refunds: Retry refund
	// takes what this finds as the note's refund, and with a failed one it
	// would never send a new request.
	FindRefundForCreditNote(ctx context.Context, paymentIntentID, creditNoteID string) (string, domain.RefundStatus, error)
	// StripeConnected returns errs.StripeNotConnected() when the tenant has no
	// Stripe keys for ctx's mode.
	StripeConnected(ctx context.Context) error
}

// refundOutcomeUnknown reports whether Stripe may have made the refund
// although CreateRefund returned err. An error that does not say counts as
// unknown. Saving "failed" for a refund that went through would lead the
// operator to refund a second time by hand.
//
// The method is declared here because this package may not import payment.
func refundOutcomeUnknown(err error) bool {
	var oe interface{ OutcomeUnknown() bool }
	if errors.As(err, &oe) {
		return oe.OutcomeUnknown()
	}
	return true
}

// refundRequestNotRun reports whether Stripe ran nothing for the request: it
// was never sent, or Stripe refused the API key (401, or 403 for a key without
// refund permission). Stripe saves no result for such a request
// (https://docs.stripe.com/error-low-level#content-errors). So when Retry
// refund repeats a request, this error says nothing about what the earlier one
// did.
func refundRequestNotRun(err error) bool {
	var nr interface{ RequestNotRun() bool }
	return errors.As(err, &nr) && nr.RequestNotRun()
}

// refundStillUnknownError is what Retry refund answers when Stripe ran nothing
// for its request. An earlier request with the same key may still have made
// the refund, so the refunder's own message, "the customer was not refunded",
// could be false.
type refundStillUnknownError struct{ err error }

func (e *refundStillUnknownError) Error() string {
	return "stripe refund retry did not run; another request with this idempotency key may have made the refund: " + e.err.Error()
}
func (e *refundStillUnknownError) Unwrap() error        { return e.err }
func (e *refundStillUnknownError) OutcomeUnknown() bool { return true }
func (e *refundStillUnknownError) OperatorSafeMessage() string {
	return "Stripe did not run this retry, for example because the Stripe API key is missing or invalid. Another request for this refund may have gone through, so its result is unknown. Don't refund this payment in Stripe. Check the Stripe API key, then retry the refund."
}
func (e *refundStillUnknownError) OperatorErrorCode() string { return "payment_outcome_unknown" }

// issueRefundKey is the idempotency key of a note's first refund request, sent
// right after its issue commits. Retry refund sends the same key when no
// result of that request was saved.
func issueRefundKey(creditNoteID string) string { return "hardcount_cn_" + creditNoteID }

// requestKey is the idempotency key of a note's next refund request. The key
// changes only once Stripe's answer is saved. Every request before that sends
// the same key, so Stripe makes one refund. By refund status:
//
//   - none: the key of the first request (issueRefundKey), whose result was
//     not saved;
//   - unknown: the saved key of the request that got no clear answer;
//   - failed or pending: hardcount_cn_<id>_r<refund_attempt_seq>. Each saved
//     answer moves the counter, because under the old key Stripe would repeat
//     its old answer.
func requestKey(cn domain.CreditNote) string {
	switch cn.RefundStatus {
	case domain.RefundUnknown:
		return cn.RefundUnknownKey
	case domain.RefundFailed, domain.RefundPending:
		return fmt.Sprintf("hardcount_cn_%s_r%d", cn.ID, cn.RefundAttemptSeq)
	}
	return issueRefundKey(cn.ID)
}

// The log messages for a first request that made no refund: Stripe refused it,
// or Stripe ran nothing for it.
const (
	refundRefusedLog = "stripe refused the refund; the credit note's refund is 'failed' until Retry refund"
	refundNotMadeLog = "stripe did not run the refund request (no Stripe credentials could be read, or Stripe refused the API key); the credit note's refund is 'unknown' until Retry refund sends it again"
)

// CreditGranter is what a note on a top-up needs of the credit ledger.
// *credit.Service implements it.
type CreditGranter interface {
	// LockTopupGrantAndBalanceTx takes the customer's credit lock, and reads
	// the grant that the top-up paid for and what the customer can spend in
	// its currency at the time at.
	LockTopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (g domain.TopupGrant, spendableCents int64, found bool, err error)
	// RevokeForTopupNoteTx takes a note's credit from the top-up's grant. The
	// ledger entry names the note, and credit.revoked is queued.
	RevokeForTopupNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, revocation domain.TopupRevocation) error
	// TopupGrantAndBalanceTx is LockTopupGrantAndBalanceTx without the lock,
	// for figures that are only shown.
	TopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (g domain.TopupGrant, spendableCents int64, found bool, err error)
}

// TaxReverser reverses tax that was recorded at Stripe Tax for an invoice.
// *billing.Engine implements it. It always uses Stripe Tax, which has the
// transaction, even if the tenant has chosen another provider since.
type TaxReverser interface {
	ReverseTax(ctx context.Context, tenantID string, req tax.ReversalRequest) (*tax.ReversalResult, error)
}

// NumberGenerator gives the tenant's next credit note number. It runs on the
// transaction that inserts the note, so a create that is undone leaves no gap.
type NumberGenerator interface {
	NextCreditNoteNumberTx(ctx context.Context, tx *sql.Tx, tenantID string) (string, error)
}

type Service struct {
	store       Store
	invoices    InvoiceReader
	refunder    Refunder
	credits     CreditGranter
	numbers     NumberGenerator
	taxRev      TaxReverser
	auditLogger AuditTxLogger
	// clock is the server's clock, which billing uses too. One action uses one
	// time, so what it writes cannot disagree. The API and the tax retry job
	// choose that time and put it on ctx. When there is none on ctx, an entry
	// point of this service reads the clock once (clock.EnsureEffectiveNow).
	clock clock.Clock
	// For refunds made in Stripe outside Hardcount (service_stripe_refund.go).
	piInvoices   PaymentIntentInvoiceFinder
	outbox       OutboxEnqueuer
	refundReader RefundReader
	unbilled     UnbilledUsageReader
}

// AuditTxLogger writes an audit row on the caller's transaction, so a change
// and its row commit together (ADR-090).
type AuditTxLogger interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

func NewService(store Store, invoices InvoiceReader, refunder Refunder, credits CreditGranter) *Service {
	return &Service{store: store, invoices: invoices, refunder: refunder, credits: credits, clock: clock.Real()}
}

// SetAuditLogger sets what writes the audit rows of credit notes.
func (s *Service) SetAuditLogger(a AuditTxLogger) { s.auditLogger = a }

// SetClock sets the clock. Without it the service uses the machine's.
func (s *Service) SetClock(c clock.Clock) { s.clock = c }

// SetUnbilledUsageReader sets what reads the usage not invoiced yet. It is not
// an argument of NewService, because the billing engine behind it is built
// with this service.
func (s *Service) SetUnbilledUsageReader(r UnbilledUsageReader) { s.unbilled = r }

// SetNumberGenerator sets what numbers the tenant's credit notes.
func (s *Service) SetNumberGenerator(ng NumberGenerator) {
	s.numbers = ng
}

// SetTaxReverser sets what reverses tax at Stripe when a note is issued.
func (s *Service) SetTaxReverser(tr TaxReverser) {
	s.taxRev = tr
}

// CreateInput is the body of POST /v1/credit-notes: record a refund made in
// Stripe outside Hardcount as a credit note (ADR-134). It has no amount,
// because that is read from Stripe.
type CreateInput struct {
	InvoiceID string `json:"invoice_id"`
	// StripeRefundID is the refund to record. It must be of this invoice's
	// payment and not made by Hardcount. Stripe is not asked for another.
	StripeRefundID string `json:"stripe_refund_id"`
	// Reason is printed on the note. When empty, the note says "Refunded in
	// Stripe" (stripeRefundCreditNoteReason).
	Reason string `json:"reason"`
}

// errNoteNeedsARefund refuses a create that names no refund. A credit note
// does not lower what an invoice asks for, and does not add credit, so the
// message says what does.
const errNoteNeedsARefund = "send the id of a refund made in Stripe to record it as a credit note. To refund a top-up's unused credit, call POST /v1/invoices/{id}/unused-credit/refund. To give a customer credit, grant it (POST /v1/credits/grant); to correct an invoice that is not paid, void it and create a new one; to refund a paid invoice, refund it in Stripe, which Hardcount records as a credit note. To refund an invoice paid outside Stripe, other than a top-up, record the refund in your own books: no credit note records it."

// Create records a refund made in Stripe outside Hardcount as an issued credit
// note on the paid invoice (createAndIssueLinked).
func (s *Service) Create(ctx context.Context, tenantID string, input CreateInput) (domain.CreditNote, error) {
	if input.InvoiceID == "" {
		return domain.CreditNote{}, errs.Required("invoice_id")
	}
	input.StripeRefundID = strings.TrimSpace(input.StripeRefundID)
	if input.StripeRefundID == "" {
		return domain.CreditNote{}, errs.Invalid("stripe_refund_id", errNoteNeedsARefund)
	}
	link, err := s.checkLinkedStripeRefund(ctx, tenantID, input)
	if err != nil {
		return domain.CreditNote{}, err
	}
	return s.createAndIssueLinked(ctx, tenantID, input, link)
}

// withFailedCardRefundWay adds what the operator can do to the refusal of a
// refund that is more than the invoice has left, when a note's card refund
// failed. That note still counts against what is left. The refund made in
// Stripe is then often the reason Stripe refused the note's own, so it can
// only take that refund's place, not be recorded beside it.
func withFailedCardRefundWay(err error, notes []domain.CreditNote) error {
	numbers := failedCardRefunds(notes)
	var refused *errs.DomainError
	if len(numbers) == 0 || !errors.As(err, &refused) {
		return err
	}
	counts, which := "Credit note "+numbers[0]+" counts here although its card refund failed.", "it"
	if len(numbers) > 1 {
		counts, which = "Credit notes "+strings.Join(numbers, ", ")+" count here although their card refunds failed.", "one of them"
	}
	out := *refused
	out.Message = refused.Message + ". " + counts +
		" If this refund replaces all of " + which + ", attach it to that credit note instead." +
		" If it replaces part of " + which + ", dismiss this refund, pay the customer the rest outside Stripe, then mark that credit note's refund as returned another way."
	return &out
}

// RetryPendingCreditNoteTaxReversal reverses the tax of issued notes that
// still owe it, in ctx's mode and for every tenant. A note owes it when the
// first try failed, never ran because the process stopped, or had to wait
// until the invoice's own tax was recorded. Until then the tenant's tax
// reports are too high. RetryPendingTaxReversal in the invoice package does
// this for voided invoices.
//
// It returns how many notes it did and the errors of the others; one that
// fails does not stop the rest.
func (s *Service) RetryPendingCreditNoteTaxReversal(ctx context.Context, batch int) (int, []error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return 0, []error{err}
	}
	pending, err := s.store.ListPendingCreditNoteTaxReversal(ctx, batch, livemode)
	if err != nil {
		return 0, []error{fmt.Errorf("list pending credit-note tax reversals: %w", err)}
	}
	var errsOut []error
	reversed := 0
	for _, cn := range pending {
		if err := s.reversePendingTax(ctx, cn); err != nil {
			errsOut = append(errsOut, err)
			continue
		}
		reversed++
	}
	return reversed, errsOut
}

// rowBudget is the time limit for one note of the retry job: a call to Stripe
// Tax, which takes at most 92 seconds, and its write. The job then goes on to
// the next note.
const rowBudget = 5 * time.Minute

// reversePendingTax makes the tax reversal one issued note owes.
func (s *Service) reversePendingTax(ctx context.Context, cn domain.CreditNote) error {
	// Use one time for this note's work. The job puts none on ctx.
	ctx, cancel := run.Limit(clock.EnsureEffectiveNow(ctx, s.clock), rowBudget)
	defer cancel()
	// The reversal is already saved, so clear the mark. Only an earlier
	// version left a note like this, because it saved the ID and cleared the
	// mark in two writes.
	if cn.TaxTransactionID != "" {
		if err := s.store.SetTaxReversalPending(ctx, cn.TenantID, cn.ID, false); err != nil {
			return fmt.Errorf("clear tax_reversal_pending for %s: %w", cn.ID, err)
		}
		return nil
	}
	inv, err := s.invoices.Get(ctx, cn.TenantID, cn.InvoiceID)
	if err != nil {
		return fmt.Errorf("get invoice for pending tax reversal %s: %w", cn.ID, err)
	}
	// The list has only notes whose invoice has a tax transaction, and nothing
	// clears that. Reverse it also when it carried no tax, because it reported
	// the sale to Stripe's tax reports.
	return s.reverseNoteTax(ctx, cn, inv.TaxTransactionID)
}

// errNoReversal is saved as the failure when the provider returns neither a
// transaction nor an error. The reversal may not exist then, so the note still
// owes it and is tried again.
var errNoReversal = errors.New("the tax provider returned no reversal transaction")

// reverseNoteTax reverses the note's share of the invoice's tax transaction
// txnID at Stripe Tax, and saves the reversal. The first try and the retry job
// both use it. A failed try saves its message and the time of the next one,
// and returns the error.
//
// Repeating it reverses nothing twice, because each try has the same
// reference, the note's ID, and the same key, hardcount_tax_rev_<id>. Within
// 24 hours Stripe repeats its first answer. Later it refuses a second
// transaction with the same reference and names the first, which the provider
// then uses.
func (s *Service) reverseNoteTax(ctx context.Context, cn domain.CreditNote, txnID string) error {
	res, err := s.taxRev.ReverseTax(ctx, cn.TenantID, reversalFor(cn, txnID))
	if err == nil && (res == nil || res.TransactionID == "") {
		err = errNoReversal
	}
	if err != nil {
		s.recordTaxReversalFailure(ctx, cn, err)
		return fmt.Errorf("reverse the tax of credit note %s: %w", cn.ID, err)
	}
	// Stripe has made the reversal, so save it even when ctx has ended.
	saveCtx, cancel := run.Record(ctx)
	defer cancel()
	if err := s.store.SetTaxTransaction(saveCtx, cn.TenantID, cn.ID, res.TransactionID); err != nil {
		return fmt.Errorf("store tax reversal %s of credit note %s: %w", res.TransactionID, cn.ID, err)
	}
	return nil
}

// recordTaxReversalFailure saves the message of a failed reversal and the time
// of the next try (tax.NextTry). It uses the machine's time, because the job's
// list compares it with the database's now().
//
// Nothing is saved once ctx has ended, because the try was then stopped, not
// refused. If the write fails it is only logged, and the note is tried on the
// job's next run.
func (s *Service) recordTaxReversalFailure(ctx context.Context, cn domain.CreditNote, failure error) {
	if ctx.Err() != nil {
		return
	}
	ctx, cancel := run.Record(ctx)
	defer cancel()
	now := time.Now().UTC() //nolint:forbidigo // wall-clock: the sweep's list compares with now()
	if err := s.store.RecordTaxReversalFailure(ctx, cn.TenantID, cn.ID, tax.FailureText(failure), tax.NextTry(now, cn.UpdatedAt)); err != nil {
		slog.WarnContext(ctx, "could not record the failed tax reversal try; the sweep tries the note again on its next run",
			"credit_note_id", cn.ID, "error", err)
	}
}

// noteTaxTx works out the tax of a note of total on inv (splitNote). tx holds
// the invoice's credit-note lock. The tax record is read here and not taken
// from inv, which may have been read before Stripe's lines were saved.
func (s *Service) noteTaxTx(ctx context.Context, tx *sql.Tx, inv domain.Invoice, total int64, existing []domain.CreditNote) (noteTax, error) {
	rec, err := s.store.InvoiceTaxRecordTx(ctx, tx, inv.ID)
	if err != nil {
		return noteTax{}, fmt.Errorf("read the tax record of invoice %s: %w", inv.ID, err)
	}
	return splitNote(inv, rec, total, existing)
}

// reversalFor is the request to Stripe Tax for the note's reversal: line by
// line when the note has a split, else its total as a flat amount that Stripe
// splits itself.
func reversalFor(cn domain.CreditNote, originalTxnID string) tax.ReversalRequest {
	req := tax.ReversalRequest{
		OriginalTransactionID: originalTxnID,
		CreditNoteID:          cn.ID,
		InvoiceID:             cn.InvoiceID,
		Mode:                  tax.ReversalModePartial,
		GrossAmountCents:      cn.TotalCents,
	}
	for _, l := range cn.TaxLines {
		req.Lines = append(req.Lines, tax.ReversalLine{OriginalLineID: l.LineID, Reference: l.LineRef, AmountCents: l.AmountCents, TaxCents: l.TaxCents})
	}
	return req
}

// splitNoteTax works out net and tax of a note that is not split line by line:
// the invoice's share of tax in total, rounded down. A note that returns the
// rest of the invoice (rest) takes all the tax that is left, so the notes
// together reverse exactly what the invoice collected. existing is the notes
// already on the invoice, read under its credit-note lock.
func splitNoteTax(inv domain.Invoice, total int64, existing []domain.CreditNote, rest bool) (net, tax int64, err error) {
	if inv.TotalAmountCents <= 0 || inv.TaxAmountCents <= 0 {
		return total, 0, nil
	}
	_, existingTax, err := noteSums(inv.ID, existing)
	if err != nil {
		return 0, 0, err
	}
	if rest {
		tax = inv.TaxAmountCents - existingTax
	} else {
		// tax × total can pass int64 on a large invoice. big.Int division
		// rounds toward zero, as "/" does.
		tax = new(big.Int).Quo(
			new(big.Int).Mul(big.NewInt(inv.TaxAmountCents), big.NewInt(total)),
			big.NewInt(inv.TotalAmountCents),
		).Int64()
	}
	return total - tax, tax, nil
}

// hasBankReturn reports whether any of notes records a lost dispute.
func hasBankReturn(notes []domain.CreditNote) bool {
	for _, cn := range notes {
		if cn.ReturnedByBank {
			return true
		}
	}
	return false
}

// UnusedCreditRefundInput is the operator's request to refund a paid top-up's
// unused credit. It names the credit, never the cash: the cash is what that
// credit cost (topupNoteCash), but no more than the payment has left to
// return.
type UnusedCreditRefundInput struct {
	InvoiceID string
	// CreditCents is the credit to take back, at most what is unused.
	// AllUnusedCredit takes all of it instead. That is worked out inside the
	// transaction, so usage in the meantime makes the refund smaller, not
	// refused.
	CreditCents     int64
	AllUnusedCredit bool
	Reason          string
	// PaidOutOfBand says that the operator pays the cash back outside Stripe.
	// Otherwise it goes to the card, if a card paid the top-up
	// (refundGoesToTheCard). It never goes to the credit balance, which would
	// give back the credit the refund takes.
	PaidOutOfBand bool
}

// topupNoteCash is the cash for credit that a note takes back, when earlier
// notes took back alreadyRevoked. It is f(alreadyRevoked + credit) −
// f(alreadyRevoked), where f(x) = grossPaid × x / granted, rounded half to
// even.
//
// Worked out this way, all refunds of a top-up add up to what was paid and
// never more. Rounding each refund by itself does not: 3 credits bought for 2
// and refunded one at a time would pay back 3. So work out a note's cash only
// here.
func topupNoteCash(grossPaid, granted, alreadyRevoked, credit int64) int64 {
	f := func(x int64) int64 {
		if x <= 0 {
			return 0
		}
		if x >= granted {
			return grossPaid
		}
		// 0 < x < granted, so the result is below grossPaid and fits. The
		// product is worked out in 128 bits.
		v, _ := money.MulDivRoundHalfToEven(grossPaid, x, granted)
		return v
	}
	return f(alreadyRevoked+credit) - f(alreadyRevoked)
}

// unusedCreditRefundReason is the note's reason when the operator gives none.
const unusedCreditRefundReason = "Unused prepaid credit refunded"

// unusedCredit is the credit of a top-up that can still be refunded: what is
// left of its grant, but no more than the customer can spend less the usage
// that no invoice has billed yet, because that usage has used credit already.
//
// Tax and unpaid invoices are not subtracted, because they have used no
// credit. An issued invoice that still has to draw its credit would make this
// too high, so the refund is refused while there is one
// (TopupGrant.PendingDrawInvoice).
func unusedCredit(g domain.TopupGrant, spendableCents, unbilledCents int64) int64 {
	return min(g.LiveRemainingCents, max(spendableCents-unbilledCents, 0))
}

// RefundUnusedCredit refunds a paid top-up's unused credit: it takes the
// credit out of the customer's balance and returns the cash paid for it, no
// more than the payment has left to return. All the cash goes to the card, or
// all of it another way.
//
// One transaction issues the note and takes back the credit, so a crash leaves
// both or neither, and the credit is gone before any cash leaves. The card
// refund and the tax reversal are sent to Stripe after the commit. A job
// retries a failed reversal. Nothing retries the card refund by itself: the
// note shows among the refunds that need attention, and only Retry refund
// sends it again.
//
// It is refused while a dispute on the payment is open, and while a refund
// made in Stripe on the invoice is not settled. A dispute can still open
// during the request, and no lock can stop that, because Stripe opens it
// before its webhook arrives. Stripe then refuses the card refund, and
// "returned another way" ends it.
//
// It locks in the order at the top of topup.go. A refund made in Stripe takes
// the invoice row before the credit-note lock, and this the other way round,
// but the two cannot deadlock: the row lock here is FOR KEY SHARE, which does
// not wait for FOR NO KEY UPDATE.
func (s *Service) RefundUnusedCredit(ctx context.Context, tenantID string, input UnusedCreditRefundInput) (domain.CreditNote, error) {
	ctx = clock.EnsureEffectiveNow(ctx, s.clock) // one instant for the whole refund
	inv, unbilled, err := s.checkUnusedCreditRefund(ctx, tenantID, input)
	if err != nil {
		return domain.CreditNote{}, err
	}
	// Refuse now when Stripe is not connected. Otherwise the note would take
	// the credit, and then its refund would fail.
	toCard := refundGoesToTheCard(input, inv)
	if toCard {
		if err := s.refunder.StripeConnected(ctx); err != nil {
			return domain.CreditNote{}, err
		}
	}

	// From here on, the client must not be able to cancel. Stopping between
	// the commit and the call to Stripe would leave the credit taken and the
	// refund never sent.
	ctx, cancel := run.Detach(ctx, stepsBudget)
	defer cancel()
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("begin unused credit refund tx: %w", err)
	}
	defer postgres.Rollback(tx)

	locked, err := s.store.LockNotesTx(ctx, tx, tenantID, inv.ID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	topup, err := s.lockPaidTopupTx(ctx, tx, tenantID, inv, unbilled)
	if err != nil {
		return domain.CreditNote{}, err
	}
	plan, err := s.planUnusedCreditRefundTx(ctx, tx, tenantID, inv, input, locked.notes, topup)
	if err != nil {
		return domain.CreditNote{}, err
	}
	if toCard && plan.disputeLost {
		// Stripe refuses a card refund after a lost dispute. Ask the operator
		// to say that the money goes back another way. Choosing it for them
		// would record a payment nobody made.
		return domain.CreditNote{}, errs.Invalid("paid_out_of_band", fmt.Sprintf(
			"The customer's bank reversed this payment in a dispute, so nothing more can go back to the card; if you pay the %s back another way, send paid_out_of_band as true.",
			moneyText(plan.cashCents, inv.Currency)))
	}
	split, err := s.noteTaxTx(ctx, tx, inv, plan.cashCents, locked.notes)
	if err != nil {
		return domain.CreditNote{}, err
	}
	note, lines := unusedCreditRefundNote(inv, split, input.Reason, plan.creditCents, plan.cashCents, toCard)
	cn, err := s.issueNoteTx(ctx, tx, tenantID, inv, locked, note, lines)
	if err != nil {
		return domain.CreditNote{}, err
	}

	if err := s.auditIssuedTx(ctx, tx, cn, map[string]any{
		"refund_amount_cents": cn.RefundAmountCents,
		"grant_id":            topup.GrantID,
	}); err != nil {
		return domain.CreditNote{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.CreditNote{}, fmt.Errorf("commit unused credit refund tx: %w", err)
	}

	return s.callStripeAfterIssue(ctx, tenantID, cn, inv)
}

// checkUnusedCreditRefund makes the checks of an unused credit refund that
// need no transaction: the request, and that the invoice is a paid top-up. It
// also reads the usage not invoiced yet, which counts as credit already used.
func (s *Service) checkUnusedCreditRefund(ctx context.Context, tenantID string, input UnusedCreditRefundInput) (inv domain.Invoice, unbilledCents int64, err error) {
	if input.InvoiceID == "" {
		return domain.Invoice{}, 0, errs.Required("invoice_id")
	}
	if !input.AllUnusedCredit && input.CreditCents <= 0 {
		return domain.Invoice{}, 0, errs.Invalid("credit_cents", "credit_cents is not a positive amount of credit; send a positive amount, or set all_unused_credit.")
	}
	inv, err = s.invoices.Get(ctx, tenantID, input.InvoiceID)
	if err != nil {
		return domain.Invoice{}, 0, err
	}
	if inv.BillingReason != domain.BillingReasonTopup {
		return domain.Invoice{}, 0, errs.Invalid("invoice_id", "This invoice is not a top-up, so it has no prepaid credit to refund. To record a refund made in Stripe on it, send that refund's stripe_refund_id to POST /v1/credit-notes.")
	}
	// Check the status before the transaction. That is safe because a paid
	// top-up stays paid: it cannot be voided. An unpaid top-up is a draft that
	// gave no credit, and a top-up is never written off.
	switch {
	case inv.Status == domain.InvoiceVoided:
		return domain.Invoice{}, 0, errs.InvalidState("This top-up was withdrawn before it was paid, so it granted no credit to refund.")
	case !inv.PaidAndSucceeded():
		return domain.Invoice{}, 0, errs.InvalidState("This top-up is not paid, so it granted no credit to refund.")
	}
	unbilledCents, err = s.UnbilledUsageCents(ctx, tenantID, inv)
	if err != nil {
		return domain.Invoice{}, 0, fmt.Errorf("read unbilled usage for the unused credit refund: %w", err)
	}
	return inv, unbilledCents, nil
}

// unusedCreditRefundPlan is what an unused credit refund would do, as far as
// planUnusedCreditRefundTx got before it refused.
type unusedCreditRefundPlan struct {
	topup       paidTopup
	disputeLost bool // the bank won a dispute on the payment
	// leftToReturn is what the payment has left to return
	// (amountLeftToReturn). Use it only when leftToReturnKnown is true: a
	// refund refused before reading it has 0 here, which does not mean that
	// all was returned.
	leftToReturn      int64
	leftToReturnKnown bool
	// creditCents is the credit the refund takes back, and cashCents the cash
	// it returns. The card can always take that cash, unless disputeLost.
	creditCents, cashCents int64
}

// planUnusedCreditRefundTx works out an unused credit refund on tx. It refuses
// while a dispute is open, a refund made in Stripe is not settled, or an
// invoice still has to draw on the grant. Then it works out the credit and the
// cash. With a refusal it returns the plan as far as it got.
//
// The refund calls it after taking its locks, and the preview without any.
func (s *Service) planUnusedCreditRefundTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, input UnusedCreditRefundInput, existing []domain.CreditNote, topup paidTopup) (unusedCreditRefundPlan, error) {
	plan := unusedCreditRefundPlan{topup: topup}
	// Read the payment's disputes once, so that the refusal for an open one
	// and disputeLost agree.
	open, lost, err := s.disputeStateTx(ctx, tx, inv.ID, inv.StripePaymentIntentID)
	if err != nil {
		return plan, err
	}
	if err := s.unusedCreditRefundMayRunTx(ctx, tx, tenantID, inv, open); err != nil {
		return plan, err
	}
	plan.disputeLost = lost
	if number := topup.PendingDrawInvoice; number != "" {
		return plan, errs.InvalidState(fmt.Sprintf(
			"Invoice %s draws this credit at the next collection pass; try again once that pass has run.", number))
	}
	stripeCents, err := s.store.StripeRefundsWithNoNoteTx(ctx, tx, inv.ID, "")
	if err != nil {
		return plan, err
	}
	if plan.leftToReturn, err = amountLeftToReturn(inv, existing, stripeCents); err != nil {
		return plan, err
	}
	plan.leftToReturnKnown = true
	plan.creditCents, plan.cashCents, err = creditToRevoke(input, topup, plan.leftToReturn, inv.Currency)
	return plan, err
}

// PreviewUnusedCreditRefund shows what a refund of the top-up's unused credit
// would do. It runs the refund's own checks and plan on a read-only
// transaction without locks. When the refund would be refused, Refused has the
// code and message, and the figures are those worked out before the refusal.
//
// It proposes where the cash goes, and the dashboard sends that with the
// refund: another way for a top-up that no card paid or after a lost dispute,
// else the card. It ignores the destination and reason in input. It returns
// errs.ErrNotFound when there is no such invoice.
func (s *Service) PreviewUnusedCreditRefund(ctx context.Context, tenantID string, input UnusedCreditRefundInput) (domain.UnusedCreditRefundPreview, error) {
	ctx = clock.EnsureEffectiveNow(ctx, s.clock)
	inv, unbilled, err := s.checkUnusedCreditRefund(ctx, tenantID, input)
	if err != nil {
		return refusedPreview(domain.UnusedCreditRefundPreview{}, err)
	}
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return domain.UnusedCreditRefundPreview{}, err
	}
	defer postgres.Rollback(tx)
	// Postgres now refuses any write or row lock that a step might make. It
	// does not refuse the customer's credit lock, which is an advisory lock.
	// So read the grant with readPaidTopupTx and never with lockPaidTopupTx,
	// or the preview would wait for everything that changes the customer's
	// credit.
	if _, err := tx.ExecContext(ctx, `SET TRANSACTION READ ONLY`); err != nil {
		return domain.UnusedCreditRefundPreview{}, err
	}
	existing, err := s.store.ListByInvoiceTx(ctx, tx, inv.ID)
	if err != nil {
		return domain.UnusedCreditRefundPreview{}, err
	}
	topup, err := s.readPaidTopupTx(ctx, tx, tenantID, inv, unbilled)
	if err != nil {
		return domain.UnusedCreditRefundPreview{}, err
	}
	plan, err := s.planUnusedCreditRefundTx(ctx, tx, tenantID, inv, input, existing, topup)
	p := domain.UnusedCreditRefundPreview{
		Currency:          inv.Currency,
		PaidByCard:        inv.HasCardPayment(),
		UnusedCreditCents: plan.topup.unused,
		RefundCents:       plan.cashCents,
		PaidOutOfBand:     !inv.HasCardPayment() || plan.disputeLost,
	}
	if plan.leftToReturnKnown {
		p.AlreadyReturnedCents = inv.TotalAmountCents - plan.leftToReturn
		// cashCents is 0 when the plan stopped before working it out.
		p.TakesAll = plan.cashCents > 0 && plan.cashCents == plan.leftToReturn
	}
	// A refund to the card is refused while Stripe is not connected. Ask after
	// the transaction has ended, because the check takes a connection of its
	// own.
	postgres.Rollback(tx)
	if err == nil && !p.PaidOutOfBand {
		err = s.refunder.StripeConnected(ctx)
	}
	return refusedPreview(p, err)
}

// refusedPreview puts the code and message of a refusal on the preview. Any
// other error is returned as an error.
func refusedPreview(p domain.UnusedCreditRefundPreview, err error) (domain.UnusedCreditRefundPreview, error) {
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, errs.ErrInvalidState) && !errors.Is(err, errs.ErrValidation) {
		return domain.UnusedCreditRefundPreview{}, err
	}
	code := errs.Code(err)
	switch {
	case code != "":
	case errors.Is(err, errs.ErrInvalidState):
		code = "invalid_state"
	default:
		code = "validation_error"
	}
	var de *errs.DomainError
	msg := err.Error()
	if errors.As(err, &de) && de.Message != "" {
		msg = de.Message
	}
	p.Refused = &domain.PreviewRefusal{Code: code, Message: msg}
	return p, nil
}

// unusedCreditRefundMayRunTx refuses an unused credit refund while the
// customer's bank holds a dispute on the payment, and while a refund made in
// Stripe on the invoice is not settled, because that refund may be this money
// (ADR-134). A lost dispute does not stop it: the refund returns only what the
// payment has left, and none of it to the card.
func (s *Service) unusedCreditRefundMayRunTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, disputeOpen bool) error {
	if disputeOpen {
		return errs.InvalidState("The customer's bank is disputing this payment, so it can't be refunded while the dispute is open; answer the dispute in Stripe, and refund the unused credit if you win.").WithCode("payment_disputed")
	}
	return s.refundBlockedByStripeRefund(ctx, tx, tenantID, inv.ID, blockUnusedCreditRefund)
}

// creditToRevoke works out the credit that an unused credit refund takes back
// and the cash it returns. The credit is what was asked for, or all that is
// unused. The cash is what that credit cost, but no more than leftToReturn.
//
// A refund that returns all of leftToReturn must take all the unused credit,
// so no credit is left from a payment returned in full. Asking for less is
// then refused, and the operator sends all_unused_credit instead.
func creditToRevoke(input UnusedCreditRefundInput, topup paidTopup, leftToReturn int64, currency string) (credit, cash int64, err error) {
	amount := func(cents int64) string { return moneyText(cents, currency) }
	if leftToReturn <= 0 {
		return 0, 0, errs.InvalidState("This payment has already been returned in full.")
	}
	if topup.unused <= 0 {
		return 0, 0, errs.InvalidState("This top-up has no unused credit: it is used, expired or already refunded.")
	}
	credit = input.CreditCents
	if input.AllUnusedCredit {
		credit = topup.unused
	}
	if credit > topup.unused {
		return 0, 0, errs.Invalid("credit_cents", fmt.Sprintf(
			"Only %s of the %s of credit asked for is unused (usage not invoiced yet counts as used), refundable for %s; ask for that much or less.",
			amount(topup.unused), amount(credit), amount(min(topup.cashFor(topup.unused), leftToReturn))))
	}
	cash = min(topup.cashFor(credit), leftToReturn)
	if cash == 0 {
		// Refuse credit that is worth less than a cent: the note would take it
		// for nothing. Asking for more at once loses nothing, because all
		// refunds add up exactly (topupNoteCash).
		return 0, 0, errs.Invalid("credit_cents", "That much credit refunds less than one cent at the price paid; refund more credit at once.")
	}
	if cash == leftToReturn && credit < topup.unused {
		// Return the figures with the refusal, so the preview can show what
		// all_unused_credit would refund.
		return topup.unused, cash, errs.Invalid("credit_cents", fmt.Sprintf(
			"This refund returns the last of the payment, so it takes all %s of unused credit; send all_unused_credit.", amount(topup.unused)))
	}
	return credit, cash, nil
}

// failedCardRefunds returns the numbers of the notes whose card refund failed
// and may still be sent again.
func failedCardRefunds(notes []domain.CreditNote) (numbers []string) {
	for _, cn := range notes {
		if cn.Status != domain.CreditNoteVoided && cn.RefundStatus == domain.RefundFailed && cn.RefundAmountCents > 0 {
			numbers = append(numbers, cn.CreditNoteNumber)
		}
	}
	return numbers
}

// refundGoesToTheCard reports whether an unused credit refund sends its cash
// to the card. It does, unless no card paid the top-up or the operator pays it
// back another way.
func refundGoesToTheCard(input UnusedCreditRefundInput, inv domain.Invoice) bool {
	return inv.HasCardPayment() && !input.PaidOutOfBand
}

// unusedCreditRefundNote is the note of an unused credit refund, without a
// number yet: credit taken back for cash, all to the card or all another way.
// The cash has the top-up's tax in it, because the price per credit does.
func unusedCreditRefundNote(inv domain.Invoice, split noteTax, reason string, credit, cash int64, toCard bool) (domain.CreditNote, []domain.CreditNoteLineItem) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = unusedCreditRefundReason
	}
	header := domain.CreditNote{
		InvoiceID:          inv.ID,
		CustomerID:         inv.CustomerID,
		Status:             domain.CreditNoteDraft, // issued by issueNoteTx, same tx
		Reason:             reason,
		SubtotalCents:      split.net,
		TaxAmountCents:     split.tax,
		TaxLines:           split.lines,
		TotalCents:         cash,
		RevokedCreditCents: credit,
		Currency:           inv.Currency,
		RefundStatus:       domain.RefundNone,
	}
	if toCard {
		header.RefundAmountCents = cash
	} else {
		header.OutOfBandAmountCents = cash
	}
	line := domain.CreditNoteLineItem{
		Description:     "Refund for " + activity.FormatMoney(activity.Money{Cents: credit, Currency: inv.Currency}) + " of unused prepaid credit",
		Quantity:        1,
		UnitAmountCents: cash,
		AmountCents:     cash,
	}
	return header, []domain.CreditNoteLineItem{line}
}

// disputeStateTx says whether the payment has a dispute that the bank still
// holds (open, an appeal included), and whether the bank won one (lost). An
// inquiry is neither. Disputes of another payment of the invoice do not count,
// and an invoice with no PaymentIntent has none.
//
// It takes no lock. FOR SHARE here, under the credit-note lock, would deadlock
// with the code that records a dispute, which writes the dispute's row before
// it takes that lock.
func (s *Service) disputeStateTx(ctx context.Context, tx *sql.Tx, invoiceID, paymentIntentID string) (open, lost bool, err error) {
	if paymentIntentID == "" {
		return false, false, nil
	}
	disputes, err := s.invoices.DisputesTx(ctx, tx, invoiceID, paymentIntentID)
	for _, d := range disputes {
		open = open || (!d.Status.Inquiry() && !d.Status.Closed())
		lost = lost || d.Status == domain.DisputeLost
	}
	return open, lost, err
}

// paymentLost reports whether the bank won a dispute on the invoice's own
// payment. It reads on a transaction of its own.
func (s *Service) paymentLost(ctx context.Context, tenantID string, inv domain.Invoice) (bool, error) {
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	_, lost, err := s.disputeStateTx(ctx, tx, inv.ID, inv.StripePaymentIntentID)
	return lost, err
}

// stepsBudget is the time limit for recording a refund made in Stripe, and for
// an unused credit refund. Both run on a ctx that the client cannot cancel. It
// covers the transaction and the Stripe calls after it
// (docs/dev/code-standard.md). Five minutes is more than three Stripe calls
// can take, so a call that can still succeed is not cut off.
const stepsBudget = 5 * time.Minute

func (s *Service) Get(ctx context.Context, tenantID, id string) (domain.CreditNote, error) {
	return s.store.Get(ctx, tenantID, id)
}

// GetWithLineItems returns a credit note with its lines.
func (s *Service) GetWithLineItems(ctx context.Context, tenantID, id string) (domain.CreditNote, []domain.CreditNoteLineItem, error) {
	cn, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.CreditNote{}, nil, err
	}
	items, err := s.store.ListLineItems(ctx, tenantID, id)
	if err != nil {
		return domain.CreditNote{}, nil, err
	}
	return cn, items, nil
}

func (s *Service) List(ctx context.Context, filter ListFilter) ([]domain.CreditNote, error) {
	return s.store.List(ctx, filter)
}

// ListIssuedForInvoice returns every issued credit note on the invoice, newest
// first and with no page limit, for the invoice's PDF.
func (s *Service) ListIssuedForInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error) {
	return s.store.ListIssuedByInvoice(ctx, tenantID, invoiceID)
}

// Count counts the credit notes the filter matches, ignoring its limit and
// offset.
func (s *Service) Count(ctx context.Context, filter ListFilter) (int, error) {
	return s.store.Count(ctx, filter)
}

// Stats counts the credit notes by status, and adds up the money of the issued
// ones per currency.
func (s *Service) Stats(ctx context.Context, tenantID string) (Stats, error) {
	return s.store.Stats(ctx, tenantID)
}

// IssuedCreditedCents adds up the issued credit notes on an invoice. Those
// have reversed their own share of its tax, so voiding the invoice reverses
// only the rest. A note that was never issued has reversed nothing, so it must
// not count.
func (s *Service) IssuedCreditedCents(ctx context.Context, tenantID, invoiceID string) (int64, error) {
	return s.store.IssuedNotesCents(ctx, tenantID, invoiceID)
}

// auditIssuedTx writes the credit_note.issued audit row on tx. facts is the
// keys that the issuing path adds.
func (s *Service) auditIssuedTx(ctx context.Context, tx *sql.Tx, cn domain.CreditNote, facts map[string]any) error {
	if err := s.auditNoteTx(ctx, tx, "credit_note.issued", cn, issuedMetadata(cn, facts)); err != nil {
		return fmt.Errorf("audit emission: %w", err)
	}
	return nil
}

// callStripeAfterIssue makes the two calls to Stripe that follow a note's
// issue: the card refund (sendIssueRefund) and the tax reversal
// (reverseNoteTax). Call it after the commit. Each result is saved on the
// note, which is returned as saved. A job retries the reversal, but only Retry
// refund sends the card refund again.
func (s *Service) callStripeAfterIssue(ctx context.Context, tenantID string, cn domain.CreditNote, inv domain.Invoice) (domain.CreditNote, error) {
	s.sendIssueRefund(ctx, tenantID, cn, inv)

	// Reverse the note's share of the tax, so the tenant's tax reports show
	// the lower sale. A failed try is retried by the job. A lost dispute's
	// note reverses none (RevokeForLostDisputeTx).
	if inv.TaxTransactionID != "" && cn.TaxTransactionID == "" && cn.TotalCents > 0 && !cn.ReturnedByBank {
		if err := s.reverseNoteTax(ctx, cn, inv.TaxTransactionID); err != nil {
			slog.ErrorContext(ctx, "tax reversal failed; the sweep retries it while the credit note is marked tax_reversal_pending",
				"credit_note_id", cn.ID,
				"invoice_id", cn.InvoiceID,
				"tax_transaction_id", inv.TaxTransactionID,
				"error", err)
		}
	}

	// The note is issued, so an error here must not tell the caller that
	// nothing happened. Read it on a context that outlives ctx.
	rctx, cancel := run.Record(ctx)
	defer cancel()
	return s.store.Get(rctx, tenantID, cn.ID)
}

// sendIssueRefund asks Stripe for the card refund of an unused credit refund's
// note, and saves the answer. A note that records a refund made in Stripe
// already holds its refund, so it is skipped. After this, a failed or unknown
// refund waits for Retry refund, and a pending one for its webhook.
func (s *Service) sendIssueRefund(ctx context.Context, tenantID string, cn domain.CreditNote, inv domain.Invoice) {
	if inv.PaymentStatus != domain.PaymentSucceeded || cn.RefundAmountCents <= 0 || cn.StripeRefundID != "" || !inv.HasCardPayment() {
		return
	}
	unknownKey := ""
	// answer is true when Stripe answered with a refund or a refusal. Saving
	// it then moves refund_attempt_seq.
	answer := false
	idempotencyKey := issueRefundKey(cn.ID)
	refundID, refStatus, err := s.refunder.CreateRefund(ctx, inv.StripePaymentIntentID, cn.RefundAmountCents, idempotencyKey, cn.ID)
	switch {
	case err != nil && refundOutcomeUnknown(err):
		// No clear answer: Stripe may have refunded the customer. Saving
		// "failed" would lead the operator to refund again by hand. Keep the
		// key, because Retry refund must send the same one.
		slog.ErrorContext(ctx, "stripe refund result unknown: the customer may have been refunded; the credit note's refund is 'unknown' until Retry refund checks Stripe",
			"credit_note_id", cn.ID, "idempotency_key", idempotencyKey, "error", err)
		cn.RefundStatus = domain.RefundUnknown
		unknownKey = idempotencyKey
	case err != nil && refundRequestNotRun(err):
		// Stripe ran nothing for this request. That is still no answer: a
		// Retry refund may have sent the same key, and Stripe may have run
		// that one. Keep the key.
		slog.ErrorContext(ctx, refundNotMadeLog, "credit_note_id", cn.ID, "error", err)
		cn.RefundStatus = domain.RefundUnknown
		unknownKey = idempotencyKey
	case err != nil:
		// Stripe refused. This is an error in the log, because the customer
		// does not get their money until the operator acts.
		slog.ErrorContext(ctx, refundRefusedLog, "credit_note_id", cn.ID, "error", err)
		cn.RefundStatus, answer = domain.RefundFailed, true
	default:
		cn.StripeRefundID = refundID
		// Save Stripe's status, succeeded or pending. A webhook settles a
		// pending one.
		cn.RefundStatus, answer = refStatus, true
	}
	// Save the status even when ctx has ended, because Stripe may have made
	// the refund. An audit row is written when the status moved: the
	// credit_note.issued row does not say whether the money went back.
	wctx, cancel := run.Record(ctx)
	defer cancel()
	emit := func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error {
		if !changed {
			return nil
		}
		return s.auditNoteTx(wctx, tx, domain.AuditActionUpdate, updated, map[string]any{
			"action":              "refund_status_changed",
			"refund_status":       string(updated.RefundStatus),
			"prior_refund_status": string(prior),
			"stripe_refund_id":    updated.StripeRefundID,
			"invoice_id":          updated.InvoiceID,
			"customer_id":         updated.CustomerID,
		})
	}
	// This write is skipped when a Retry refund has saved an answer since the
	// issue. If a refund from Stripe is then on no note, the store logs that
	// as an error. The request still returns the issued note: with an error, a
	// client could send it again and issue a second note.
	werr := s.store.UpdateRefundStatusAudited(wctx, tenantID, cn.ID, RefundStatusWrite{Status: cn.RefundStatus, StripeRefundID: cn.StripeRefundID, ExpectedPriorRefundID: "", ExpectedSeq: cn.RefundAttemptSeq, Answer: answer, UnknownKey: unknownKey, By: domain.MoveByIssue}, emit)
	if _, notRecorded := errors.AsType[*RefundNotRecordedError](werr); werr != nil && !notRecorded {
		// Do not fail the request, because the note is issued. Its refund
		// stays none, which needs attention after an hour. Retry refund then
		// finds the refund at Stripe instead of making a second one.
		slog.ErrorContext(ctx, "failed to persist refund status after the refund leg ran; the credit note will show in refunds needing attention — retry the refund",
			"credit_note_id", cn.ID, "refund_status", cn.RefundStatus,
			"stripe_refund_id", cn.StripeRefundID, "error", werr)
	}
}

// RetryRefund sends a credit note's card refund to Stripe again, when it
// failed, got no clear answer (unknown), is still pending, or has no saved
// result (none). The note stays issued. In order, it:
//
//  1. refuses what cannot be retried (retryableRefund);
//  2. reads the refund the note holds, unless its status is unknown
//     (readStoredRefund);
//  3. uses a refund that Stripe already made for this note
//     (adoptFromStripe);
//  4. chooses the request's key and, after a failed or pending refund,
//     claims the note (claimKey);
//  5. sends the request and saves Stripe's answer (send).
//
// Steps 2 and 3 come before any request, so no second refund is made while the
// first may exist. The key alone does not ensure that, because Stripe forgets
// it after 24 hours. The search finds a refund made with any key.
func (s *Service) RetryRefund(ctx context.Context, tenantID, id string) (domain.CreditNote, error) {
	p, err := s.retryableRefund(ctx, tenantID, id)
	if err != nil {
		return domain.CreditNote{}, err
	}
	if cn, done, err := p.readStoredRefund(ctx); done || err != nil {
		return cn, err
	}
	if cn, found, err := p.adoptFromStripe(ctx); found || err != nil {
		return cn, err
	}
	if err := p.claimKey(ctx); err != nil {
		return domain.CreditNote{}, err
	}
	return p.send(ctx)
}

// retryPress is one press of Retry refund: the note and invoice it read, the
// key it sends, and whether it claimed the note.
type retryPress struct {
	s        *Service
	tenantID string
	cn       domain.CreditNote
	inv      domain.Invoice
	key      string
	claimed  bool
}

// retryableRefund reads the note and its invoice, and refuses a refund that
// cannot be retried. A refusal changes nothing. In order, it refuses:
//
//   - a refund already returned another way;
//   - a note that is not issued;
//   - a status that cannot be retried;
//   - a note with no card refund;
//   - when Stripe is not connected;
//   - while a refund made in Stripe on the invoice is not settled;
//   - a payment the bank took back in a dispute;
//   - an invoice that no card paid.
func (s *Service) retryableRefund(ctx context.Context, tenantID, id string) (*retryPress, error) {
	cn, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if cn.ReturnedAnotherWayAt != nil {
		return nil, errReturnedAnotherWay
	}
	if cn.Status != domain.CreditNoteIssued {
		return nil, errs.InvalidState(fmt.Sprintf(
			"can only retry refund on issued credit notes (current status: %s)", cn.Status))
	}
	switch cn.RefundStatus {
	case domain.RefundFailed, domain.RefundPending:
		// Can be retried. claimKey moves it to unknown before the request.
	case domain.RefundUnknown:
		// The store saves the key with the status, so a row without one was
		// written by something else. Do not send another key: it could start a
		// second refund.
		if cn.RefundUnknownKey == "" {
			return nil, fmt.Errorf("credit note %s: refund_status unknown with no stored request key; check the payment in Stripe before refunding", cn.ID)
		}
	case domain.RefundNone:
		// The first request has no saved result: the process stopped after the
		// issue, or the request is still running. The search finds a refund it
		// made. If there is none, the request is sent again with its own key.
	case domain.RefundSucceeded:
		return nil, errs.InvalidState("refund already succeeded — nothing to retry")
	default:
		return nil, errs.InvalidState(fmt.Sprintf(
			"cannot retry refund with status %q (refund leg did not run on this CN)", cn.RefundStatus))
	}
	if cn.RefundAmountCents <= 0 {
		return nil, errs.InvalidState("this credit note has no card refund to retry")
	}
	if err := s.refunder.StripeConnected(ctx); err != nil {
		return nil, err
	}
	inv, err := s.invoices.Get(ctx, tenantID, cn.InvoiceID)
	if err != nil {
		return nil, fmt.Errorf("get invoice: %w", err)
	}
	// A refund made in Stripe that is not settled yet may already be the one
	// this retry would send (ADR-134).
	if err := s.refundBlockedByStripeRefund(ctx, nil, tenantID, cn.InvoiceID, blockRetry); err != nil {
		return nil, err
	}
	// After a lost dispute the customer already has the money, and Stripe
	// would refuse a refund.
	if lost, err := s.paymentLost(ctx, tenantID, inv); err != nil {
		return nil, err
	} else if lost {
		return nil, errs.InvalidState("The customer's bank reversed this payment in a dispute, so nothing more can go back to the card; mark this refund as returned another way, since the bank returned the money.")
	}
	// No card paid the invoice, so Stripe cannot refund it. The operator pays
	// the customer another way and marks that (MarkRefundReturnedAnotherWay).
	if !inv.HasCardPayment() {
		if !inv.PaidOutOfBand {
			return nil, errs.InvalidState("invoice has no PaymentIntent — refund cannot be processed via Stripe")
		}
		return nil, errs.InvalidState("This invoice was paid outside Stripe, so this card refund can never succeed. Once you have paid the customer back another way, mark the refund as returned another way.")
	}
	return &retryPress{s: s, tenantID: tenantID, cn: cn, inv: inv}, nil
}

// readStoredRefund reads the refund the note holds from Stripe. When it is:
//
//   - succeeded: save that, and end the retry;
//   - pending: save that, and refuse, because a second refund must not be made
//     while one is in flight;
//   - failed: save nothing and go on. The claim compares the status this press
//     read, so saving failed over a pending would make the claim lose.
//
// It reads nothing when the note holds no refund. It also skips an unknown
// status: the refund such a note holds is one Stripe already reported failed.
func (p *retryPress) readStoredRefund(ctx context.Context) (domain.CreditNote, bool, error) {
	cn := p.cn
	if cn.StripeRefundID == "" || cn.RefundStatus == domain.RefundUnknown {
		return domain.CreditNote{}, false, nil
	}
	provStatus, gerr := p.s.refunder.GetRefund(ctx, cn.StripeRefundID)
	if gerr != nil {
		return domain.CreditNote{}, false, fmt.Errorf("reconcile refund with provider: %w", gerr)
	}
	if provStatus != domain.RefundFailed {
		// Compare the status too. Another press may have claimed the note
		// since this one read it. A claim keeps the refund ID and the counter,
		// so only the status shows it.
		if perr := p.s.store.UpdateRefundStatusAudited(ctx, p.tenantID, cn.ID, RefundStatusWrite{Status: provStatus, StripeRefundID: cn.StripeRefundID, ExpectedPriorRefundID: cn.StripeRefundID, ExpectedSeq: cn.RefundAttemptSeq, ExpectedStatus: cn.RefundStatus, By: domain.MoveByRetry}, p.audit(ctx, map[string]any{"reconciled_from_provider": true})); perr != nil {
			return domain.CreditNote{}, false, fmt.Errorf("persist reconciled refund status: %w", perr)
		}
	}
	switch provStatus {
	case domain.RefundSucceeded:
		cn, err := p.s.store.Get(ctx, p.tenantID, cn.ID)
		return cn, true, err
	case domain.RefundPending:
		return domain.CreditNote{}, true, errs.InvalidState(fmt.Sprintf(
			"refund %s is still processing at Stripe — no new refund was created; it settles via webhook, or retry later", cn.StripeRefundID))
	}
	return domain.CreditNote{}, false, nil
}

// adoptFromStripe looks for a refund that Stripe made for this note and saves
// it, instead of asking for another. An earlier request may have made one
// although its answer was lost, with a key that Stripe has since forgotten.
// Every request carries hardcount_cn_id, so the search finds it. It does not
// find failed refunds, so the failed one a note holds is never taken again.
func (p *retryPress) adoptFromStripe(ctx context.Context) (domain.CreditNote, bool, error) {
	cn := p.cn
	foundID, foundStatus, ferr := p.s.refunder.FindRefundForCreditNote(ctx, p.inv.StripePaymentIntentID, cn.ID)
	if ferr != nil {
		return domain.CreditNote{}, false, fmt.Errorf("search provider refunds: %w", ferr)
	}
	if foundID == "" {
		return domain.CreditNote{}, false, nil
	}
	if perr := p.s.store.UpdateRefundStatusAudited(ctx, p.tenantID, cn.ID, RefundStatusWrite{Status: foundStatus, StripeRefundID: foundID, ExpectedPriorRefundID: cn.StripeRefundID, ExpectedSeq: cn.RefundAttemptSeq, Answer: true, By: domain.MoveByRetry}, p.audit(ctx, map[string]any{"adopted_from_provider": true})); perr != nil {
		if nr, ok := errors.AsType[*RefundNotRecordedError](perr); ok {
			return domain.CreditNote{}, true, nr // its message is the operator's
		}
		return domain.CreditNote{}, true, fmt.Errorf("persist adopted refund: %w", perr)
	}
	cn, err := p.s.store.Get(ctx, p.tenantID, cn.ID)
	return cn, true, err
}

// claimKey chooses the request's key (requestKey). After a failed or pending
// refund it also claims the note: it saves unknown with this key just before
// the request. That is the true state until Stripe's answer is saved. While
// the note is unknown:
//
//   - no webhook moves it, so a late event about the old refund cannot end the
//     claim;
//   - "returned another way" and Attach refuse it, because they need it
//     failed;
//   - a second press sends the same key, so Stripe makes one refund;
//   - a press that stops leaves the key for the next one.
//
// The claim compares the status, refund ID and counter that this press read.
// It loses when another press has saved an answer since.
func (p *retryPress) claimKey(ctx context.Context) error {
	cn := p.cn
	p.key = requestKey(cn)
	if cn.RefundStatus != domain.RefundFailed && cn.RefundStatus != domain.RefundPending {
		return nil
	}
	claimed, err := p.s.store.ClaimRefundForRetry(ctx, p.tenantID, cn.ID, cn.StripeRefundID, cn.RefundStatus, cn.RefundAttemptSeq, p.key)
	if err != nil {
		return err
	}
	if !claimed {
		if cur, gerr := p.s.store.Get(ctx, p.tenantID, cn.ID); gerr == nil && cur.ReturnedAnotherWayAt != nil {
			return errReturnedAnotherWay
		}
		return errs.InvalidState("The credit note's refund changed since it was read. Reload it and try again.")
	}
	p.claimed = true
	return nil
}

// send asks Stripe for the refund with p.key and saves what happened. It reads
// and saves on a context that outlives the caller's, because Stripe may have
// refunded the customer. If that context ends too, nothing is saved, and the
// next retry finds out by the search or by sending the same key. Every write
// compares the counter the request was sent with.
func (p *retryPress) send(ctx context.Context) (domain.CreditNote, error) {
	s, cn, id, idempotencyKey := p.s, p.cn, p.cn.ID, p.key
	write := func(w RefundStatusWrite) RefundStatusWrite {
		w.ExpectedPriorRefundID, w.ExpectedSeq = cn.StripeRefundID, cn.RefundAttemptSeq
		return w
	}
	refundID, _, refundErr := s.refunder.CreateRefund(ctx, p.inv.StripePaymentIntentID, cn.RefundAmountCents, idempotencyKey, cn.ID)
	wctx, cancel := run.Record(ctx)
	defer cancel()
	if refundErr != nil {
		// Save the error as:
		//   - failed, when Stripe refused. That is an answer, so the counter
		//     moves;
		//   - unknown, when there is no clear answer. The next retry sends
		//     this key again;
		//   - unknown too, when Stripe ran nothing (refundRequestNotRun).
		//     Another press may have sent this key, and Stripe may have run
		//     that one. Stripe says to send such a request again with the same
		//     key (https://docs.stripe.com/error-low-level#content-errors).
		status, unknownKey, answer := domain.RefundFailed, "", true
		switch {
		case refundOutcomeUnknown(refundErr):
			status, unknownKey, answer = domain.RefundUnknown, idempotencyKey, false
			slog.ErrorContext(ctx, "stripe refund retry result unknown: the customer may have been refunded; retry again later, it resends this request",
				"credit_note_id", id, "idempotency_key", idempotencyKey, "error", refundErr)
		case refundRequestNotRun(refundErr):
			status, unknownKey, answer = domain.RefundUnknown, idempotencyKey, false
			refundErr = &refundStillUnknownError{err: refundErr}
			slog.WarnContext(ctx, "stripe did not run the refund request; another request with this idempotency key may have made the refund",
				"credit_note_id", id, "idempotency_key", idempotencyKey, "error", refundErr)
		}
		// An audit row is written also when the status stays the same, because
		// the operator asked Stripe for a refund. If the write fails it is
		// logged, and Stripe's error is still the answer.
		if perr := s.store.UpdateRefundStatusAudited(wctx, p.tenantID, id, write(RefundStatusWrite{Status: status, StripeRefundID: cn.StripeRefundID, By: domain.MoveByRetry, UnknownKey: unknownKey, Answer: answer}), p.audit(wctx, map[string]any{"provider_error": refundErr.Error()})); perr != nil {
			slog.ErrorContext(ctx, "persist refund status after a failed retry",
				"credit_note_id", id, "refund_status", status, "error", perr)
		}
		return domain.CreditNote{}, fmt.Errorf("stripe refund retry: %w", refundErr)
	}

	// Read the refund's status now, because Stripe may have answered from its
	// saved response to an earlier request with this key
	// (https://docs.stripe.com/api/idempotent_requests). That can be days old:
	// a refund that has failed since would read "succeeded". If the read
	// fails, save unknown with this key, and the next retry reads it.
	refStatus, gerr := s.refunder.GetRefund(wctx, refundID)
	if gerr != nil {
		if perr := s.store.UpdateRefundStatusAudited(wctx, p.tenantID, id, write(RefundStatusWrite{Status: domain.RefundUnknown, StripeRefundID: cn.StripeRefundID, By: domain.MoveByRetry, UnknownKey: idempotencyKey}), p.audit(wctx, nil)); perr != nil {
			slog.ErrorContext(ctx, "persist refund status after its read failed", "credit_note_id", id, "error", perr)
		}
		return domain.CreditNote{}, fmt.Errorf("refund %s exists at Stripe, but reading its status failed; retry again: %w", refundID, gerr)
	}

	// Save the status as read. The refund can still be pending, and a webhook
	// settles it.
	if err := s.store.UpdateRefundStatusAudited(wctx, p.tenantID, id, write(RefundStatusWrite{Status: refStatus, StripeRefundID: refundID, By: domain.MoveByRetry, Answer: true}), p.audit(wctx, nil)); err != nil {
		if nr, ok := errors.AsType[*RefundNotRecordedError](err); ok {
			return domain.CreditNote{}, nr // its message is the operator's
		}
		// Stripe made the refund but it was not saved. The next retry's search
		// finds it by hardcount_cn_id.
		return domain.CreditNote{}, fmt.Errorf("persist refund status: %w", err)
	}
	return s.store.Get(wctx, p.tenantID, id)
}

// audit makes the function that writes the audit row of one status write of
// this press. extra is more metadata, such as provider_error. Every write gets
// a row, also one that changes nothing, because the operator asked Stripe for
// a refund.
//
// After a claim, the row gives as the prior status the one this press read
// before it, not the claim's unknown. That holds when the write was made, and
// when it wrote unknown again and the counter did not move. When the write was
// skipped because another answer moved the counter, the row gives the status
// as it stands, because this press changed nothing.
func (p *retryPress) audit(ectx context.Context, extra map[string]any) func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error {
	cn := p.cn
	return func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error {
		if p.claimed && prior == domain.RefundUnknown && (changed || updated.RefundAttemptSeq == cn.RefundAttemptSeq) {
			prior = cn.RefundStatus
			changed = updated.RefundStatus != cn.RefundStatus || updated.StripeRefundID != cn.StripeRefundID
		}
		md := map[string]any{
			"action":              "refund_retried",
			"refund_status":       string(updated.RefundStatus),
			"prior_refund_status": string(prior),
			"status_changed":      changed,
			"stripe_refund_id":    updated.StripeRefundID,
			"invoice_id":          updated.InvoiceID,
			"customer_id":         updated.CustomerID,
		}
		maps.Copy(md, withoutEmpty(extra))
		return p.s.auditNoteTx(ectx, tx, domain.AuditActionUpdate, updated, md)
	}
}

// ApplyRefundWebhook moves the refund status of the note that holds
// stripeRefundID to status, which a refund webhook reported. This is how a
// pending refund settles. Events can come in any order, so domain.RefundMove
// decides which moves are allowed: a late pending never replaces a settled
// status, failed is final, and unknown waits for Retry refund.
//
// It returns errs.ErrNotFound when no note holds the ID. The caller decides
// whether Stripe must send the event again.
func (s *Service) ApplyRefundWebhook(ctx context.Context, tenantID, stripeRefundID string, status domain.RefundStatus, failureReason string) error {
	ctx = clock.EnsureEffectiveNow(ctx, s.clock)
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)
	found, err := s.applyNoteRefundStatusTx(ctx, tx, stripeRefundID, status, failureReason)
	if err != nil {
		return err
	}
	if !found {
		// The refund was made outside Hardcount, or its note has not committed
		// yet.
		return errs.ErrNotFound
	}
	return tx.Commit()
}

// errReturnedAnotherWay refuses an action on a card refund that the operator
// already marked as returned another way.
var errReturnedAnotherWay = errs.InvalidState("This card refund is already recorded as returned another way.")

// markableRefund refuses "returned another way" unless the card refund failed.
// It answers with words for the operator; the store checks the same move again
// when it writes (domain.RefundMove).
func markableRefund(cn domain.CreditNote) error {
	switch {
	case cn.ReturnedAnotherWayAt != nil:
		return errReturnedAnotherWay
	case cn.Status == domain.CreditNoteIssued && cn.RefundAmountCents > 0 && cn.RefundStatus == domain.RefundPending:
		return errs.InvalidState("Stripe is still processing this card refund. Wait for its result, or retry the refund to read it from Stripe.")
	case cn.Status != domain.CreditNoteIssued || cn.RefundAmountCents <= 0 || cn.RefundStatus != domain.RefundFailed:
		return errs.InvalidState("Only a card refund that failed can be marked as returned another way.")
	}
	return nil
}

// MarkRefundReturnedAnotherWay records that the customer has the money of a
// failed card refund by another way than Stripe: the operator paid it, or the
// bank returned it in a dispute. The amount moves to out_of_band, where
// nothing retries it. A failed refund ends this way because an issued note
// cannot be voided.
//
// It is refused unless the refund is failed. Retry refund claims a failed
// refund before it calls Stripe, so the two never both happen. It is also
// refused while a dispute on the payment is open, and while a refund made in
// Stripe on the invoice is not recorded, because that refund may be this
// money.
//
// It holds the invoice's credit-note lock, so whoever reads what the invoice
// has left sees the note before or after, never between. The audit row is
// written on the same transaction.
func (s *Service) MarkRefundReturnedAnotherWay(ctx context.Context, tenantID, id string) (domain.CreditNote, error) {
	cn, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.CreditNote{}, err
	}
	if err := markableRefund(cn); err != nil {
		return domain.CreditNote{}, err
	}
	inv, err := s.invoices.Get(ctx, tenantID, cn.InvoiceID)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("get invoice: %w", err)
	}
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	defer postgres.Rollback(tx)
	if err := s.store.LockCreditNotesTx(ctx, tx, tenantID, cn.InvoiceID); err != nil {
		return domain.CreditNote{}, err
	}
	// Read under the credit-note lock, which RecordStripeRefund takes before
	// it writes a refund's row.
	if err := s.refundBlockedByStripeRefund(ctx, tx, tenantID, cn.InvoiceID, blockMark); err != nil {
		return domain.CreditNote{}, err
	}
	if open, _, err := s.disputeStateTx(ctx, tx, cn.InvoiceID, inv.StripePaymentIntentID); err != nil {
		return domain.CreditNote{}, err
	} else if open {
		return domain.CreditNote{}, errs.InvalidState("The customer's bank is disputing this payment, so wait for the dispute's outcome: retry the refund if you win, or mark it returned another way if you lose.").WithCode("payment_disputed")
	}
	moved, err := s.store.ReturnRefundAnotherWayTx(ctx, tx, cn.ID, cn.RefundAmountCents)
	if err != nil {
		return domain.CreditNote{}, err
	}
	if !moved {
		// End the transaction first, because this read takes a connection of
		// its own.
		postgres.Rollback(tx)
		cur, gerr := s.store.Get(ctx, tenantID, cn.ID)
		if gerr != nil {
			return domain.CreditNote{}, gerr
		}
		if err := markableRefund(cur); err != nil {
			return domain.CreditNote{}, err
		}
		return domain.CreditNote{}, errs.InvalidState("The credit note's refund changed since it was read. Reload it and try again.")
	}
	if err := s.auditNoteTx(ctx, tx, domain.AuditActionUpdate, cn, withoutEmpty(map[string]any{
		"action":              "refund_returned_another_way",
		"refund_amount_cents": cn.RefundAmountCents,
		"stripe_refund_id":    cn.StripeRefundID,
		"invoice_id":          cn.InvoiceID,
		"customer_id":         cn.CustomerID,
		"currency":            cn.Currency,
	})); err != nil {
		return domain.CreditNote{}, fmt.Errorf("audit emission: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return domain.CreditNote{}, err
	}
	return s.store.Get(ctx, tenantID, cn.ID)
}
