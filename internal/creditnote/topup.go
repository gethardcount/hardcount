package creditnote

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Every credit note on a paid top-up takes back the unused credit the money
// it records paid for. Relief works out the cash from the credit; a note for
// money that went back outside Hardcount (a refund made in Stripe, a lost
// dispute) works out the credit from the cash. Relief, a recorded refund and
// a lost dispute run issueNoteTx; the linked create runs createLinkedTx,
// then issueCreatedTx. Both make the same steps, each needing the one before:
//
//  1. under the invoice's credit-note lock, take the customer's credit lock
//     and the grant (holdTopupGrantTx), and work out the note's total and
//     the credit it takes back (topupHold);
//  2. number the note, then insert it;
//  3. issue the note and retire the credit on the same transaction
//     (issueCreatedTx).
//
// The number row comes after the customer's lock, the order a top-up's
// payment keeps (invoice FOR UPDATE, customer lock, number row): numbering
// first would deadlock with the payment of the customer's other top-up.

// topupHold is a top-up's grant as a note on it reads it, under the
// customer's credit lock.
type topupHold struct {
	TopupGrant
	grossPaid int64 // what the top-up was paid
	unused    int64 // unusedCredit at the note's instant
}

// holdTopupGrantTx takes the customer's credit lock and the top-up's grant
// on tx, with the unused credit at the note's instant. It does not refuse
// when an issued invoice is still to draw on the grant
// (TopupGrant.PendingDraw); only relief refuses then. Money returned outside
// Hardcount has already gone back, so the waiting invoice is charged to the
// card instead.
func (s *Service) holdTopupGrantTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, unbilledCents int64) (topupHold, error) {
	g, spendable, found, err := s.credits.LockTopupGrantAndBalanceTx(ctx, tx, tenantID, inv.ID, clock.Now(ctx))
	if err != nil {
		return topupHold{}, err
	}
	if !found {
		return topupHold{}, errNoFundedGrant(inv)
	}
	return newTopupHold(inv, g, spendable, unbilledCents), nil
}

// readTopupHoldTx is holdTopupGrantTx read with no lock, for the refund's
// preview: a moment stale beside a draw, which relief reads again under its
// locks.
func (s *Service) readTopupHoldTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, unbilledCents int64) (topupHold, error) {
	g, spendable, found, err := s.credits.TopupGrantAndBalanceTx(ctx, tx, tenantID, inv.ID, clock.Now(ctx))
	if err != nil {
		return topupHold{}, err
	}
	if !found {
		return topupHold{}, errNoFundedGrant(inv)
	}
	return newTopupHold(inv, g, spendable, unbilledCents), nil
}

// newTopupHold is the hold of a top-up's grant g as read, with the
// customer's spendable balance and the usage not invoiced yet. grossPaid is
// the top-up's total, which is above zero (its line's price and quantity
// are) and is what was paid for the credit, tax included: a note's cash is a
// share of it, and the note carries the top-up's tax on that share
// (splitNote).
func newTopupHold(inv domain.Invoice, g TopupGrant, spendable, unbilledCents int64) topupHold {
	return topupHold{TopupGrant: g, grossPaid: inv.TotalAmountCents, unused: unusedCredit(g, spendable, unbilledCents)}
}

// errNoFundedGrant is a paid top-up whose grant is missing.
func errNoFundedGrant(inv domain.Invoice) error {
	return fmt.Errorf("invoice %s is a paid top-up with no funded grant: its payment funds the grant in the same transaction, so this is corrupted state", inv.ID)
}

// cashFor is the cash credit refunds at the price paid (topupNoteCash).
func (h topupHold) cashFor(credit int64) int64 {
	return topupNoteCash(h.grossPaid, h.GrantedCents, h.CNRetiredCents, credit)
}

