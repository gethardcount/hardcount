package creditnote

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Every credit note on a paid top-up takes back the unused credit that its
// money paid for. An unused credit refund starts from the credit and works out
// the cash. A note for money that already went back (a refund made in Stripe,
// a lost dispute) starts from the cash and works out the credit. All three run
// these steps on one transaction:
//
//   1. take the invoice's credit-note lock and list its notes (LockNotesTx);
//   2. take the customer's credit lock and read the grant
//      (lockPaidTopupTx), then work out the note's total and its credit;
//   3. number, insert and issue the note, and take back the credit
//      (issueNoteTx).
//
// The tenant's number row is locked after the customer's credit lock, the
// order in which a top-up is paid. The other way round, a note could deadlock
// with the payment of the customer's other top-up.

// paidTopup is a paid top-up as its notes need it: its grant, what was paid,
// and the credit still unused. A note reads it under the customer's credit
// lock (lockPaidTopupTx), and the preview with no lock (readPaidTopupTx).
type paidTopup struct {
	domain.TopupGrant
	grossPaid int64 // what the top-up was paid
	unused    int64 // unusedCredit at the note's instant
}

// lockPaidTopupTx takes the customer's credit lock and reads the top-up. An
// issued invoice may still have to draw on the grant
// (TopupGrant.PendingDrawInvoice). This does not refuse then; only an unused
// credit refund does. Other notes record money that has already gone back.
//
// What credit then does not cover of that invoice stays owed until the customer
// buys credit again or the invoice is voided. It is a usage invoice, and no
// card is charged for one (domain.Invoice.PaidFromCreditOnly).
func (s *Service) lockPaidTopupTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, unbilledCents int64) (paidTopup, error) {
	g, spendable, found, err := s.credits.LockTopupGrantAndBalanceTx(ctx, tx, tenantID, inv.ID, clock.Now(ctx))
	if err != nil {
		return paidTopup{}, err
	}
	if !found {
		return paidTopup{}, errNoFundedGrant(inv)
	}
	return newPaidTopup(inv, g, spendable, unbilledCents), nil
}

// readPaidTopupTx is lockPaidTopupTx without the lock, for the preview. It can
// be a moment old; the refund reads again under its locks.
func (s *Service) readPaidTopupTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, unbilledCents int64) (paidTopup, error) {
	g, spendable, found, err := s.credits.TopupGrantAndBalanceTx(ctx, tx, tenantID, inv.ID, clock.Now(ctx))
	if err != nil {
		return paidTopup{}, err
	}
	if !found {
		return paidTopup{}, errNoFundedGrant(inv)
	}
	return newPaidTopup(inv, g, spendable, unbilledCents), nil
}

// newPaidTopup puts together what was read about the top-up inv. What was paid
// is the invoice's total, tax included, so a note's cash has its share of the
// tax in it (splitNote). It is above zero, because a top-up's price and
// quantity are.
func newPaidTopup(inv domain.Invoice, g domain.TopupGrant, spendable, unbilledCents int64) paidTopup {
	return paidTopup{TopupGrant: g, grossPaid: inv.TotalAmountCents, unused: unusedCredit(g, spendable, unbilledCents)}
}

// errNoFundedGrant says that a paid top-up has no grant.
func errNoFundedGrant(inv domain.Invoice) error {
	return fmt.Errorf("invoice %s is a paid top-up with no funded grant: its payment funds the grant in the same transaction, so this is corrupted state", inv.ID)
}

// cashFor is the cash credit refunds at the price paid (topupNoteCash).
func (t paidTopup) cashFor(credit int64) int64 {
	return topupNoteCash(t.grossPaid, t.GrantedCents, t.RevokedByNotesCents, credit)
}

