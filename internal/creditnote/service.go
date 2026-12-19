package creditnote

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"slices"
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

// withoutEmpty drops empty-string values from audit metadata so optional
// fields (provider failure reasons, mostly) appear only when they carry a
// fact — an empty key in every row is noise that reads like a schema.
func withoutEmpty(md map[string]any) map[string]any {
	for k, v := range md {
		if s, ok := v.(string); ok && s == "" {
			delete(md, k)
		}
	}
	return md
}

// moneyText is an amount as creditnote's messages state it: "$60.00", the
// format of the dashboard and the ledger.
func moneyText(cents int64, currency string) string {
	return activity.FormatMoney(activity.Money{Cents: cents, Currency: currency})
}

// createdMetadata is the create audit row of a note create wrote; a note on
// a top-up (a linked refund made in Stripe) also states the credit it took
// back.
func createdMetadata(cn domain.CreditNote, inv domain.Invoice) map[string]any {
	md := withoutEmpty(map[string]any{
		"invoice_id":       cn.InvoiceID,
		"customer_id":      cn.CustomerID,
		"total_cents":      cn.TotalCents,
		"reason":           cn.Reason,
		"currency":         cn.Currency,
		"stripe_refund_id": cn.StripeRefundID,
	})
	if inv.BillingReason == domain.BillingReasonTopup {
		md["credit_taken_back_cents"] = cn.CommitRetiredCents
	}
	return md
}

// InvoiceReader reads invoice data for credit note validation.
type InvoiceReader interface {
	Get(ctx context.Context, tenantID, id string) (domain.Invoice, error)
	// ListLineItemsTx reads on the caller's transaction, with no lock. The
	// linked create checks its lines with it, so that transaction needs no
	// second connection while it holds its locks (ADR-139).
	ListLineItemsTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string) ([]domain.InvoiceLineItem, error)
	// LockForCreditNoteTx locks the invoice row on a note's issuing tx and
	// returns it as it is under the lock; the issue decides from that row.
	LockForCreditNoteTx(ctx context.Context, tx *sql.Tx, tenantID, id string) (domain.Invoice, error)
	// DisputesTx returns every dispute recorded on the invoice's payment
	// paymentIntentID, on the caller's tx, with no lock.
	DisputesTx(ctx context.Context, tx *sql.Tx, invoiceID, paymentIntentID string) ([]domain.InvoiceDispute, error)
}

// UnbilledUsageReader reads the usage a customer has used that no invoice has
// billed yet, per currency (billing.Engine.LiveCreditBalance's
// UnbilledUsageCents). Declared here so this package does not import billing;
// internal/api adapts the engine to it.
type UnbilledUsageReader interface {
	UnbilledUsage(ctx context.Context, tenantID, customerID string) (map[string]int64, error)
}

// Refunder processes refunds via the payment provider.
//
// Convergence contract (ADR-063 amendment, 2026-08-04): the idempotency key
// protects only the individual request from transport-level duplication —
// Stripe v1 keys EXPIRE after ~24h, so the key alone cannot make a late
// retry converge on an earlier attempt. Durable exactly-once comes from the
// other two methods: every create stamps metadata hardcount_cn_id, GetRefund
// reads current provider truth (a read never replays a stale saved
// response), and FindRefundForCreditNote recovers a refund Hardcount lost the
// id of. Callers reconcile-then-create; they never blind-create on retry.
type Refunder interface {
	// Returns the refund id + Stripe's create-time status (mapped to a Hardcount
	// refund_status). A pending result settles later via a refund webhook.
	// creditNoteID is stamped as metadata for later adoption.
	//
	// An error says through OutcomeUnknown() (see refundOutcomeUnknown)
	// whether Stripe may have made the refund anyway. Only an error that
	// reports false records "failed"; any other records "unknown" (#965).
	CreateRefund(ctx context.Context, paymentIntentID string, amountCents int64, idempotencyKey, creditNoteID string) (string, domain.RefundStatus, error)
	// GetRefund returns the refund's CURRENT provider status plus the
	// provider's failure reason (empty unless failed).
	GetRefund(ctx context.Context, refundID string) (domain.RefundStatus, string, error)
	// FindRefundForCreditNote returns the id+status of a LIVE
	// (succeeded/pending) refund carrying this credit note's metadata on
	// the given PaymentIntent, or ("","",nil) when none exists. Failed
	// matches are never returned — adoption exists to prevent duplicates,
	// and a dead attempt returned here would shadow the create leg forever.
	FindRefundForCreditNote(ctx context.Context, paymentIntentID, creditNoteID string) (string, domain.RefundStatus, error)
	// StripeConnected returns errs.StripeNotConnected() when the account has
	// no Stripe keys for ctx's mode.
	StripeConnected(ctx context.Context) error
}

// refundOutcomeUnknown reports whether a CreateRefund error leaves open that
// Stripe made the refund. The refunder's errors answer through
// OutcomeUnknown(), declared here because this package may not import the
// payment package. An error that does not answer counts as unknown: a refusal
// has to be proven, the way classifyStripeError treats charges, because
// recording "failed" for a refund that went through invites a second refund
// by hand.
func refundOutcomeUnknown(err error) bool {
	var oe interface{ OutcomeUnknown() bool }
	if errors.As(err, &oe) {
		return oe.OutcomeUnknown()
	}
	return true
}

// refundRequestNotRun reports whether a CreateRefund error says Stripe ran
// nothing for the request: it refused the API key before running it (a 401
// invalid key, a 403 key without refund permission), or nothing was sent.
// Stripe saves no result for such a request
// (https://docs.stripe.com/error-low-level#content-errors), so when
// RetryRefund resends an unclear request, this error says nothing about that
// earlier request.
func refundRequestNotRun(err error) bool {
	var nr interface{ RequestNotRun() bool }
	return errors.As(err, &nr) && nr.RequestNotRun()
}

// refundStillUnknownError is RetryRefund's answer when Stripe ran nothing for
// its request: an earlier request under the same key, or another press's,
// may still have made the refund, so the refunder's own message ("the
// customer was not refunded") could be false.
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

// issueRefundKey is the idempotency key of a note's first refund request,
// sent once its issue commits (runPostIssueExternalLegs). That leg sends no
// other, so RetryRefund resends it for a note whose refund has no recorded
// outcome.
func issueRefundKey(creditNoteID string) string { return "hardcount_cn_" + creditNoteID }

// The two lines for a first refund request that made no refund: Stripe
// refused it, or Stripe ran nothing for it.
const (
	refundRefusedLog = "stripe refused the refund; the credit note's refund is 'failed' until Retry refund"
	refundNotMadeLog = "stripe did not run the refund request (no Stripe credentials could be read, or Stripe refused the API key); the credit note's refund is 'unknown' until Retry refund sends it again"
)

// afterRefundCall is the context for recording what a Stripe refund call did:
// the database write and the read of the refund's current status at
// Stripe. The caller's context can end during the call (a route's 30
// seconds, the steps budget), and Stripe may have made the refund by then, so
// the write must not run on it: the note would keep a status that says less,
// or something false. The Stripe read is the one call in a record that is not
// to the database. If the record's own limit runs out, nothing is recorded,
// and the next retry settles it by search or by the same resend.
func afterRefundCall(ctx context.Context) (context.Context, context.CancelFunc) {
	return run.Record(ctx)
}

// CreditGranter is the credit ledger as a note on a top-up uses it.
type CreditGranter interface {
	// LockTopupGrantAndBalanceTx reads, on the caller's tx, the grant the
	// top-up funded and the customer's spendable balance in its currency at
	// `at`, under the customer's credit lock.
	// RetireForTopupNoteTx takes `slice` of the grant back for a note
	// on the top-up, bumps K, names the note in the ledger entry, and queues
	// credit.commit_retired, in the same tx.
	LockTopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (g TopupGrant, spendableCents int64, found bool, err error)
	RetireForTopupNoteTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID, creditNoteID, creditNoteNumber string, slice, refundedGrossCents, grossPaidCents int64, lostDispute bool) (remainingAfter int64, err error)
	// TopupGrantAndBalanceTx is LockTopupGrantAndBalanceTx read on tx with
	// no lock, for display (UnusedCredit) and the refund's preview.
	TopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (g TopupGrant, spendableCents int64, found bool, err error)
}

// TopupGrant is a top-up's grant as a note on the top-up reads it, at the
// note's instant (credit.TopupGrant).
type TopupGrant struct {
	GrantID        string
	GrantedCents   int64 // G
	CNRetiredCents int64 // K, the credit every note on the top-up took back
	// LiveRemainingCents is what is left of the grant, 0 once past its
	// expires_at, swept or not.
	LiveRemainingCents int64
	// PendingDraw is the oldest issued invoice of the customer still to draw
	// on the grant, nil when none is.
	PendingDraw *domain.PendingCreditDraw
}

// TaxReverser issues a reversal of the invoice's committed tax transaction.
// Called once a note is issued, when the invoice has a non-empty
// TaxTransactionID. The implementation (billing.Engine.ReverseTax) sends the
// reversal to the provider that made the transaction, Stripe Tax, whatever
// provider the tenant has selected since. Optional — when nil, notes are
// issued without reversing upstream tax (for tests; production always wires
// it).
type TaxReverser interface {
	ReverseTax(ctx context.Context, tenantID string, req tax.ReversalRequest) (*tax.ReversalResult, error)
}

// NumberGenerator generates sequential credit note numbers on the
// transaction that inserts the note, so a rolled-back create leaves no gap.
type NumberGenerator interface {
	NextCreditNoteNumberTx(ctx context.Context, tx *sql.Tx, tenantID string) (string, error)
}

type Service struct {
	store    Store
	invoices InvoiceReader
	refunder Refunder
	credits  CreditGranter
	numbers  NumberGenerator
	taxRev   TaxReverser
	audit    AuditEmitter
	// clock is the server's clock: the router's clk, the one the engine
	// bills by. Who binds a credit-note action's time:
	//   - a request, the API (api.bindRequestTime), with one read of the
	//     server's clock;
	//   - a Stripe refund event, its request's on the webhook route; with
	//     none bound (the restore catch-up), the service itself, with one read of
	//     this clock (RecordStripeRefund, ApplyRefundWebhook);
	//   - the tax-reversal job, each note its own instant.
	// Each entry point keeps that time. Work that arrives with no instant
	// bound reads this clock once (clock.EnsureEffectiveNow). Without that
	// read, two reads of the time in one action could differ, and a store's
	// stamp could fall on another time than the action's.
	clock clock.Clock
	// Refunds made in Stripe outside Hardcount (ADR-134): see
	// SetStripeRefundRecording and SetRefundReader.
	refunds      StripeRefundStore
	piInvoices   PaymentIntentInvoiceFinder
	outbox       OutboxEnqueuer
	refundReader RefundReader
	unbilled     UnbilledUsageReader
}

// AuditEmitter is the narrow in-tx audit seam (ADR-090). Every issue writes
// the credit_note.issued row on its own coordinator tx — one canonical row
// for every issue.
type AuditEmitter interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

func NewService(store Store, invoices InvoiceReader, refunder Refunder, credits ...CreditGranter) *Service {
	s := &Service{store: store, invoices: invoices, refunder: refunder, clock: clock.Real()}
	if len(credits) > 0 {
		s.credits = credits[0]
	}
	return s
}

// SetAuditLogger wires in-tx audit emission for the note writes (ADR-090).
// Optional — nil skips emission (unit-test fakes).
func (s *Service) SetAuditLogger(a AuditEmitter) { s.audit = a }

// SetClock wires the server's clock (see the clock field). The router passes
// the clock the server bills by; the default is the machine's.
func (s *Service) SetClock(c clock.Clock) { s.clock = c }

// SetUnbilledUsageReader wires the unbilled usage commit relief counts as
// used. A setter because the billing engine that reads it is built with this
// service. Relief refuses to run without it.
func (s *Service) SetUnbilledUsageReader(r UnbilledUsageReader) { s.unbilled = r }

// SetNumberGenerator sets the sequential number generator (breaks circular dep).
func (s *Service) SetNumberGenerator(ng NumberGenerator) {
	s.numbers = ng
}