// creditFor is the most credit cash buys back at the price paid: the largest
// credit with cashFor(credit) <= cash, found by halving, since cashFor never
// falls as credit grows.
func (h topupHold) creditFor(cash int64) int64 {
	lo, hi := int64(0), h.GrantedCents-h.CNRetiredCents
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if h.cashFor(mid) <= cash {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// takes is the credit a note of total takes back when it would take r and
// the payment's documents allow room: a note that uses up what they allow
// takes all the unused credit, whatever the price says, so no credit
// outlives a payment returned in full.
func (h topupHold) takes(r, total, room int64) int64 {
	if usesUpRoom(total, room) {
		return h.unused
	}
	return min(r, h.unused)
}

// usesUpRoom says a note of total returns all of room, what the payment's
// documents still allow: such a note takes all the unused credit (takes).
func usesUpRoom(total, room int64) bool {
	return total >= room
}

// takesBackFor is the credit a note for money returned outside Hardcount
// takes back: what amount buys at the price paid, or all the unused credit
// when amount uses up room, what the payment's documents still allow.
func (h topupHold) takesBackFor(amount, room int64) int64 {
	return h.takes(h.creditFor(amount), amount, room)
}

// issueNoteTx makes a note for relief, a recorded refund or a lost dispute,
// on tx. It calls build under the credit-note lock (on a top-up, build takes
// the customer's lock); the store then numbers and inserts the note build
// returned. It issues the note and retires the credit it takes back from the
// top-up's grant (CommitRetiredCents). The caller owns tx and writes the
// audit rows.
func (s *Service) issueNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, build func(existing []domain.CreditNote) (domain.CreditNote, []domain.CreditNoteLineItem, error)) (domain.CreditNote, error) {
	// A lost dispute's note is told apart by the dispute naming it, which
	// happens after the insert, so the header's mark is carried here.
	var byBank bool
	cn, err := s.store.CreateUnderInvoiceLockDynamicTx(ctx, tx, tenantID, inv.ID, s.numbers, func(existing []domain.CreditNote) (domain.CreditNote, []domain.CreditNoteLineItem, error) {
		header, lines, err := build(existing)
		byBank = header.ReturnedByBank
		return header, lines, err
	})
	if err != nil {
		return domain.CreditNote{}, err
	}
	cn.ReturnedByBank = byBank
	return s.issueCreatedTx(ctx, tx, tenantID, inv, cn)
}

// issueCreatedTx issues, on tx, a note the same transaction created, and
// retires the credit it takes back (CommitRetiredCents) from the top-up's
// grant: the issue of every note that is issued as it is made (issueNoteTx,
// the linked create).
func (s *Service) issueCreatedTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, cn domain.CreditNote) (domain.CreditNote, error) {
	// Trivially won on a row this transaction created, but the one writer of
	// issued, and it stamps issued_at. A bank's return is issued with no tax
	// reversal owed (TakeBackForLostDisputeTx).
	won, err := s.store.TransitionStatusTx(ctx, tx, tenantID, cn.ID, domain.CreditNoteDraft, domain.CreditNoteIssued, !cn.ReturnedByBank)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("issue credit note %s: %w", cn.CreditNoteNumber, err)
	}
	if !won {
		return domain.CreditNote{}, fmt.Errorf("credit note %s lost its issue CAS on the transaction that created it (impossible; investigate)", cn.ID)
	}
	cn.Status = domain.CreditNoteIssued
	if cn.CommitRetiredCents > 0 {
		if _, err := s.credits.RetireForTopupNoteTx(ctx, tx, tenantID, inv.ID, cn.ID, cn.CreditNoteNumber, cn.CommitRetiredCents, cn.TotalCents, inv.TotalAmountCents, cn.ReturnedByBank); err != nil {
			return domain.CreditNote{}, fmt.Errorf("take back the credit of credit note %s: %w", cn.CreditNoteNumber, err)
		}
	}
	return cn, nil
}

// noteSums adds up the totals and the tax of the notes on the invoice that
// are not voided: what its documents already return.
func noteSums(invoiceID string, notes []domain.CreditNote) (total, tax int64, err error) {
	for _, cn := range notes {
		if cn.Status == domain.CreditNoteVoided {
			continue
		}
		if total, err = domain.SumCents(total, cn.TotalCents); err == nil {
			tax, err = domain.SumCents(tax, cn.TaxAmountCents)
		}
		if err != nil {
			return 0, 0, fmt.Errorf("credit notes on invoice %s: %w", invoiceID, err)
		}
	}
	return total, tax, nil
}