// creditFor is the most credit that cash pays for at the price paid: the
// largest credit with cashFor(credit) <= cash. It searches by halving, which
// works because cashFor never falls as credit grows.
func (t paidTopup) creditFor(cash int64) int64 {
	lo, hi := int64(0), t.GrantedCents-t.RevokedByNotesCents
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if t.cashFor(mid) <= cash {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// creditToRevokeFor is the credit to take back when amount has already gone
// back to the customer: what it pays for at the price paid, but no more than
// is unused. When amount is all of leftToReturn, all the unused credit goes,
// so no credit is left from a payment returned in full.
func (t paidTopup) creditToRevokeFor(amount, leftToReturn int64) int64 {
	if amount >= leftToReturn {
		return t.unused
	}
	return min(t.creditFor(amount), t.unused)
}

// issueNoteTx numbers, inserts and issues a note on tx, and takes its
// RevokedCreditCents from the top-up's grant. locked is the invoice's notes
// that the note was worked out from. The caller commits and writes the audit
// rows, and has taken the locks in the order at the top of this file.
func (s *Service) issueNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, locked LockedNotes, note domain.CreditNote, lines []domain.CreditNoteLineItem) (domain.CreditNote, error) {
	cn, err := s.store.InsertNoteTx(ctx, tx, tenantID, locked, s.numbers, note, lines)
	if err != nil {
		return domain.CreditNote{}, err
	}
	// The insert returns this as false, because it is read from the dispute,
	// which names the note only later.
	cn.ReturnedByBank = note.ReturnedByBank
	// A lost dispute's note reverses no tax (RevokeForLostDisputeTx).
	issued, err := s.store.IssueDraftTx(ctx, tx, tenantID, cn.ID, !cn.ReturnedByBank)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("issue credit note %s: %w", cn.CreditNoteNumber, err)
	}
	if !issued {
		return domain.CreditNote{}, fmt.Errorf("credit note %s is not a draft on the transaction that created it (impossible; investigate)", cn.ID)
	}
	cn.Status = domain.CreditNoteIssued
	if cn.RevokedCreditCents > 0 {
		if err := s.credits.RevokeForTopupNoteTx(ctx, tx, tenantID, domain.TopupRevocation{
			InvoiceID:          inv.ID,
			CreditNoteID:       cn.ID,
			CreditNoteNumber:   cn.CreditNoteNumber,
			CreditCents:        cn.RevokedCreditCents,
			RefundedGrossCents: cn.TotalCents,
			GrossPaidCents:     inv.TotalAmountCents,
			LostDispute:        cn.ReturnedByBank,
		}); err != nil {
			return domain.CreditNote{}, fmt.Errorf("revoke the credit of credit note %s: %w", cn.CreditNoteNumber, err)
		}
	}
	return cn, nil
}

// noteSums adds up the totals and the tax of the invoice's notes that are not
// voided.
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

// amountLeftToReturn is what an invoice has left to return: its total, less
// its notes that are not voided, less the refunds of its payment that no note
// holds (stripeCents). Those in flight count, because they may still return
// money. Every path that returns money uses this figure, with notes and
// stripeCents read under the credit-note lock.
//
// Nothing checks what the card has left, because that is never less: the card
// paid the whole total in one payment. The exception is an invoice that an
// earlier version paid partly with credit. A refund made in Stripe can then
// fit this figure and still be more than the records leave on the card, and it
// gets a note (ADR-134 names the cases).
//
// Example: a top-up of 100.00 paid by card has a note of 50.00 returned
// another way, and a dismissed refund of 40.00 made in Stripe that no note
// holds. 100.00 − 50.00 − 40.00 leaves 10.00.
func amountLeftToReturn(inv domain.Invoice, notes []domain.CreditNote, stripeCents int64) (int64, error) {
	returned, _, err := noteSums(inv.ID, notes)
	if err != nil {
		return 0, err
	}
	return inv.TotalAmountCents - returned - stripeCents, nil
}

// ReadAmountLeftToReturn is amountLeftToReturn on a transaction of its own,
// for display. The notice of a lost dispute uses it to say whether money is
// still to be recorded.
func (s *Service) ReadAmountLeftToReturn(ctx context.Context, tenantID string, inv domain.Invoice) (int64, error) {
	tx, err := s.store.BeginTx(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)
	notes, err := s.store.ListByInvoiceTx(ctx, tx, inv.ID)
	if err != nil {
		return 0, err
	}
	stripeCents, err := s.store.StripeRefundsWithNoNoteTx(ctx, tx, inv.ID, "")
	if err != nil {
		return 0, err
	}
	return amountLeftToReturn(inv, notes, stripeCents)
}

// disputeLossReason is the reason on the note that records a lost dispute.
const disputeLossReason = "Payment reversed in a dispute"