// MustRecordTopupReturns stops boot when a note on a top-up could not be
// written: the credit granter takes its credit back, the number generator
// numbers it, the unbilled usage reader counts the credit already used, and
// the Stripe-refund store reads refunds no note holds. Each path that needs
// one also returns an error without it.
func (s *Service) MustRecordTopupReturns() {
	var missing []string
	for name, nilValue := range map[string]bool{
		"credit granter (NewService)":                    s.credits == nil,
		"number generator (SetNumberGenerator)":          s.numbers == nil,
		"unbilled usage reader (SetUnbilledUsageReader)": s.unbilled == nil,
		"Stripe-refund store (SetStripeRefundRecording)": s.refunds == nil,
	} {
		if nilValue {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		panic("creditnote.Service: not wired: " + strings.Join(missing, ", "))
	}
}

// SetTaxReverser wires the billing engine (or test stub) that issues
// upstream tax reversals when a credit note is issued. Optional — when
// unset, the reversal step is skipped.
func (s *Service) SetTaxReverser(tr TaxReverser) {
	s.taxRev = tr
}

// CreateInput is the body of POST /v1/credit-notes without commit_relief: a
// note that records a refund made in Stripe outside Hardcount (ADR-134).
// refund_amount_cents is that refund's amount, the part that went back to the
// card; out_of_band_amount_cents is any part returned another way. The lines
// sum to the note's total, tax included.
type CreateInput struct {
	InvoiceID            string            `json:"invoice_id"`
	Reason               string            `json:"reason"`
	Lines                []CreditLineInput `json:"lines"`
	RefundAmountCents    int64             `json:"refund_amount_cents"`
	CreditAmountCents    int64             `json:"credit_amount_cents"`
	OutOfBandAmountCents int64             `json:"out_of_band_amount_cents"`
	// RefundType is the old single-channel selector ("refund" | "credit").
	// It is refused with stripe_refund_id, and at the top level with
	// commit_relief.
	RefundType string `json:"refund_type,omitempty"`
	// StripeRefundID links a refund made in Stripe outside Hardcount as this
	// note's card refund (ADR-134): refund_amount_cents must be the refund's
	// amount, the refund must be of this invoice's payment and not made by
	// Hardcount. The note's refund is then done, and Hardcount calls nothing
	// at Stripe for it.
	StripeRefundID string `json:"stripe_refund_id,omitempty"`
	// linked is the refund StripeRefundID names, as Stripe reported it; set by
	// Create after reading it.
	linked *linkedStripeRefund
}

type CreditLineInput struct {
	InvoiceLineItemID string `json:"invoice_line_item_id,omitempty"`
	Description       string `json:"description"`
	Quantity          int64  `json:"quantity"`
	UnitAmountCents   int64  `json:"unit_amount_cents"`
}

// errNoteNeedsARefund refuses a create with no refund to record. A credit
// note no longer lowers what an invoice asks for or adds to the credit
// balance; the message names what does each.
const errNoteNeedsARefund = "send the id of a refund made in Stripe to record it as a credit note, or a commit_relief block to refund a top-up's unused credit. To give a customer credit, grant it (POST /v1/credits/grant); to correct an invoice that is not paid, void it and create a new one; to refund a paid invoice, refund it in Stripe, which Hardcount records as a credit note. To refund an invoice paid outside Stripe, other than a top-up, record the refund in your own books: no credit note records it."

// Create records a refund made in Stripe outside Hardcount as a credit note
// on the paid invoice it refunded, issued in the transaction that creates
// it (createAndIssueLinked).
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
	input.linked = link
	return s.createAndIssueLinked(ctx, tenantID, input)
}

// createLinkedTx inserts, on the caller's transaction, the note that records
// the refund made in Stripe input.linked names. inv is the paid invoice as
// the caller locked it. The invoice's lines are read on tx too (ADR-139):
// the caller holds its locks while this runs, and a read on another
// connection would hold them while it waits for one. Its write to the
// refund's row keeps the rule in service_stripe_refund.go.
func (s *Service) createLinkedTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, input CreateInput) (domain.CreditNote, error) {
	if strings.TrimSpace(input.Reason) == "" {
		return domain.CreditNote{}, errs.Required("reason")
	}
	if err := checkLines(input.Lines); err != nil {
		return domain.CreditNote{}, err
	}
	lineRows, subtotal, err := noteLines(input, func() ([]domain.InvoiceLineItem, error) {
		return s.invoices.ListLineItemsTx(ctx, tx, tenantID, inv.ID)
	})
	if err != nil {
		return domain.CreditNote{}, err
	}

	// The note is built under the invoice's credit-note lock, so the caps
	// read the notes already on the invoice as they are when it is inserted:
	// two notes created at once on one invoice cannot both fit a cap only
	// one of them fits.
	//
	// linkRow is the refund's row the note records, set by buildFn when
	// Hardcount flagged that refund.
	var linkRow *domain.InvoiceStripeRefund
	buildFn := func(lockTx *sql.Tx, existingCNs []domain.CreditNote) (domain.CreditNote, error) {
		// A refund that a note already records is refused as such, before
		// the caps that note now fills.
		var err error
		if linkRow, err = s.linkUnderLockTx(ctx, lockTx, inv.ID, input.linked, existingCNs); err != nil {
			return domain.CreditNote{}, err
		}
		existingTotal, _, err := noteSums(inv.ID, existingCNs)
		if err != nil {
			return domain.CreditNote{}, err
		}
		if err := fitsCreditable(inv, subtotal, existingTotal); err != nil {
			return domain.CreditNote{}, err
		}
		// The refund is counted once, as this note's card refund.
		card, err := s.cardRoomTx(ctx, lockTx, inv, input.linked.facts.ID)
		if err != nil {
			return domain.CreditNote{}, err
		}
		split, err := s.noteTaxTx(ctx, lockTx, inv, subtotal, existingCNs)
		if err != nil {
			return domain.CreditNote{}, err
		}
		cn, err := buildCreditNote(input, inv, subtotal, split, card)
		if err != nil {
			return domain.CreditNote{}, err
		}
		// Its card refund is that refund, already done.
		cn.StripeRefundID = input.linked.facts.ID
		cn.RefundStatus = input.linked.facts.Status.CreditNoteRefundStatus()
		cn.RecordedFromStripe = true
		room, err := documentsRoom(inv, existingCNs, card)
		if err != nil {
			return domain.CreditNote{}, err
		}
		// On a top-up it takes back the unused credit the refund paid for,
		// under the customer's credit lock.
		if inv.BillingReason == domain.BillingReasonTopup {
			hold, err := s.holdTopupGrantTx(ctx, lockTx, tenantID, inv, input.linked.unbilledCents)
			if err != nil {
				return domain.CreditNote{}, err
			}
			cn.CommitRetiredCents = hold.takesBackFor(subtotal, room)
		}
		// The note fits what the documents leave, which also counts the other
		// refunds made in Stripe that no note holds. It is checked last, so a
		// note an earlier check refuses keeps that answer.
		if subtotal > room {
			money := func(cents int64) string { return moneyText(cents, inv.Currency) }
			return domain.CreditNote{}, errs.Invalid("lines", fmt.Sprintf(
				"credit note amount (%s) exceeds remaining creditable amount (%s) — %s invoiced, %s already credited by credit notes, %s by refunds made in Stripe that no credit note holds",
				money(subtotal), money(max(room, 0)), money(inv.TotalAmountCents), money(existingTotal), money(card.StripeCents)))
		}
		// The number row comes last before the insert, after the customer's
		// credit lock a top-up's note takes (topup.go).
		cn.CreditNoteNumber, err = nextNumberTx(ctx, lockTx, tenantID, s.numbers)
		return cn, err
	}

	// The insert writes the create audit row (ADR-090) and marks the flagged
	// refund row recorded, on the same transaction, so none commits without
	// the others. A build refusal returns before the insert and writes
	// nothing.
	emit := func(tx *sql.Tx, created domain.CreditNote) error {
		if linkRow != nil {
			if _, err := s.refunds.LinkStripeRefundTx(ctx, tx, linkRow.ID, created.ID); err != nil {
				return err
			}
		}
		if s.audit == nil {
			return nil
		}
		return s.audit.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionCreate,
			ResourceType:  "credit_note",
			ResourceID:    created.ID,
			ResourceLabel: created.CreditNoteNumber,
			Metadata:      createdMetadata(created, inv),
		})
	}
	return s.store.CreateUnderInvoiceLockTxAudited(ctx, tx, tenantID, inv.ID, lineRows, buildFn, emit)
}

// checkLines refuses a note with no line, or a line with no quantity or no
// amount.
func checkLines(lines []CreditLineInput) error {
	if len(lines) == 0 {
		return errs.Invalid("lines", "at least one line item is required")
	}
	for i, line := range lines {
		if line.Quantity <= 0 {
			return errs.Invalid("lines", fmt.Sprintf("line %d: quantity must be positive", i+1))
		}
		if line.UnitAmountCents <= 0 {
			return errs.Invalid("lines", fmt.Sprintf("line %d: amount must be greater than 0", i+1))
		}
	}
	return nil
}

// noteLines builds the line rows of an operator's note and their total.
// Line amounts are tax-inclusive (gross), so their sum compares with the
// invoice's gross total in the caps; the note's tax is worked out from the
// total (splitNote). The sums are overflow-checked: an
// absurd quantity times price once wrapped to a negative total under the
// cap. A line may name the invoice line it credits; the column has no
// foreign key, so the id is checked against the invoice's lines, read on the
// caller's tenant and mode.
func noteLines(input CreateInput, listLines func() ([]domain.InvoiceLineItem, error)) ([]domain.CreditNoteLineItem, int64, error) {
	var subtotal int64
	var ownLines map[string]bool
	rows := make([]domain.CreditNoteLineItem, 0, len(input.Lines))
	for i, line := range input.Lines {
		amount, err := domain.MulCents(line.Quantity, line.UnitAmountCents)
		if err == nil {
			subtotal, err = domain.AddCents(subtotal, amount)
		}
		if err != nil {
			return nil, 0, errs.Invalid("lines", fmt.Sprintf("line %d: amount is too large", i+1))
		}
		if line.InvoiceLineItemID != "" {
			if ownLines == nil {
				invLines, err := listLines()
				if err != nil {
					return nil, 0, fmt.Errorf("list invoice line items: %w", err)
				}
				ownLines = make(map[string]bool, len(invLines))
				for _, li := range invLines {
					ownLines[li.ID] = true
				}
			}
			if !ownLines[line.InvoiceLineItemID] {
				return nil, 0, errs.Invalid(fmt.Sprintf("lines[%d].invoice_line_item_id", i), "not a line of this invoice")
			}
		}
		rows = append(rows, domain.CreditNoteLineItem{
			InvoiceLineItemID: line.InvoiceLineItemID,
			Description:       line.Description,
			Quantity:          line.Quantity,
			UnitAmountCents:   line.UnitAmountCents,
			AmountCents:       amount,
		})
	}
	return rows, subtotal, nil
}

// fitsCreditable refuses a note larger than what the invoice's notes leave
// to credit.
func fitsCreditable(inv domain.Invoice, subtotal, existingTotal int64) error {
	if subtotal <= inv.TotalAmountCents-existingTotal { // never existingTotal+subtotal: that sum can wrap
		return nil
	}
	remaining := inv.TotalAmountCents - existingTotal
	if remaining <= 0 {
		return errs.InvalidState("invoice has already been fully credited")
	}
	return errs.Invalid("lines", fmt.Sprintf("credit note amount exceeds remaining creditable amount (%s)", moneyText(remaining, inv.Currency)))
}