// documentsRoom is the one room: what an invoice's documents still leave to
// return. It is the invoice's total, less the totals of its notes not voided,
// less the refunds made in Stripe of its payment that no note holds
// (card.StripeCents), in flight ones too, since they returned or may return
// money. Relief, decide, the linked create, a recorded note's take-back on a
// top-up and a lost dispute's note read it, from notes and card read under
// the credit-note lock; DocumentsRoom reads it for the lost notice. The
// invoice list's outside_return_unrecorded filter writes the same figure in
// SQL (invoice/postgres.go): a change to one is a change to the other.
//
// Example: a top-up of 100.00 paid by card, a note of 50.00 all out of band,
// and a refund of 40.00 made in Stripe that was dismissed, so no note holds
// it: 100.00 − 50.00 − 40.00 = 10.00 left.
func documentsRoom(inv domain.Invoice, notes []domain.CreditNote, card cardRoom) (int64, error) {
	returned, _, err := noteSums(inv.ID, notes)
	if err != nil {
		return 0, err
	}
	return inv.TotalAmountCents - returned - card.StripeCents, nil
}

// DocumentsRoom is documentsRoom read on a transaction of its own, for
// display: the lost notice says whether a loss still has room to record.
func (s *Service) DocumentsRoom(ctx context.Context, tenantID string, inv domain.Invoice) (int64, error) {
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)
	notes, err := s.refunds.ListByInvoiceTx(ctx, tx, inv.ID)
	if err != nil {
		return 0, err
	}
	card, err := s.cardRoomTx(ctx, tx, inv, "")
	if err != nil {
		return 0, err
	}
	return documentsRoom(inv, notes, card)
}

// cardRoom is what the card that paid an invoice has left to refund, read
// under its credit-note lock: the card payment less the credit notes' card
// refunds and the refunds made in Stripe that no note holds
// (domain.CardRefundsSQL). Every card refund a note records must fit it. lost
// says the bank won a dispute on the payment. Relief then sends nothing to
// the card (reliefSplit, sendable); a path that records a refund already
// made (RecordStripeRefund, the linked create) still records it.
type cardRoom struct {
	CardRefunds
	lost       bool
	refundable int64
}

// sendable is what a refund may still send to the card: nothing after a lost
// dispute, otherwise what the card has left.
func (c cardRoom) sendable() int64 {
	if c.lost {
		return 0
	}
	return c.refundable
}

// errNothingMoreToTheCard refuses a refund a path would send to the card
// after the bank won a dispute on the payment: Stripe refuses it
// (charge_disputed), and the customer already has the money. instead says
// what the operator does with the amount.
func errNothingMoreToTheCard(instead string) error {
	return errs.Invalid("refund_amount_cents",
		"The customer's bank reversed this payment in a dispute, so nothing more can go back to the card; "+instead)
}

// cardRoomTx reads the invoice's cardRoom on tx, leaving out the refund made
// in Stripe exceptRefundID, the one a caller is recording.
func (s *Service) cardRoomTx(ctx context.Context, tx *sql.Tx, inv domain.Invoice, exceptRefundID string) (cardRoom, error) {
	refunds, err := s.store.CardRefundsTx(ctx, tx, inv.ID, exceptRefundID)
	if err != nil {
		return cardRoom{}, err
	}
	_, lost, err := s.disputeStateTx(ctx, tx, inv.ID, inv.StripePaymentIntentID)
	if err != nil {
		return cardRoom{}, err
	}
	committed, err := domain.SumCents(refunds.NotesCents, refunds.StripeCents)
	if err != nil {
		return cardRoom{}, fmt.Errorf("card refunds of invoice %s: %w", inv.ID, err)
	}
	return cardRoom{CardRefunds: refunds, lost: lost, refundable: inv.CardRefundableCents(committed)}, nil
}

// disputeLossReason is the reason of the note that records a lost dispute.
const disputeLossReason = "Payment reversed in a dispute"

// errNothingToRecord stops a loss's note when the payment's documents
// already return all of it.
var errNothingToRecord = errors.New("the payment's credit notes already return all of it")