// RevokeForLostDisputeTx records a lost dispute on a top-up's own payment
// (domain.InvoiceDispute.LossTakesCredit). It issues one credit note for what
// the bank returned, no more than the invoice has left to return, and takes
// back the unused credit that money paid for. The note says the money went
// back another way, because the bank returned it, and Hardcount emails it to
// nobody. It returns the note's ID, or "" when nothing is left to return.
//
// The caller holds the invoice row lock that it took for the dispute, and read
// unbilledCents (UnbilledUsageCents) before its transaction.
//
// The note has no tax and reverses none, so the payment's tax stays reported,
// as it does at Stripe: "Stripe won't: ... Automatically create a tax reversal
// for disputes" (docs.stripe.com/tax/payment-intent/simplified; ADR-080).
func (s *Service) RevokeForLostDisputeTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, d domain.InvoiceDispute, unbilledCents int64) (string, error) {
	ctx = clock.EnsureEffectiveNow(ctx, s.clock)
	cn, err := s.issueLostDisputeNoteTx(ctx, tx, tenantID, inv, d, unbilledCents)
	if err != nil {
		return "", fmt.Errorf("record lost dispute %s as a credit note: %w", d.StripeDisputeID, err)
	}
	if cn.ID == "" {
		return "", nil
	}
	facts := map[string]any{"origin": "dispute_lost", "stripe_dispute_id": d.StripeDisputeID}
	// The create row has the same facts as the issued row.
	if err := s.auditNoteTx(ctx, tx, domain.AuditActionCreate, cn, issuedMetadata(cn, facts)); err != nil {
		return "", fmt.Errorf("audit emission: %w", err)
	}
	if err := s.auditIssuedTx(ctx, tx, cn, facts); err != nil {
		return "", err
	}
	return cn.ID, nil
}

// issueLostDisputeNoteTx makes RevokeForLostDisputeTx's note. It writes
// nothing and returns an empty note when the invoice has nothing left to
// return.
func (s *Service) issueLostDisputeNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, d domain.InvoiceDispute, unbilledCents int64) (domain.CreditNote, error) {
	locked, err := s.store.LockNotesTx(ctx, tx, tenantID, inv.ID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	stripeCents, err := s.store.StripeRefundsWithNoNoteTx(ctx, tx, inv.ID, "")
	if err != nil {
		return domain.CreditNote{}, err
	}
	leftToReturn, err := amountLeftToReturn(inv, locked.notes, stripeCents)
	if err != nil || leftToReturn <= 0 {
		return domain.CreditNote{}, err
	}
	total := min(d.AmountCents, leftToReturn)
	topup, err := s.lockPaidTopupTx(ctx, tx, tenantID, inv, unbilledCents)
	if err != nil {
		return domain.CreditNote{}, err
	}
	note := domain.CreditNote{
		InvoiceID:            inv.ID,
		CustomerID:           inv.CustomerID,
		Status:               domain.CreditNoteDraft,
		Reason:               disputeLossReason,
		SubtotalCents:        total,
		TotalCents:           total,
		OutOfBandAmountCents: total,
		RevokedCreditCents:   topup.creditToRevokeFor(total, leftToReturn),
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
	return s.issueNoteTx(ctx, tx, tenantID, inv, locked, note, []domain.CreditNoteLineItem{line})
}

// UnbilledUsageCents is the customer's usage that no invoice has billed yet,
// in the invoice's currency. A note on a top-up counts it as credit already
// used. Read it before the note's transaction.
func (s *Service) UnbilledUsageCents(ctx context.Context, tenantID string, inv domain.Invoice) (int64, error) {
	byCurrency, err := s.unbilled.UnbilledUsage(ctx, tenantID, inv.CustomerID)
	if err != nil {
		return 0, fmt.Errorf("read the usage not invoiced yet: %w", err)
	}
	return byCurrency[strings.ToUpper(inv.Currency)], nil
}

// UnusedCredit is the credit the top-up still has unused at the time at, for
// display: the notice of an open chargeback says how much the customer can
// still use. It takes no lock. It is 0 when the invoice paid for no grant.
func (s *Service) UnusedCredit(ctx context.Context, tenantID, invoiceID string, at time.Time) (int64, error) {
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