// RetryPendingCreditNoteTaxReversal makes the upstream tax reversal for issued
// credit notes that still owe one (tax_reversal_pending, set when the note is
// issued and cleared when its reversal is stored): the inline attempt failed,
// never ran because the process stopped after the issue commit, or had to
// wait for the invoice's own tax transaction. It is the CN-path counterpart to the invoice #310
// RetryPendingTaxReversal: #310 scans voided invoices and keys off
// invoices.tax_reversed_at, so a CN reversal on a FINALIZED/PAID invoice (which
// stamps credit_notes.tax_transaction_id instead) is structurally invisible to
// it — leaving the tenant over-remitting until recovered. Cross-tenant + scoped
// to the ctx's livemode. Re-drive is Stripe-idempotent via the per-CN
// hardcount_tax_rev_<cn.ID> reference; on success the marker is cleared and the
// reversal transaction id stamped. Per-row errors are collected, not aborted-on.
func (s *Service) RetryPendingCreditNoteTaxReversal(ctx context.Context, batch int) (int, []error) {
	if s.taxRev == nil {
		return 0, nil
	}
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

// rowBudget bounds one note of the tax reversal sweep: a call to Stripe Tax
// (92s at its limit) and its write. The sweep goes on with the next note.
const rowBudget = 5 * time.Minute

// reversePendingTax makes the tax reversal one issued note owes.
func (s *Service) reversePendingTax(ctx context.Context, cn domain.CreditNote) error {
	// One instant for this note's work; the tick binds none.
	ctx, cancel := run.Limit(clock.EnsureEffectiveNow(ctx, s.clock), rowBudget)
	defer cancel()
	// Marked, with its reversal already stored: a row an earlier version
	// left (it stored the id and cleared the marker in two writes). One
	// write does both now, so this version does not produce the state.
	// Clear the marker so the note leaves the scan.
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
	// The list takes only notes whose invoice has a tax transaction, and
	// nothing clears that column. A transaction that carried no tax is
	// reversed like any other: it records the sale in Stripe's tax
	// reports, and Stripe returns a reversal for it.
	res, err := s.taxRev.ReverseTax(ctx, cn.TenantID, reversalFor(cn, inv.TaxTransactionID))
	if err != nil {
		// The marker is already set. recordTaxReversalFailure keeps the
		// message and the next try, and leaves updated_at alone.
		s.recordTaxReversalFailure(ctx, cn, err)
		return fmt.Errorf("re-drive tax reversal for credit note %s: %w", cn.ID, err)
	}
	if res == nil || res.TransactionID == "" {
		// An invoice with a transaction whose provider returned no
		// reversal transaction has NOT been reversed: Stripe Tax answers
		// with a reversal or an error, so this comes only from a reverser
		// that is not wired to a provider. Treat it as a failure: the
		// marker stays, and the note is not counted (HA-13, 2026-08-30).
		err := fmt.Errorf("re-drive tax reversal for credit note %s: provider returned no reversal transaction", cn.ID)
		s.recordTaxReversalFailure(ctx, cn, err)
		return err
	}
	// One write stores the reversal and clears the marker. Stripe has made it, so
	// it is written also when the row's time is used up.
	saveCtx, cancelSave := run.Record(ctx)
	defer cancelSave()
	if err := s.store.SetTaxTransaction(saveCtx, cn.TenantID, cn.ID, res.TransactionID); err != nil {
		return fmt.Errorf("persist reversal tx for %s: %w", cn.ID, err)
	}
	return nil
}

// recordTaxReversalFailure keeps the message of a failed reversal try of cn
// and the time of its next try (tax.NextTry from the note's last write). The
// time is on the wall clock, because the sweep's list compares it with the
// database's now(). Nothing is recorded once ctx has ended: the try was
// stopped, not refused. A failed write is only logged; the note is then
// tried on the sweep's next run.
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

// noteTaxTx is the tax of a note of total on inv (splitNote), with the
// invoice's tax record read on tx. tx holds the invoice's credit-note lock,
// and existing is the notes read under it. The record is read here, not
// taken from inv: inv may have been read before the lock, and before the
// invoice's commit stored its Stripe Tax lines.
func (s *Service) noteTaxTx(ctx context.Context, tx *sql.Tx, inv domain.Invoice, total int64, existing []domain.CreditNote) (noteTax, error) {
	rec, err := s.store.InvoiceTaxRecordTx(ctx, tx, inv.ID)
	if err != nil {
		return noteTax{}, fmt.Errorf("read the tax record of invoice %s: %w", inv.ID, err)
	}
	return splitNote(inv, rec, total, existing)
}

// reversalFor is the tax reversal note cn owes on the invoice's transaction
// originalTxnID: its split line by line, or, with none, its total as a flat
// amount that Stripe splits itself. The first try and the sweep send this
// same request under the same key.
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

// buildCreditNote runs the three-channel allocation and the card refund cap
// for a note that records a refund made in Stripe, returning the credit note
// to insert, not numbered yet. split is the note's tax (noteTaxTx) and card
// the invoice's cardRoom, both read under the invoice's credit-note lock.
func buildCreditNote(input CreateInput, inv domain.Invoice, subtotal int64, split noteTax, card cardRoom) (domain.CreditNote, error) {

	// Allocation (ADR-038, amended 2026-12-07). Every note now records a
	// refund made in Stripe on a paid invoice, so its total splits between
	// refund_amount_cents (that refund, to the card) and
	// out_of_band_amount_cents (money returned another way).
	// credit_amount_cents is summed too, so a caller that sends one is
	// refused unless the parts still add up; the callers send 0. The parts
	// must each be 0 or more and add up to the total, and the card part must
	// fit what the card has left (cardRoom): Stripe refuses an over-refund
	// too (`amount_too_large`), but only after the note exists.
	refundAmount, creditAmount, outOfBandAmount := input.RefundAmountCents, input.CreditAmountCents, input.OutOfBandAmountCents
	if refundAmount < 0 || creditAmount < 0 || outOfBandAmount < 0 {
		return domain.CreditNote{}, errs.Invalid("allocation", "refund_amount_cents, credit_amount_cents, and out_of_band_amount_cents must all be ≥ 0")
	}
	allocated, aerr := domain.SumCents(refundAmount, creditAmount)
	if aerr == nil {
		allocated, aerr = domain.SumCents(allocated, outOfBandAmount)
	}
	if aerr != nil {
		return domain.CreditNote{}, errs.Invalid("allocation", fmt.Sprintf(
			"refund_amount_cents + credit_amount_cents + out_of_band_amount_cents must equal credit note total %s",
			moneyText(subtotal, inv.Currency)))
	}
	if allocated != subtotal {
		return domain.CreditNote{}, errs.Invalid("allocation", fmt.Sprintf(
			"refund_amount_cents (%s) + credit_amount_cents (%s) + out_of_band_amount_cents (%s) = %s, must equal credit note total %s",
			moneyText(refundAmount, inv.Currency), moneyText(creditAmount, inv.Currency), moneyText(outOfBandAmount, inv.Currency),
			moneyText(allocated, inv.Currency), moneyText(subtotal, inv.Currency)))
	}
	if refundAmount > card.refundable {
		money := func(cents int64) string { return moneyText(cents, inv.Currency) }
		return domain.CreditNote{}, errs.Invalid("refund_amount_cents", fmt.Sprintf(
			"refund amount (%s) exceeds payment-method refundable (%s) — %s paid via card, %s already refunded by credit notes, %s by refunds made in Stripe that no credit note holds. Reduce refund_amount_cents and route the rest to out_of_band_amount_cents.",
			money(refundAmount), money(card.refundable), money(inv.AmountPaidCents), money(card.NotesCents), money(card.StripeCents)))
	}

	return domain.CreditNote{
		InvoiceID:            input.InvoiceID,
		CustomerID:           inv.CustomerID,
		Status:               domain.CreditNoteDraft,
		Reason:               strings.TrimSpace(input.Reason),
		SubtotalCents:        split.net,
		TaxAmountCents:       split.tax,
		TaxLines:             split.lines,
		TotalCents:           subtotal,
		RefundAmountCents:    refundAmount,
		CreditAmountCents:    creditAmount,
		OutOfBandAmountCents: outOfBandAmount,
		Currency:             inv.Currency,
		RefundStatus:         domain.RefundNone,
	}, nil
}

// splitNoteTax splits the total of a note that gives back part of inv's sale
// into net and tax at the invoice's tax-to-total ratio, rounded down: the
// split of a note that does not go line by line (splitNote). The note that
// returns the rest of the invoice (rest, from returnsTheRest) takes the rest
// of the tax, so the notes reverse exactly the tax the invoice collected.
// After a lost dispute's note no note returns the rest, and each takes its
// share rounded down: that note reverses no tax (TakeBackForLostDisputeTx).
// An invoice with no tax gives no tax. existing is the notes already on the
// invoice, read under its credit-note lock.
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
		// tax × total can exceed int64 on a large invoice; big.Int division
		// truncates as int64 "/" does, without the wrap.
		tax = new(big.Int).Quo(
			new(big.Int).Mul(big.NewInt(inv.TaxAmountCents), big.NewInt(total)),
			big.NewInt(inv.TotalAmountCents),
		).Int64()
	}
	return total - tax, tax, nil
}

// hasBankReturn reports whether any of notes records a dispute the
// customer's bank won.
func hasBankReturn(notes []domain.CreditNote) bool {
	for _, cn := range notes {
		if cn.ReturnedByBank {
			return true
		}
	}
	return false
}

// CommitReliefInput is the operator request for a paid-commit refund
// (ADR-080). Retirement is denominated in CREDITS; the cash is always
// server-derived from the telescoping anchor — never operator-supplied.
type CommitReliefInput struct {
	InvoiceID string `json:"invoice_id"`
	// RetireCents: how much credit to retire, at most the unused credit.
	// Ignored when RetireAll — which resolves to the unused credit inside
	// the tx, so a racing drawdown shrinks the relief instead of failing it.
	RetireCents int64  `json:"retire_cents"`
	RetireAll   bool   `json:"retire_all"`
	Reason      string `json:"reason"`
	// Allocation across the two permitted channels. nil = default: full
	// refund when the invoice has a PaymentIntent, else out_of_band
	// (offline-paid commits — the migration-month norm). The credit
	// channel is structurally forbidden: paying relief out of the
	// customer's balance would refund the very block being retired.
	RefundAmountCents    *int64 `json:"refund_amount_cents,omitempty"`
	OutOfBandAmountCents *int64 `json:"out_of_band_amount_cents,omitempty"`
}

// topupNoteCash is the telescoping anchor (ADR-080, panel-settled):
// f(k) = grossPaid × k / granted, rounded half to even. A relief retiring r
// credits refunds f(K+r) − f(K), so ANY partial sequence sums to exactly
// f(K_final) ≤ f(granted) = grossPaid — per-slice independent rounding
// would over-refund (grossPaid=2, granted=3, three 1-credit slices: naive
// pays 3 on 2 collected; telescoping pays exactly 2).
//
// THE ANCHOR HAS EXACTLY ONE CALL SITE COMPUTING CN CASH — a second
// computation site reintroduces the per-slice rounding bug. Keep it here.
func topupNoteCash(grossPaid, granted, k, r int64) int64 {
	f := func(x int64) int64 {
		if x <= 0 {
			return 0
		}
		if x >= granted {
			return grossPaid
		}
		// 0 < x < granted, so the quotient is below grossPaid and fits;
		// the product is worked in 128 bits.
		v, _ := money.MulDivRoundHalfToEven(grossPaid, x, granted)
		return v
	}
	return f(k+r) - f(k)
}

// reliefReason is a relief note's reason when the operator gives none.
const reliefReason = "Unused prepaid credit refunded"

// unusedCredit is the credit a top-up still has to refund: what is left of its
// grant at the relief's instant, but no more than the customer's spendable
// balance less the usage no invoice has billed yet, since that usage has used
// credit already. It leaves out tax and amounts due on unpaid invoices:
// neither is credit already used. An invoice already issued that has not
// drawn its credit yet would make the figure high, so relief refuses while
// one is pending (TopupGrant.PendingDraw) instead of subtracting it.
func unusedCredit(g TopupGrant, spendableCents, unbilledCents int64) int64 {
	return min(g.LiveRemainingCents, max(spendableCents-unbilledCents, 0))
}