// TakeBackForLostDisputeTx records, on the caller's transaction, a
// dispute lost on a top-up's own payment (domain.InvoiceDispute
// .LossTakesCredit): one issued credit note for what the bank returned, no
// more than the payment's documents still allow, as money returned out of
// band (the bank returned it: not a card refund, and Hardcount emails it to
// no one), taking back the unused credit that money paid for. It returns the
// note's id, or "" when the documents have no room left. The caller holds the
// dispute's invoice row, and read unbilledCents (UnbilledUsageCents) before
// its transaction.
//
// The note has no tax and is issued with no tax reversal owed, so the tax on
// the payment stays reported, as Stripe does (ADR-080's 2026-12-09
// amendment): "Stripe won't: ... Automatically create a tax reversal for
// disputes" (docs.stripe.com/tax/payment-intent/simplified).
func (s *Service) TakeBackForLostDisputeTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, d domain.InvoiceDispute, unbilledCents int64) (string, error) {
	if s.credits == nil || s.numbers == nil {
		return "", fmt.Errorf("recording a lost dispute on a top-up is not wired: it needs the credit granter and the number generator")
	}
	ctx = clock.EnsureEffectiveNow(ctx, s.clock)
	cn, err := s.issueNoteTx(ctx, tx, tenantID, inv, func(existing []domain.CreditNote) (domain.CreditNote, []domain.CreditNoteLineItem, error) {
		card, err := s.cardRoomTx(ctx, tx, inv, "")
		if err != nil {
			return domain.CreditNote{}, nil, err
		}
		room, err := documentsRoom(inv, existing, card)
		if err != nil {
			return domain.CreditNote{}, nil, err
		}
		if room <= 0 {
			return domain.CreditNote{}, nil, errNothingToRecord
		}
		total := min(d.AmountCents, room)
		hold, err := s.holdTopupGrantTx(ctx, tx, tenantID, inv, unbilledCents)
		if err != nil {
			return domain.CreditNote{}, nil, err
		}
		header := domain.CreditNote{
			InvoiceID:            inv.ID,
			CustomerID:           inv.CustomerID,
			Status:               domain.CreditNoteDraft,
			Reason:               disputeLossReason,
			SubtotalCents:        total,
			TotalCents:           total,
			OutOfBandAmountCents: total,
			CommitRetiredCents:   hold.takesBackFor(total, room),
			Currency:             inv.Currency,
			RefundStatus:         domain.RefundNone,
			ReturnedByBank:       true,
		}
		line := domain.CreditNoteLineItem{
			Description:     "Payment reversed by the customer's bank (dispute " + d.StripeDisputeID + ")",
			Quantity:        1,
			UnitAmountCents: total,
			AmountCents:     total,
		}
		return header, []domain.CreditNoteLineItem{line}, nil
	})
	if errors.Is(err, errNothingToRecord) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("record lost dispute %s as a credit note: %w", d.StripeDisputeID, err)
	}
	facts := map[string]any{"origin": "dispute_lost", "stripe_dispute_id": d.StripeDisputeID}
	if s.audit != nil {
		// The create row states what the issued row states.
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
			Action: domain.AuditActionCreate, ResourceType: "credit_note", ResourceID: cn.ID, ResourceLabel: cn.CreditNoteNumber, Metadata: md,
		}); err != nil {
			return "", fmt.Errorf("audit emission: %w", err)
		}
	}
	if err := s.auditIssuedTx(ctx, tx, cn, facts); err != nil {
		return "", err
	}
	return cn.ID, nil
}

// UnbilledUsageCents is the customer's usage no invoice has billed yet in the
// invoice's currency (billing's figure), which a note on a top-up counts as
// credit already used. It is read before the note's transaction.
func (s *Service) UnbilledUsageCents(ctx context.Context, tenantID string, inv domain.Invoice) (int64, error) {
	if s.unbilled == nil {
		return 0, fmt.Errorf("the unbilled usage reader is not wired (call SetUnbilledUsageReader)")
	}
	byCurrency, err := s.unbilled.UnbilledUsage(ctx, tenantID, inv.CustomerID)
	if err != nil {
		return 0, fmt.Errorf("read the usage not invoiced yet: %w", err)
	}
	return byCurrency[strings.ToUpper(inv.Currency)], nil
}

// UnusedCredit is the credit the paid top-up invoiceID still has unused at
// `at` (unusedCredit), read with no lock, for display: the open-chargeback
// notice says how much the customer can still spend. 0 when the invoice
// funded no grant.
func (s *Service) UnusedCredit(ctx context.Context, tenantID, invoiceID string, at time.Time) (int64, error) {
	if s.credits == nil {
		return 0, fmt.Errorf("the credit granter is not wired")
	}
	inv, err := s.invoices.Get(ctx, tenantID, invoiceID)
	if err != nil {
		return 0, err
	}
	unbilled, err := s.UnbilledUsageCents(ctx, tenantID, inv)
	if err != nil {
		return 0, err
	}
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)
	g, spendable, found, err := s.credits.TopupGrantAndBalanceTx(ctx, tx, tenantID, invoiceID, at)
	if err != nil || !found {
		return 0, err
	}
	return unusedCredit(g, spendable, unbilled), nil
}