// CreateAndIssueCommitRelief refunds a paid top-up's unused credit (ADR-080):
// it takes credit back and refunds the cash paid for it, at the price paid
// per credit. ONE transaction creates the credit note, issues it and takes
// the credit back (issueNoteTx), so a crash leaves nothing or all of it,
// and credit is retired before cash leaves. Only the Stripe refund and the
// tax reversal run after the commit. The refund is keyed hardcount_cn_<id>,
// and nothing sweeps it: if it never runs, the note's refund stays 'none',
// which the needs-attention list shows after an hour, and only Retry refund
// sends it. The tax reversal is swept.
// Deliberately create-and-issue (no draft): a draft would not reserve the
// cap.
//
// It refunds the smaller of the unused credit at the request's instant and
// the worth of what the payment's documents still allow (reliefCredit). The
// unbilled usage is read before the transaction, as a decided input; the
// grant, the spendable balance and the pending draw under the customer's
// credit lock. The card gets no more than can still go back to it (cardRoom).
//
// Relief is refused while a chargeback is open, and while a refund made in
// Stripe on the invoice is not settled (reliefMayRunTx). When a chargeback
// opens during the relief, Stripe refuses the card refund, and "returned
// another way" ends it. No lock can close that race, because Stripe opens the
// dispute before its webhook reaches Hardcount.
//
// Lock order (issueNoteTx): the per-invoice credit-note lock, the
// invoice row FOR KEY SHARE, the customer's credit lock, then the tenant's
// number row.
func (s *Service) CreateAndIssueCommitRelief(ctx context.Context, tenantID string, input CommitReliefInput) (domain.CreditNote, error) {
	ctx, inv, unbilled, err := s.reliefPrecheck(ctx, tenantID, input)
	if err != nil {
		return domain.CreditNote{}, err
	}
	// Refuse a refund to the card while Stripe is not connected, before
	// anything changes. Otherwise the note is issued and takes the credit
	// back, and then its refund fails.
	if reliefRefundsTheCard(input, inv) {
		if err := s.refunder.StripeConnected(ctx); err != nil {
			return domain.CreditNote{}, err
		}
	}

	// The transaction takes the credit back, then Stripe is asked for the
	// refund. Both run on a ctx the caller cannot cancel, taken before the
	// transaction: a client that hangs up, or
	// the route's time limit, between the commit and the Stripe call would
	// leave the credit taken back and the refund never sent.
	ctx, cancel := run.Detach(ctx, stepsBudget)
	defer cancel()
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("begin commit relief tx: %w", err)
	}
	defer postgres.Rollback(tx)

	var grantID string
	cn, err := s.issueNoteTx(ctx, tx, tenantID, inv, func(existing []domain.CreditNote) (domain.CreditNote, []domain.CreditNoteLineItem, error) {
		hold, err := s.holdTopupGrantTx(ctx, tx, tenantID, inv, unbilled)
		if err != nil {
			return domain.CreditNote{}, nil, err
		}
		plan, err := s.planReliefTx(ctx, tx, tenantID, inv, input, existing, hold)
		if err != nil {
			return domain.CreditNote{}, nil, err
		}
		failedNotes, failedCents := failedCardRefunds(existing)
		refund, oob, err := reliefSplit(input, inv, plan.x, plan.card, failedNotes, failedCents)
		if err != nil {
			return domain.CreditNote{}, nil, err
		}
		grantID = plan.hold.GrantID
		split, err := s.noteTaxTx(ctx, tx, inv, plan.x, existing)
		if err != nil {
			return domain.CreditNote{}, nil, err
		}
		return reliefNote(inv, split, input.Reason, plan.taken, plan.x, refund, oob)
	})
	if err != nil {
		return domain.CreditNote{}, err
	}

	// ADR-090 in-tx emission: the credit_note.issued row, with the credit
	// taken back and its grant.
	if err := s.auditIssuedTx(ctx, tx, cn, map[string]any{
		"refund_amount_cents": cn.RefundAmountCents,
		"credit_amount_cents": cn.CreditAmountCents,
		"grant_id":            grantID,
	}); err != nil {
		return domain.CreditNote{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.CreditNote{}, fmt.Errorf("commit relief tx: %w", err)
	}

	// External legs (Stripe refund / tax reversal), idempotency-keyed and
	// self-healing.
	return s.runPostIssueExternalLegs(ctx, tenantID, cn.ID, cn, inv)
}

// reliefPrecheck runs relief's checks before its transaction: the input,
// the wiring, the invoice (a paid top-up), and the usage not invoiced yet,
// which a note on a top-up counts as credit already used. It returns ctx
// with the relief's instant set.
func (s *Service) reliefPrecheck(ctx context.Context, tenantID string, input CommitReliefInput) (context.Context, domain.Invoice, int64, error) {
	if input.InvoiceID == "" {
		return ctx, domain.Invoice{}, 0, errs.Required("invoice_id")
	}
	if !input.RetireAll && input.RetireCents <= 0 {
		return ctx, domain.Invoice{}, 0, errs.Invalid("retire_cents", "retire_cents is not a positive amount of credit; send a positive amount, or set retire_all.")
	}
	if s.numbers == nil || s.credits == nil || s.unbilled == nil {
		return ctx, domain.Invoice{}, 0, fmt.Errorf("commit relief is not wired: it needs the number generator, the credit granter and the unbilled usage reader")
	}
	ctx = clock.EnsureEffectiveNow(ctx, s.clock)

	inv, err := s.invoices.Get(ctx, tenantID, input.InvoiceID)
	if err != nil {
		return ctx, domain.Invoice{}, 0, err
	}
	// A top-up's one line sells the credit (ADR-078 amendment 2026-11-24).
	if inv.BillingReason != domain.BillingReasonTopup {
		return ctx, domain.Invoice{}, 0, errs.Invalid("invoice_id", "This invoice is not a top-up, so it has no prepaid credit to refund. To record a refund made in Stripe on it, send that refund's stripe_refund_id without commit_relief.")
	}
	// Status gates. A paid top-up stays paid (void-of-paid is blocked), so
	// these pre-tx reads cannot regress under us; the money inputs are frozen
	// later by the customer's credit lock. An unpaid top-up is a draft that
	// granted nothing. A top-up was never written off: it goes from draft to
	// paid, and only a finalized invoice could be marked uncollectible.
	switch {
	case inv.Status == domain.InvoiceVoided:
		return ctx, domain.Invoice{}, 0, errs.InvalidState("This top-up was withdrawn before it was paid, so it granted no credit to refund.")
	case domain.PaymentBlocksAction(inv, domain.ActionIssueCreditNote).Blocked:
		return ctx, domain.Invoice{}, 0, errs.InvalidState(domain.PaymentBlocksAction(inv, domain.ActionIssueCreditNote).Message).
			WithCode(domain.PaymentBlocksAction(inv, domain.ActionIssueCreditNote).Code)
	case !inv.PaidAndSucceeded():
		return ctx, domain.Invoice{}, 0, errs.InvalidState("This top-up is not paid, so it granted no credit to refund; withdraw it if it is no longer wanted.")
	}
	// A top-up's total is above zero (its line's price and quantity are), and it
	// is what was paid for the credit, tax included: relief's cash follows it,
	// and the note carries the top-up's tax on what it returns (splitNote).
	unbilled, err := s.UnbilledUsageCents(ctx, tenantID, inv)
	if err != nil {
		return ctx, domain.Invoice{}, 0, fmt.Errorf("read unbilled usage for commit relief: %w", err)
	}
	return ctx, inv, unbilled, nil
}

// reliefPlan is what a relief would do, as far as planReliefTx got: the
// grant and the card it read, the room the payment's documents leave, and
// the credit it takes back (taken) for its cash (x). haveRoom says room was
// worked out: before that, room 0 would read as a payment returned in full.
type reliefPlan struct {
	hold     topupHold
	card     cardRoom
	room     int64
	taken, x int64
	haveRoom bool
}

// planReliefTx runs relief's steps on tx: the dispute and unsettled-refund
// guards, the card, the pending draw, the documents' room, the unrecorded
// loss, and the credit and cash. hold is the top-up's grant, which relief
// reads under its locks and the preview with none. Relief takes that hold
// (the customer's credit lock) before these reads, not after the card: no
// new lock and fresher reads, but a refusal for an open dispute waits for
// the customer's lock. It returns the plan as far as it got
// and the first refusal.
func (s *Service) planReliefTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, input CommitReliefInput, existing []domain.CreditNote, hold topupHold) (reliefPlan, error) {
	plan := reliefPlan{hold: hold}
	if err := s.reliefMayRunTx(ctx, tx, tenantID, inv); err != nil {
		return plan, err
	}
	card, err := s.cardRoomTx(ctx, tx, inv, "")
	if err != nil {
		return plan, err
	}
	plan.card = card
	if plan.hold.PendingDraw != nil {
		return plan, pendingDrawRefusal(*plan.hold.PendingDraw)
	}
	if plan.room, err = documentsRoom(inv, existing, card); err != nil {
		return plan, err
	}
	plan.haveRoom = true
	if err := s.lossRecordedFirstTx(ctx, tx, inv, plan.room); err != nil {
		return plan, err
	}
	plan.taken, plan.x, err = reliefCredit(input, plan.hold, plan.room, inv.Currency)
	return plan, err
}

// PreviewCommitRelief works out what a relief of the top-up's unused credit
// would do, by relief's own steps (reliefPrecheck, planReliefTx, reliefSplit)
// on one read-only transaction that reads the grant with no lock. It states
// the split relief is then sent: the smaller of the refund and what the card
// can take to the card, the rest returned another way. A refusal relief
// would answer is the preview's Refused, with relief's sentence; the figures
// are what relief worked out before it. errs.ErrNotFound when there is no
// such invoice.
func (s *Service) PreviewCommitRelief(ctx context.Context, tenantID, invoiceID string, ask domain.TopupRefundAsk) (domain.TopupRefundPreview, error) {
	input := CommitReliefInput{InvoiceID: invoiceID, RetireAll: ask.RetireAll, RetireCents: ask.RetireCents}
	ctx, inv, unbilled, err := s.reliefPrecheck(ctx, tenantID, input)
	if err != nil {
		return refusedPreview(domain.TopupRefundPreview{}, err)
	}
	if s.refunds == nil {
		return domain.TopupRefundPreview{}, fmt.Errorf("the refund preview is not wired: it needs the Stripe-refund store (call SetStripeRefundRecording)")
	}
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return domain.TopupRefundPreview{}, err
	}
	defer postgres.Rollback(tx)
	// Read-only after the tenant setting: Postgres refuses any write or row
	// lock a step of relief's might take here. It does not refuse the
	// customer's credit lock, an advisory lock. So the preview reads the
	// grant with readTopupHoldTx, never holdTopupGrantTx, which takes that
	// lock and would make the preview wait for the customer's ledger writers.
	if _, err := tx.ExecContext(ctx, `SET TRANSACTION READ ONLY`); err != nil {
		return domain.TopupRefundPreview{}, err
	}
	existing, err := s.refunds.ListByInvoiceTx(ctx, tx, inv.ID)
	if err != nil {
		return domain.TopupRefundPreview{}, err
	}
	hold, err := s.readTopupHoldTx(ctx, tx, tenantID, inv, unbilled)
	if err != nil {
		return domain.TopupRefundPreview{}, err
	}
	plan, err := s.planReliefTx(ctx, tx, tenantID, inv, input, existing, hold)
	p := domain.TopupRefundPreview{
		Currency:          inv.Currency,
		PaidByCard:        inv.HasCardPayment(),
		UnusedCreditCents: plan.hold.unused,
		RefundCents:       plan.x,
		CardCents:         plan.card.sendable(),
	}
	if plan.haveRoom {
		p.RoomCents, p.AlreadyReturnedCents = plan.room, inv.TotalAmountCents-plan.room
		// x is 0 when relief refused before working out the cash.
		p.TakesAll = plan.x > 0 && usesUpRoom(plan.x, plan.room)
	}
	if err == nil {
		card := min(plan.x, p.CardCents)
		oob := plan.x - card
		split := input
		split.RefundAmountCents, split.OutOfBandAmountCents = &card, &oob
		failedNotes, failedCents := failedCardRefunds(existing)
		p.RefundAmountCents, p.OutOfBandAmountCents, err = reliefSplit(split, inv, plan.x, plan.card, failedNotes, failedCents)
	}
	// A split that refunds the card is refused while Stripe is not
	// connected, as relief refuses it. Asked once the transaction has ended,
	// so the read of the keys holds no second connection.
	postgres.Rollback(tx)
	if err == nil && p.RefundAmountCents > 0 {
		err = s.refunder.StripeConnected(ctx)
	}
	return refusedPreview(p, err)
}

// refusedPreview puts a refusal relief would answer on the preview, with
// relief's code and sentence; any other error is the preview's own.
func refusedPreview(p domain.TopupRefundPreview, err error) (domain.TopupRefundPreview, error) {
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, errs.ErrInvalidState) && !errors.Is(err, errs.ErrValidation) {
		return domain.TopupRefundPreview{}, err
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

// reliefMayRunTx refuses a relief while the customer's bank holds a
// chargeback on the payment (an appeal included), and while a refund made in
// Stripe on the invoice is not settled: that refund may be this money
// (ADR-134, no path refunds a customer twice). A lost dispute does not stop
// it: the note's room and the card's say what is left. The dispute read is a
// plain read: FOR SHARE here, under the credit-note lock, would cycle with
// the dispute recorder, which writes its row before that lock.
func (s *Service) reliefMayRunTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice) error {
	open, _, err := s.disputeStateTx(ctx, tx, inv.ID, inv.StripePaymentIntentID)
	if err != nil {
		return err
	}
	if open {
		return errs.InvalidState("The customer's bank is disputing this payment, so it can't be refunded while the dispute is open; answer the dispute in Stripe, and refund the unused credit if you win.").WithCode("payment_disputed")
	}
	return s.refundBlockedByStripeRefund(ctx, tx, tenantID, inv.ID, blockRelief)
}

// lossRecordedFirstTx refuses a relief while a dispute the bank won on the
// payment has no credit note and record-loss can still write one (the loss
// takes credit back, and the documents have room): relief paid out of band
// would record a payment nobody made, and record-loss could then write a
// second note for the same money.
func (s *Service) lossRecordedFirstTx(ctx context.Context, tx *sql.Tx, inv domain.Invoice, room int64) error {
	if room <= 0 || inv.StripePaymentIntentID == "" {
		return nil
	}
	disputes, err := s.invoices.DisputesTx(ctx, tx, inv.ID, inv.StripePaymentIntentID)
	if err != nil {
		return err
	}
	for _, d := range disputes {
		if d.Status == domain.DisputeLost && d.CreditNoteID == "" && d.LossTakesCredit(inv) {
			return errs.InvalidState(fmt.Sprintf(
				"This payment's lost dispute has no credit note yet; record it first with POST /v1/invoices/%s/disputes/%s/record-loss, which takes back the credit the bank's money paid for.",
				inv.ID, d.ID)).WithCode("dispute_loss_unrecorded")
		}
	}
	return nil
}

// reliefCredit works out the credit a relief takes back and the cash it
// refunds: the credit asked for, or with retire_all the most there is, which
// is the smaller of the unused credit and the worth of room, what the
// payment's documents still allow. A note that uses up the room takes all
// the unused credit (topupHold.takes), so an explicit retire_cents that
// would take more than it asked for is refused in favour of retire_all.
func reliefCredit(input CommitReliefInput, hold topupHold, room int64, currency string) (r, x int64, err error) {
	amount := func(cents int64) string { return moneyText(cents, currency) }
	if room <= 0 {
		return 0, 0, errs.InvalidState("This payment has already been returned in full.")
	}
	if hold.unused <= 0 {
		return 0, 0, errs.InvalidState("This top-up has no unused credit: it is used, expired or already refunded.")
	}
	most := min(hold.unused, hold.worth(room))
	r = input.RetireCents
	if input.RetireAll {
		r = most
	}
	switch {
	case r > hold.unused:
		return 0, 0, errs.Invalid("retire_cents", fmt.Sprintf(
			"Only %s of the %s of credit asked for is unused (usage not invoiced yet counts as used), refundable for %s; ask for that much or less.",
			amount(hold.unused), amount(r), amount(hold.cash(most))))
	case r > most:
		return 0, 0, errs.Invalid("retire_cents", fmt.Sprintf(
			"This payment has %s left to return after the money that already went back, which pays for %s of credit; ask for that much or less.",
			amount(hold.cash(most)), amount(most)))
	}
	x = hold.cash(r)
	if x == 0 {
		// Deep-discount degenerate slice: the credits round to zero cash. A
		// zero-total note would silently donate the credits; retiring a
		// bigger slice loses nothing (telescoping).
		return 0, 0, errs.Invalid("retire_cents", "That much credit refunds less than one cent at the price paid; retire more credit in one refund.")
	}
	taken := hold.takes(r, x, room)
	if !input.RetireAll && taken > r {
		// The figures go with the refusal, so the preview can answer
		// takes_all and the cash (refund_cents) retire_all would refund.
		return taken, x, errs.Invalid("retire_cents", fmt.Sprintf(
			"This refund returns the last of the payment, so it takes all %s of unused credit; send retire_all.", amount(taken)))
	}
	return taken, x, nil
}

// failedCardRefunds names the notes whose card refund failed and still
// counts, since a retry may send it, with their sum.
func failedCardRefunds(notes []domain.CreditNote) (numbers []string, cents int64) {
	for _, cn := range notes {
		if cn.Status != domain.CreditNoteVoided && cn.RefundStatus == domain.RefundFailed && cn.RefundAmountCents > 0 {
			numbers = append(numbers, cn.CreditNoteNumber)
			cents += cn.RefundAmountCents
		}
	}
	return numbers, cents
}

// reliefRefundsTheCard reports whether a relief sends money to the card,
// read from its request as reliefSplit splits it:
//   - never on a top-up not paid by card (reliefSplit refuses
//     refund_amount_cents there);
//   - refund_amount_cents above zero, when it is sent;
//   - otherwise all of it, unless out_of_band_amount_cents is sent.
func reliefRefundsTheCard(input CommitReliefInput, inv domain.Invoice) bool {
	switch {
	case !inv.HasCardPayment():
		return false
	case input.RefundAmountCents != nil:
		return *input.RefundAmountCents > 0
	default:
		return input.OutOfBandAmountCents == nil
	}
}

// reliefSplit allocates a relief's cash x over its two channels, the card and
// money paid back another way: the credit balance is never one, since paying
// a relief into it would give back the credit it takes. With no split given,
// all of it goes to the card that paid, or out of band for a top-up paid
// another way. The card gets no more than card has left.
func reliefSplit(input CommitReliefInput, inv domain.Invoice, x int64, card cardRoom, failedNotes []string, failedCents int64) (refund, oob int64, err error) {
	amount := func(cents int64) string { return moneyText(cents, inv.Currency) }
	if input.RefundAmountCents == nil && input.OutOfBandAmountCents == nil {
		if inv.HasCardPayment() {
			refund = x
		} else {
			oob = x // offline-paid: the note records the obligation; cash moves outside
		}
	} else {
		if input.RefundAmountCents != nil {
			refund = *input.RefundAmountCents
		}
		if input.OutOfBandAmountCents != nil {
			oob = *input.OutOfBandAmountCents
		}
		if refund < 0 {
			return 0, 0, errs.Invalid("refund_amount_cents", "refund_amount_cents is negative; send zero or more.")
		}
		if oob < 0 {
			return 0, 0, errs.Invalid("out_of_band_amount_cents", "out_of_band_amount_cents is negative; send zero or more.")
		}
		if allocated, aerr := domain.SumCents(refund, oob); aerr != nil || allocated != x {
			return 0, 0, errs.Invalid("refund_amount_cents", fmt.Sprintf(
				"refund_amount_cents and out_of_band_amount_cents don't add up to this refund's %s; change them so they do.", amount(x)))
		}
	}
	if card.lost && refund > 0 {
		return 0, 0, errNothingMoreToTheCard(fmt.Sprintf(
			"if you pay the %s back another way, send it as out_of_band_amount_cents.", amount(refund)))
	}
	if refund <= card.refundable {
		return refund, oob, nil
	}
	switch {
	case !inv.HasCardPayment():
		return 0, 0, errs.Invalid("refund_amount_cents", fmt.Sprintf(
			"This top-up was not paid by card, so send the %s to out_of_band_amount_cents instead of refund_amount_cents.", amount(refund)))
	case len(failedNotes) > 0 && refund <= card.refundable+failedCents:
		return 0, 0, errs.Invalid("refund_amount_cents", fmt.Sprintf(
			"The card has %s left to refund, because %s until retried or marked as returned another way; send the rest of the %s to out_of_band_amount_cents.",
			amount(card.refundable), failedRefundsStillCount(failedNotes), amount(refund)))
	}
	return 0, 0, errs.Invalid("refund_amount_cents", fmt.Sprintf(
		"The card has %s left to refund after earlier refunds, including refunds made in Stripe; send the rest of the %s to out_of_band_amount_cents.",
		amount(card.refundable), amount(refund)))
}

// reliefNote is the note a relief writes, not numbered yet: r credit taken
// back for x cash, refund of it to the card and oob paid back another way.
// x is net plus the top-up's tax on it (split, from noteTaxTx), since the
// top-up's price per credit includes its tax.
func reliefNote(inv domain.Invoice, split noteTax, reason string, r, x, refund, oob int64) (domain.CreditNote, []domain.CreditNoteLineItem, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = reliefReason
	}
	header := domain.CreditNote{
		InvoiceID:            inv.ID,
		CustomerID:           inv.CustomerID,
		Status:               domain.CreditNoteDraft, // issued by issueNoteTx, same tx
		Reason:               reason,
		SubtotalCents:        split.net,
		TaxAmountCents:       split.tax,
		TaxLines:             split.lines,
		TotalCents:           x,
		RefundAmountCents:    refund,
		OutOfBandAmountCents: oob,
		CommitRetiredCents:   r,
		Currency:             inv.Currency,
		RefundStatus:         domain.RefundNone,
	}
	line := domain.CreditNoteLineItem{
		Description:     "Refund for " + activity.FormatMoney(activity.Money{Cents: r, Currency: inv.Currency}) + " of unused prepaid credit",
		Quantity:        1,
		UnitAmountCents: x,
		AmountCents:     x,
	}
	return header, []domain.CreditNoteLineItem{line}, nil
}

// pendingDrawRefusal refuses a relief while invoice d is still to draw on the
// credit, with the one way out its state leaves the operator: finalize or
// void a draft, or wait for the collection pass that draws a queued invoice.
// A period's invoice is numbered when it is made, drafts included; only a
// top-up's draft has no number.
func pendingDrawRefusal(d domain.PendingCreditDraw) error {
	if d.Status == domain.InvoiceDraft {
		period := domain.FormatInclusivePeriod(d.PeriodStart, d.PeriodEnd, domain.LoadLocationOrUTC(d.Timezone))
		return errs.InvalidState(fmt.Sprintf(
			"Draft invoice %s for %s is waiting to use this credit; finalize or void it, then try again.", d.InvoiceNumber, period))
	}
	return errs.InvalidState(fmt.Sprintf(
		"Invoice %s draws this credit at the next collection pass; try again once that pass has run.", d.InvoiceNumber))
}

// failedRefundsStillCount names the notes whose failed card refunds still
// count in the card cap: "the failed card refund on CN-000003 still counts".
func failedRefundsStillCount(notes []string) string {
	if len(notes) == 1 {
		return "the failed card refund on " + notes[0] + " still counts"
	}
	return "the failed card refunds on " + strings.Join(notes, ", ") + " still count"
}

// disputeStateTx reads the disputes of the invoice's payment paymentIntentID
// on tx: open is a chargeback the bank holds (an appeal included), lost one
// it won. An inquiry is neither. A dispute on another payment of the invoice
// (a second charge) is not this payment's.
func (s *Service) disputeStateTx(ctx context.Context, tx *sql.Tx, invoiceID, paymentIntentID string) (open, lost bool, err error) {
	if paymentIntentID == "" {
		return false, false, nil
	}
	disputes, err := s.invoices.DisputesTx(ctx, tx, invoiceID, paymentIntentID)
	if err != nil {
		return false, false, err
	}
	for _, d := range disputes {
		open = open || (!d.Status.Inquiry() && !d.Status.Closed())
		lost = lost || d.Status == domain.DisputeLost
	}
	return open, lost, nil
}

// paymentLost reports whether the bank won a dispute on the invoice's own
// payment, read on a transaction of its own.
func (s *Service) paymentLost(ctx context.Context, tenantID string, inv domain.Invoice) (bool, error) {
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	_, lost, err := s.disputeStateTx(ctx, tx, inv.ID, inv.StripePaymentIntentID)
	return lost, err
}

// stepsBudget bounds a linked note's create and tax reversal, and a relief's
// transaction and refund, each run on a ctx their caller cannot cancel. A
// linked note takes it before the create, and a relief before its
// transaction: a unit that calls Stripe between its
// transactions takes one steps budget before its first transaction
// (docs/dev/code-standard.md). 5 minutes is above three Stripe calls at their
// limit, so a call that can still succeed is not cut.
const stepsBudget = 5 * time.Minute

func (s *Service) Get(ctx context.Context, tenantID, id string) (domain.CreditNote, error) {
	return s.store.Get(ctx, tenantID, id)
}

// GetWithLineItems fetches a credit note and its line items in one call.
// Used by the PDF download handler and any UI view that needs both.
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

// ListIssuedForInvoice returns every issued credit note on the invoice,
// newest first, with no page limit, for the invoice PDF.
func (s *Service) ListIssuedForInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error) {
	return s.store.ListIssuedByInvoice(ctx, tenantID, invoiceID)
}

// Count counts the credit notes the filter matches, ignoring its limit and
// offset.
func (s *Service) Count(ctx context.Context, filter ListFilter) (int, error) {
	return s.store.Count(ctx, filter)
}

// Stats counts every credit note by status and sums the issued ones per
// currency.
func (s *Service) Stats(ctx context.Context, tenantID string) (Stats, error) {
	return s.store.Stats(ctx, tenantID)
}

// IssuedCreditedCents sums the ISSUED credit notes against an invoice — the
// ones whose tax reversal is filed under their own reference. A void reverses
// the rest of the invoice's tax, so a note that was never issued, which
// reversed nothing, is not counted: counting it would under-reverse the
// tenant's output tax by its share.
func (s *Service) IssuedCreditedCents(ctx context.Context, tenantID, invoiceID string) (int64, error) {
	sums, err := s.store.InvoiceSums(ctx, tenantID, invoiceID)
	if err != nil {
		return 0, err
	}
	return sums.IssuedCents, nil
}

// auditIssuedTx writes the credit_note.issued audit row on tx, the one
// writer of it: the figures every issue states, and the keys the issuing
// path adds (facts), so each path's row keeps the keys it always had.
func (s *Service) auditIssuedTx(ctx context.Context, tx *sql.Tx, cn domain.CreditNote, facts map[string]any) error {
	if s.audit == nil {
		return nil
	}
	md := map[string]any{
		"credit_note_number":       cn.CreditNoteNumber,
		"invoice_id":               cn.InvoiceID,
		"customer_id":              cn.CustomerID,
		"total_cents":              cn.TotalCents,
		"out_of_band_amount_cents": cn.OutOfBandAmountCents,
		"credit_taken_back_cents":  cn.CommitRetiredCents,
		"reason":                   cn.Reason,
		"currency":                 cn.Currency,
	}
	maps.Copy(md, facts)
	if err := s.audit.LogInTx(ctx, tx, audit.Entry{
		Action:        "credit_note.issued",
		ResourceType:  "credit_note",
		ResourceID:    cn.ID,
		ResourceLabel: cn.CreditNoteNumber,
		Metadata:      md,
	}); err != nil {
		return fmt.Errorf("audit emission: %w", err)
	}
	return nil
}

// runPostIssueExternalLegs runs the POST-COMMIT external effects of a note's
// issue (commit relief, and a note recording a refund made in Stripe, whose
// refund is already done; ADR-080): the Stripe refund leg
// (idempotency-keyed hardcount_cn_<id>, refund_status persisted) and the
// upstream tax reversal (partial mode, sweep-recovered). A crash after the
// coordinator tx commits leaves the tax reversal to its sweep. Nothing sweeps
// the refund: the note's refund stays as last written, which the
// needs-attention list shows, and only Retry refund sends it. Returns the
// current row with the leg statuses.
func (s *Service) runPostIssueExternalLegs(ctx context.Context, tenantID, id string, cn domain.CreditNote, inv domain.Invoice) (domain.CreditNote, error) {

	// Paid-branch Stripe refund (EXTERNAL — cannot share the DB tx, per "no
	// network I/O in a DB transaction"). Idempotency contract: the deterministic
	// `hardcount_cn_<cn_id>` key makes a retry after a partial failure return the
	// original refund_id rather than double-refund; refund_status is persisted
	// immediately, and a failed, unknown or pending leg recovers via RetryRefund.
	// With no PaymentIntent there is nothing to hand Stripe, and the leg could
	// never succeed. Validation refuses such an allocation up front; this
	// keeps rows written before that guard from reaching Stripe.
	if inv.PaymentStatus == domain.PaymentSucceeded && cn.RefundAmountCents > 0 && cn.StripeRefundID == "" {
		unknownKey := ""
		// answer is true when Stripe answered (a refund or a refusal); the
		// write then moves refund_attempt_seq.
		answer := false
		if s.refunder != nil && inv.HasCardPayment() {
			idempotencyKey := issueRefundKey(cn.ID)
			refundID, refStatus, err := s.refunder.CreateRefund(ctx, inv.StripePaymentIntentID, cn.RefundAmountCents, idempotencyKey, cn.ID)
			switch {
			case err != nil && refundOutcomeUnknown(err):
				// No clear answer: Stripe may have refunded the customer.
				// "failed" here would invite a second refund by hand in
				// Stripe (#965). Keep the key: RetryRefund resends this
				// request with it.
				slog.ErrorContext(ctx, "stripe refund result unknown: the customer may have been refunded; the credit note's refund is 'unknown' until Retry refund checks Stripe",
					"credit_note_id", cn.ID, "idempotency_key", idempotencyKey, "error", err)
				cn.RefundStatus = domain.RefundUnknown
				unknownKey = idempotencyKey
			case err != nil && refundRequestNotRun(err):
				// Nothing reached Stripe, or Stripe refused the API key before
				// running the request. That is no answer: a Retry refund may
				// have sent this key too, and Stripe may have run that one, so
				// keep the key.
				slog.ErrorContext(ctx, refundNotMadeLog, "credit_note_id", cn.ID, "error", err)
				cn.RefundStatus = domain.RefundUnknown
				unknownKey = idempotencyKey
			case err != nil:
				// ERROR: the customer's money stays unreturned until the
				// operator acts.
				slog.ErrorContext(ctx, refundRefusedLog, "credit_note_id", cn.ID, "error", err)
				cn.RefundStatus, answer = domain.RefundFailed, true
			default:
				cn.StripeRefundID = refundID
				// Record what Stripe actually said — succeeded OR pending (async).
				// A pending refund settles later via the refund webhook; recording
				// a blanket "succeeded" here is the false-success bug this fixes.
				cn.RefundStatus, answer = refStatus, true
			}
		} else if !inv.HasCardPayment() {
			// Reachable only for a row written before the create-time guard:
			// there is no card, so this leg can never execute. "pending" would
			// claim a refund is in progress that cannot start, and would reach
			// the needs-attention queue only via the >72h rule. Say failed, and
			// say it loudly — RetryRefund names "returned another way"
			// (MarkRefundReturnedAnotherWay) rather than another doomed Stripe
			// call.
			slog.Warn("credit note allocates a card refund on an invoice not paid by card; refund leg cannot execute",
				"credit_note_id", cn.ID, "invoice_id", inv.ID, "paid_out_of_band", inv.PaidOutOfBand)
			cn.RefundStatus = domain.RefundFailed
		} else {
			cn.RefundStatus = domain.RefundPending
		}
		if cn.RefundStatus != domain.RefundNone {
			// Record the refund leg's OUTCOME on the same write (ADR-090).
			// The credit_note.issued row carries the refund AMOUNT, but not
			// whether the money actually went back: an issue-time `failed`
			// leg means the customer was NOT refunded, which is exactly the
			// alertable fact an operator greps for — and the webhook and
			// retry paths both record it. Only a real state move emits.
			//
			// The write runs on afterRefundCall's context: the caller's
			// context may have ended during the Stripe call.
			wctx, cancel := afterRefundCall(ctx)
			defer cancel()
			var emit func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error
			if s.audit != nil {
				emit = func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error {
					if !changed {
						return nil
					}
					return s.audit.LogInTx(wctx, tx, audit.Entry{
						Action:        domain.AuditActionUpdate,
						ResourceType:  "credit_note",
						ResourceID:    updated.ID,
						ResourceLabel: updated.CreditNoteNumber,
						Metadata: map[string]any{
							"action":              "refund_status_changed",
							"refund_status":       string(updated.RefundStatus),
							"prior_refund_status": string(prior),
							"stripe_refund_id":    updated.StripeRefundID,
							"invoice_id":          updated.InvoiceID,
							"customer_id":         updated.CustomerID,
						},
					})
				}
			}
			// The write compares the counter of the note just issued, so it
			// loses to an answer a Retry refund recorded meanwhile. If it then
			// skips a refund Stripe made that no note records, the store logs
			// that refund at ERROR (RefundNotRecordedError), and the request
			// still returns the issued note: an error would let a client
			// resend the request under its Idempotency-Key and issue a second
			// note.
			werr := s.store.UpdateRefundStatusAudited(wctx, tenantID, id, RefundStatusWrite{Status: cn.RefundStatus, StripeRefundID: cn.StripeRefundID, ExpectedPriorRefundID: "", ExpectedSeq: cn.RefundAttemptSeq, Answer: answer, UnknownKey: unknownKey, By: domain.MoveByIssue}, emit)
			if _, notRecorded := errors.AsType[*RefundNotRecordedError](werr); werr != nil && !notRecorded {
				// The note is issued (committed) and the refund leg already ran, so
				// failing the request now would only confuse its callers. The row stays
				// refund_status='none' with a refund amount, which the needs-attention
				// list surfaces after an hour; RetryRefund then adopts the refund
				// Stripe minted (metadata search) instead of creating a second one.
				slog.ErrorContext(ctx, "failed to persist refund status after the refund leg ran; the credit note will show in refunds needing attention — retry the refund",
					"credit_note_id", cn.ID, "refund_status", cn.RefundStatus,
					"stripe_refund_id", cn.StripeRefundID, "error", werr)
			}
		}
	}

	// Reverse the invoice's upstream tax liability so the tenant's tax reports
	// reflect the reduced revenue (EU VAT Directive Art. 90, UK VATA 1994, India
	// CGST §34). EXTERNAL call → post-commit. Preconditions: taxRev wired, the
	// invoice has a committed upstream transaction, and this CN hasn't already
	// reversed. The request is partial, so each note on an invoice reverses
	// only its own part: line by line from its stored split, or its total
	// flat (reversalFor).
	//
	// The note already carries tax_reversal_pending: the issue statement set
	// it in the issue transaction. A failure here keeps its message and the
	// next try (recordTaxReversalFailure); after a stop before this call
	// nothing is written. RetryPendingCreditNoteTaxReversal re-drives with
	// the same per-CN key until the reversal is stored, which clears the
	// marker. The ERROR is the alertable signal (as on the #310 void path).
	// #310 itself cannot recover this — it scans voided invoices,
	// while a CN reversal lands on a finalized/paid invoice and stamps
	// credit_notes.tax_transaction_id, structurally invisible to that sweep.
	// A lost dispute's note reverses no tax (TakeBackForLostDisputeTx).
	if s.taxRev != nil && inv.TaxTransactionID != "" && cn.TaxTransactionID == "" && cn.TotalCents > 0 && !cn.ReturnedByBank {
		res, err := s.taxRev.ReverseTax(ctx, tenantID, reversalFor(cn, inv.TaxTransactionID))
		if err != nil {
			slog.ErrorContext(ctx, "tax reversal failed; the sweep retries it while the credit note is marked tax_reversal_pending",
				"credit_note_id", cn.ID,
				"invoice_id", cn.InvoiceID,
				"tax_transaction_id", inv.TaxTransactionID,
				"error", err)
			s.recordTaxReversalFailure(ctx, cn, err)
		} else if res != nil && res.TransactionID != "" {
			if err := s.store.SetTaxTransaction(ctx, tenantID, id, res.TransactionID); err != nil {
				slog.Warn("tax reversal succeeded upstream but local persist failed",
					"credit_note_id", cn.ID,
					"reversal_transaction_id", res.TransactionID,
					"error", err)
			}
		}
	}

	// Status was already flipped to issued by the CAS; return the current row
	// (with the refund/tax fields persisted above). Read detached too: the
	// note is issued and its refund leg recorded, so an error here would tell
	// the caller nothing happened when something did.
	rctx, cancel := afterRefundCall(ctx)
	defer cancel()
	return s.store.Get(rctx, tenantID, id)
}

// RetryRefund re-attempts the Stripe refund for an already-issued
// credit note whose refund_status landed at `failed` (Stripe refused),
// `unknown` (Stripe gave no clear answer, #965, or a retry's request is
// running or stopped before Stripe answered) or `pending` (Stripe has not
// finished the refund). The credit-note itself stays issued — only the
// Stripe-refund leg retries.
//
// Industry parity: Stripe's own `credit_notes.refunds` array is
// append-only; refunds have their own status independent of the CN's
// status. Hardcount tracks a single refund per CN (no array), but the
// retry contract matches: the CN is a financial document that stays
// in its final state while the cash-back leg can be re-driven by the
// operator.
//
// Idempotency: convergence rests on looking the refund up at Stripe
// before any create (see the numbered contract below). The key moves
// only after an answer is recorded: from `failed` and `pending` it is
// hardcount_cn_<id>_r<refund_attempt_seq>; from `unknown`, the retry
// resends the unclear request under its own key (refund_unknown_key);
// from `none`, it resends the first request (hardcount_cn_<id>).
//
// Rejects when:
//   - CN status != issued (a voided note has no refund to send)
//   - refund_status not in (failed, unknown, pending, none) — succeeded is final
//   - refund_amount_cents == 0 (credit-only CN; no Stripe leg exists)
//   - Stripe is not connected for this mode (StripeConnected)
//   - invoice has no PaymentIntent (paid via credits only)
func (s *Service) RetryRefund(ctx context.Context, tenantID, id string) (domain.CreditNote, error) {
	cn, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.CreditNote{}, err
	}
	if cn.ReturnedAnotherWayAt != nil {
		return domain.CreditNote{}, errReturnedAnotherWay
	}
	if cn.Status != domain.CreditNoteIssued {
		return domain.CreditNote{}, errs.InvalidState(fmt.Sprintf(
			"can only retry refund on issued credit notes (current status: %s)", cn.Status))
	}
	switch cn.RefundStatus {
	case domain.RefundFailed, domain.RefundPending:
		// retry-eligible: the claim row of domain.RefundMove moves it to
		// unknown before the request.
	case domain.RefundUnknown:
		// Stripe gave no clear answer to the last request. The steps below
		// look for the refund first, then resend that same request.
		if cn.RefundUnknownKey == "" {
			// The store writes the key with the status, so this is a row
			// written outside it. Resending under any other key could start
			// a second refund, so refuse.
			return domain.CreditNote{}, fmt.Errorf("credit note %s: refund_status unknown with no stored request key; check the payment in Stripe before refunding", cn.ID)
		}
	case domain.RefundNone:
		// An issued CN with a refund allocation but NO recorded outcome is
		// the issue-crash window: the external leg ran (or was about to)
		// and the process died before the persist. The metadata search
		// below recovers a minted refund; finding none, a create is the
		// leg running for the first time. Refusing this state stranded the
		// exact lost-response class the adoption machinery exists for.
		// The first request may also still be running, so the create is a
		// resend of it, under its key (see below).
	case domain.RefundSucceeded:
		return domain.CreditNote{}, errs.InvalidState("refund already succeeded — nothing to retry")
	default:
		return domain.CreditNote{}, errs.InvalidState(fmt.Sprintf(
			"cannot retry refund with status %q (refund leg did not run on this CN)", cn.RefundStatus))
	}
	if cn.RefundAmountCents <= 0 {
		return domain.CreditNote{}, errs.InvalidState("credit-only credit note has no refund leg to retry")
	}
	// Refused before the claim below, so the credit note is unchanged.
	if err := s.refunder.StripeConnected(ctx); err != nil {
		return domain.CreditNote{}, err
	}
	inv, err := s.invoices.Get(ctx, tenantID, cn.InvoiceID)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("get invoice: %w", err)
	}
	// No path may refund a customer twice: a refund made in Stripe on this
	// invoice that is not settled yet may already be what this retry would
	// send (ADR-134).
	if err := s.refundBlockedByStripeRefund(ctx, nil, tenantID, cn.InvoiceID, blockRetry); err != nil {
		return domain.CreditNote{}, err
	}
	// After the bank won a dispute on the payment Hardcount sends nothing more
	// to its card: the customer has the money, and Stripe would refuse it.
	if lost, err := s.paymentLost(ctx, tenantID, inv); err != nil {
		return domain.CreditNote{}, err
	} else if lost {
		return domain.CreditNote{}, errs.InvalidState("The customer's bank reversed this payment in a dispute, so nothing more can go back to the card; mark this refund as returned another way, since the bank returned the money.")
	}
	// A refund leg written against an offline-paid invoice can never succeed,
	// because no Stripe payment backs it. Answer it as the state it is, so the
	// operator pays the customer back another way and marks the refund
	// returned another way (MarkRefundReturnedAnotherWay), which ends it; an
	// issued note cannot be voided.
	if !inv.HasCardPayment() {
		if !inv.PaidOutOfBand {
			return domain.CreditNote{}, errs.InvalidState("invoice has no PaymentIntent — refund cannot be processed via Stripe")
		}
		return domain.CreditNote{}, errs.InvalidState("This invoice was paid outside Stripe, so this card refund can never succeed. Once you have paid the customer back another way, mark the refund as returned another way.")
	}
	claimed := false

	// ADR-090 in-tx emission for the operator retry. Emitted UNCONDITIONALLY —
	// including when the persisted state doesn't move. The audit-worthy fact
	// here is not the state transition but the OPERATOR ACTION: this call
	// issues a real Stripe refund request against the customer's payment. An
	// idempotent re-drive (Stripe returns the same refund id and status) still
	// happened, and a compliance log that omits repeated cash-back attempts
	// because they converged is lying by silence. `changed` rides the row so a
	// reader can tell a state-moving retry from a converged one.
	//
	// This is deliberately the OPPOSITE of ApplyRefundWebhook's gate: there, a
	// no-op redelivery is a non-event Stripe happened to send twice, so
	// recording it would fabricate a transition that never occurred.
	// retryEmit returns the audit emission for one refund-status write of this
	// retry, with extra metadata keys, such as provider_error: Stripe's error
	// when the request failed. ectx is the context of that write.
	retryEmit := func(ectx context.Context, extra map[string]any) func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error {
		if s.audit == nil {
			return nil
		}
		return func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error {
			// Report the status this press read as the prior one, not the
			// claim's unknown. That holds for a write that landed, and for one
			// that changed nothing because it equals the claim (unknown with
			// this key). A write refused because another answer moved
			// refund_attempt_seq is reported as the row is: this press changed
			// nothing.
			if claimed && prior == domain.RefundUnknown && (changed || updated.RefundAttemptSeq == cn.RefundAttemptSeq) {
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
			for k, v := range extra {
				if s, isStr := v.(string); isStr && s == "" {
					continue // don't write empty reason keys
				}
				md[k] = v
			}
			return s.audit.LogInTx(ectx, tx, audit.Entry{
				Action:        domain.AuditActionUpdate,
				ResourceType:  "credit_note",
				ResourceID:    updated.ID,
				ResourceLabel: updated.CreditNoteNumber,
				Metadata:      md,
			})
		}
	}

	// ── Reconcile with provider truth BEFORE any create (ADR-063 amendment,
	// 2026-08-04). The old contract — re-call Create with the eternal
	// hardcount_cn_<id> key and let Stripe dedup — was broken twice over:
	// Stripe v1 idempotency keys EXPIRE after ~24h, while our own
	// needs-attention alert tells the operator to retry at 72h (a retried
	// stuck PARTIAL refund past the horizon minted a second live refund);
	// and within the horizon a key replay returns the SAVED create-time
	// response, so a webhook-recorded terminal `failed` could be overwritten
	// by a stale replayed `pending` that no webhook would ever correct.
	//
	// New contract, in order:
	//   1. Known refund id  → GetRefund (a READ — always current, never a
	//      replay) and persist what the provider says, except failed (that
	//      refund is what the retry replaces). succeeded → done
	//      (this also recovers a missed terminal webhook, the stand-in
	//      ADR-063 deferred the poller for). pending → refuse to mint a
	//      second refund while one is in flight. failed → fall through and
	//      create a genuinely new refund.
	//   2. No refund id (the create leg errored) → FindRefundForCreditNote
	//      by metadata hardcount_cn_id: if Stripe DID mint one despite the
	//      error, ADOPT it instead of duplicating (search-and-adopt,
	//      ADR-108's pattern). Found → persist and stop; the operator sees
	//      the adopted state and a second click walks path 1.
	//   3. Only when the provider confirms nothing viable exists → create.
	//      From `unknown` and `none`, the create is a resend of the last
	//      request under its own key (#965).
	//
	// Path 1 is skipped for `unknown`. Its stored id, if any, is a refund
	// Stripe already reported failed (a create runs only past a failed
	// one); the unclear request came after it. Reading that refund answers
	// "failed", which says nothing about the later request, and writing it
	// would put back the false "failed" that `unknown` replaced.
	if cn.StripeRefundID != "" && cn.RefundStatus != domain.RefundUnknown {
		provStatus, _, gerr := s.refunder.GetRefund(ctx, cn.StripeRefundID)
		if gerr != nil {
			return domain.CreditNote{}, fmt.Errorf("reconcile refund with provider: %w", gerr)
		}
		// A failed stored refund is what this retry replaces, so its
		// "failed" is not written: the claim below compares the status this
		// press read, and the write would make it lose.
		if provStatus != domain.RefundFailed {
			reconcileEmit := retryEmit(ctx, map[string]any{"reconciled_from_provider": true})
			// It compares the status read too: another press's claim
			// since this read keeps the refund id and counter.
			if perr := s.store.UpdateRefundStatusAudited(ctx, tenantID, id, RefundStatusWrite{Status: provStatus, StripeRefundID: cn.StripeRefundID, ExpectedPriorRefundID: cn.StripeRefundID, ExpectedSeq: cn.RefundAttemptSeq, ExpectedStatus: cn.RefundStatus, By: domain.MoveByRetry}, reconcileEmit); perr != nil {
				return domain.CreditNote{}, fmt.Errorf("persist reconciled refund status: %w", perr)
			}
		}
		switch provStatus {
		case domain.RefundSucceeded:
			return s.store.Get(ctx, tenantID, id)
		case domain.RefundPending:
			return domain.CreditNote{}, errs.InvalidState(fmt.Sprintf(
				"refund %s is still processing at Stripe — no new refund was created; it settles via webhook, or retry later", cn.StripeRefundID))
		}
		// Provider-confirmed failed → a new refund is legitimate. Fall
		// through to the search: a previous re-drive may have minted a
		// LIVE refund whose response was lost, and the stored id would
		// still point at the dead one. The search adopts live matches
		// only, so the dead id (provider-failed, hence not live) can
		// never be re-adopted — which is also what makes a pile of dead
		// prior attempts unable to shadow the create leg (the finder
		// review caught an exclude-one-id version of this livelocking
		// between two dead twins).
	}

	// Search-and-adopt (ADR-108's pattern) before any create, in BOTH lanes:
	// with no stored id (the create leg errored — Stripe may have minted one
	// anyway) and past a dead stored id (a lost re-drive may have too). Every
	// create stamps metadata hardcount_cn_id, so a lost refund is always
	// findable; adopting it is what makes convergence independent of the
	// idempotency key's 24h lifetime.
	foundID, foundStatus, ferr := s.refunder.FindRefundForCreditNote(ctx, inv.StripePaymentIntentID, cn.ID)
	if ferr != nil {
		return domain.CreditNote{}, fmt.Errorf("search provider refunds: %w", ferr)
	}
	if foundID != "" {
		adoptEmit := retryEmit(ctx, map[string]any{"adopted_from_provider": true})
		if perr := s.store.UpdateRefundStatusAudited(ctx, tenantID, id, RefundStatusWrite{Status: foundStatus, StripeRefundID: foundID, ExpectedPriorRefundID: cn.StripeRefundID, ExpectedSeq: cn.RefundAttemptSeq, Answer: true, By: domain.MoveByRetry}, adoptEmit); perr != nil {
			if nr, ok := errors.AsType[*RefundNotRecordedError](perr); ok {
				return domain.CreditNote{}, nr // its message is the operator's
			}
			return domain.CreditNote{}, fmt.Errorf("persist adopted refund: %w", perr)
		}
		return s.store.Get(ctx, tenantID, id)
	}

	// The key from `failed` or `pending` is built from refund_attempt_seq,
	// which only the write of Stripe's answer to a request moves:
	//   - until the next answer is recorded, every press sends the same key,
	//     and Stripe makes one refund: 409 while the first request runs, its
	//     saved answer after;
	//   - after an answer, such as a refusal, the next press sends a new key,
	//     so Stripe does not answer it with the refusal it saved. A new key
	//     "can start a second operation"
	//     (https://docs.stripe.com/error-low-level#content-errors), so it
	//     comes only after an answer.
	// From `unknown` and `none` no answer is recorded for the last request,
	// so that request is sent again under its own key: the stored one, or
	// the first request's, issueRefundKey. The search above cannot see a
	// refund Stripe is still making, which Stripe's incident recovery can
	// do later; the same key covers that too.
	idempotencyKey := fmt.Sprintf("hardcount_cn_%s_r%d", cn.ID, cn.RefundAttemptSeq)
	switch cn.RefundStatus {
	case domain.RefundUnknown:
		idempotencyKey = cn.RefundUnknownKey
	case domain.RefundNone:
		idempotencyKey = issueRefundKey(cn.ID)
	case domain.RefundFailed, domain.RefundPending:
		// Claim the attempt just before the request (the claim row of
		// domain.RefundMove): the note moves to unknown with this request's
		// key, which is its true state until Stripe's answer is recorded.
		// While it is unknown:
		//   - no refund webhook moves it, so a late event for the old refund
		//     cannot end the claim;
		//   - "returned another way" and Attach, which need it failed,
		//     refuse it, so neither lands while this refund may be made;
		//   - a second press resends this key, so Stripe makes one refund;
		//   - a press that stops leaves it unknown with this key.
		// The claim compares the status, refund id and counter read, so a
		// press that read before another's answer was recorded loses.
		if claimed, err = s.store.ClaimRefundForRetry(ctx, tenantID, cn.ID, cn.StripeRefundID, cn.RefundStatus, cn.RefundAttemptSeq, idempotencyKey); err != nil {
			return domain.CreditNote{}, err
		}
		if !claimed {
			if cur, gerr := s.store.Get(ctx, tenantID, cn.ID); gerr == nil && cur.ReturnedAnotherWayAt != nil {
				return domain.CreditNote{}, errReturnedAnotherWay
			}
			return domain.CreditNote{}, errs.InvalidState("The credit note's refund changed since it was read. Reload it and try again.")
		}
	}
	// Every write below records what this request did, so each compares the
	// counter it was sent under; a write that records Stripe's answer moves
	// it.
	write := func(w RefundStatusWrite) RefundStatusWrite {
		w.ExpectedPriorRefundID, w.ExpectedSeq = cn.StripeRefundID, cn.RefundAttemptSeq
		return w
	}
	refundID, _, refundErr := s.refunder.CreateRefund(ctx, inv.StripePaymentIntentID, cn.RefundAmountCents, idempotencyKey, cn.ID)
	// Stripe may have refunded the customer from here on, so what follows
	// records it on afterRefundCall's context: the caller's may have ended
	// during the call.
	wctx, cancel := afterRefundCall(ctx)
	defer cancel()
	if refundErr != nil {
		// Three kinds of error:
		//   - a refusal Stripe ran is "failed", an answer that moves the
		//     counter;
		//   - no clear answer is "unknown", which keeps this request's key
		//     for the next retry to resend (#965);
		//   - an error Stripe raised before running this request (an invalid
		//     API key, a key without refund permission) is "unknown" too:
		//     another press may have sent the same key, and Stripe may have
		//     run that one. Stripe saves no result for such an error, and
		//     says to retry "the same operation" with the same key
		//     (https://docs.stripe.com/error-low-level#content-errors).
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
		// Persist the still-failed state so the next retry has the latest error
		// context and the dashboard surfaces accurate status. It rides the same
		// audited write, and that emission is UNCONDITIONAL — a failed→failed
		// re-drive still records a row, carrying status_changed=false.
		//
		// That is deliberate, and it is the one place the "emit only on a
		// genuinely-mutated path" rule is inverted on purpose: the operator's
		// retry IS the fact. It hit Stripe. A row saying "the operator retried
		// this refund and it failed again" is exactly the money-path evidence an
		// auditor needs, and suppressing it because the STATUS did not move would
		// erase a real operator action. (The opposite of a webhook no-op
		// redelivery, which mutates nothing and must NOT emit.) The store REPORTS
		// whether state moved; this caller DECIDES that the action is the fact —
		// see the registry note on POST /v1/credit-notes/{id}/retry-refund.
		//
		// The persist error is LOGGED, never discarded, and the Stripe error stays
		// primary.
		failEmit := retryEmit(wctx, map[string]any{"provider_error": refundErr.Error()})
		if perr := s.store.UpdateRefundStatusAudited(wctx, tenantID, id, write(RefundStatusWrite{Status: status, StripeRefundID: cn.StripeRefundID, By: domain.MoveByRetry, UnknownKey: unknownKey, Answer: answer}), failEmit); perr != nil {
			slog.ErrorContext(ctx, "persist refund status after a failed retry",
				"credit_note_id", id, "refund_status", status, "error", perr)
		}
		return domain.CreditNote{}, fmt.Errorf("stripe refund retry: %w", refundErr)
	}

	// Read the refund's current status before recording it. Any request can
	// be answered from Stripe's saved response to an earlier one under its
	// key (https://docs.stripe.com/api/idempotent_requests), so the status
	// may be days old: a refund that has since failed would read
	// "succeeded". If the read fails, the note is unknown with this
	// request's key, so the next retry sends it again and reads the refund
	// then.
	refStatus, _, gerr := s.refunder.GetRefund(wctx, refundID)
	if gerr != nil {
		if perr := s.store.UpdateRefundStatusAudited(wctx, tenantID, id, write(RefundStatusWrite{Status: domain.RefundUnknown, StripeRefundID: cn.StripeRefundID, By: domain.MoveByRetry, UnknownKey: idempotencyKey}), retryEmit(wctx, nil)); perr != nil {
			slog.ErrorContext(ctx, "persist refund status after its read failed", "credit_note_id", id, "error", perr)
		}
		return domain.CreditNote{}, fmt.Errorf("refund %s exists at Stripe, but reading its status failed; retry again: %w", refundID, gerr)
	}

	// Record Stripe's actual status — a re-driven refund can come back `pending`
	// (still settling), not necessarily succeeded; the refund webhook settles it.
	// Recording a blanket succeeded here would re-introduce the false-success lie
	// and permanently 409 a legitimate later retry.
	if err := s.store.UpdateRefundStatusAudited(wctx, tenantID, id, write(RefundStatusWrite{Status: refStatus, StripeRefundID: refundID, By: domain.MoveByRetry, Answer: true}), retryEmit(wctx, nil)); err != nil {
		if nr, ok := errors.AsType[*RefundNotRecordedError](err); ok {
			return domain.CreditNote{}, nr // its message is the operator's
		}
		// Stripe call succeeded but local persist (or its audit emission —
		// shared fate) failed. Convergence is the METADATA, not the key: the
		// next retry's FindRefundForCreditNote finds this refund by
		// hardcount_cn_id and adopts it — no duplicate even after the key ages out.
		return domain.CreditNote{}, fmt.Errorf("persist refund status: %w", err)
	}

	return s.store.Get(wctx, tenantID, id)
}

// ApplyRefundWebhook applies an async refund-webhook status (already mapped to a
// Hardcount refund_status by the payment layer) to the credit note carrying
// stripeRefundID, monotonically (terminal wins; a stale 'pending' never clobbers
// a terminal). This is the source of truth for the async refund outcome
// (pending→succeeded/failed) that the create-call cannot observe. Returns
// ErrNotFound for an unknown/foreign refund id — the caller decides ack vs retry.
func (s *Service) ApplyRefundWebhook(ctx context.Context, tenantID, stripeRefundID string, status domain.RefundStatus, failureReason string) error {
	// The write reads one instant. No note holds the refund: the write
	// answers ErrNotFound itself.
	ctx = clock.EnsureEffectiveNow(ctx, s.clock)
	// ADR-090 in-tx emission: the refund-status transition and its audit
	// row commit together; the store fires the emission ONLY when the
	// monotonic guard actually flipped a row, so stale redeliveries never
	// fabricate evidence. `update` + metadata action discriminator keeps
	// the wire vocabulary frozen (renders via the FE's update branch); the
	// failed flip is the alertable value an operator greps for.
	var emit func(tx *sql.Tx, cn domain.CreditNote) error
	if s.audit != nil {
		emit = func(tx *sql.Tx, cn domain.CreditNote) error {
			return s.audit.LogInTx(ctx, tx, audit.Entry{
				Action:        domain.AuditActionUpdate,
				ResourceType:  "credit_note",
				ResourceID:    cn.ID,
				ResourceLabel: cn.CreditNoteNumber,
				Metadata: withoutEmpty(map[string]any{
					"action":                  "refund_status_changed",
					"refund_status":           string(status),
					"stripe_refund_id":        stripeRefundID,
					"invoice_id":              cn.InvoiceID,
					"customer_id":             cn.CustomerID,
					"provider_failure_reason": failureReason,
				}),
			})
		}
	}
	return s.store.ApplyRefundWebhookStatusAudited(ctx, tenantID, stripeRefundID, status, emit)
}

// errReturnedAnotherWay answers an action on a card refund the operator
// already marked as returned another way.
var errReturnedAnotherWay = errs.InvalidState("This card refund is already recorded as returned another way.")

// markableRefund refuses a mark of cn's card refund unless it failed and
// nothing else moved it since: the mark row of domain.RefundMove, checked
// here with the operator's words before the store's guarded write.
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
// failed card refund by another way than Stripe: the operator paid it back
// outside Stripe, or the customer's bank returned it in a dispute the
// operator lost. The refund
// moves to out_of_band, where nothing retries it, and the note's refund is no
// longer failed. It is the end of a failed refund for a relief and an
// ordinary note alike, since an issued note cannot be voided.
//
// It is allowed only while the refund is failed (Retry refund claims a
// failed refund before it calls Stripe, so the two never both land), and is
// refused while the bank holds a chargeback on the payment, and while a
// refund made in Stripe on the invoice is not recorded: that refund may be
// this one's money. It runs under the per-invoice credit-note lock, so a cap
// read on the invoice sees the note before or after, and its audit row is
// written on its transaction.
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
	if err := s.store.LockInvoiceTx(ctx, tx, tenantID, cn.InvoiceID); err != nil {
		return domain.CreditNote{}, err
	}
	// Read under the credit-note lock, which the Stripe refund recorder takes
	// before it writes a refund's row.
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
		// The transaction ends first: the read takes a connection of its own.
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
	if s.audit != nil {
		if err := s.audit.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionUpdate,
			ResourceType:  "credit_note",
			ResourceID:    cn.ID,
			ResourceLabel: cn.CreditNoteNumber,
			Metadata: withoutEmpty(map[string]any{
				"action":              "refund_returned_another_way",
				"refund_amount_cents": cn.RefundAmountCents,
				"stripe_refund_id":    cn.StripeRefundID,
				"invoice_id":          cn.InvoiceID,
				"customer_id":         cn.CustomerID,
				"currency":            cn.Currency,
			}),
		}); err != nil {
			return domain.CreditNote{}, fmt.Errorf("audit emission: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return domain.CreditNote{}, err
	}
	return s.store.Get(ctx, tenantID, cn.ID)
}
