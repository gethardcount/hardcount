package invoice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/platform/walk"
)

// The charge hold: which charge may run on an invoice, and the claims that take it.

// noLiveHostedPageSQL keeps every Hardcount charge off an invoice the customer
// may be paying on the hosted page: one payer at a time
// (domain.HostedCheckoutLiveSQL says when a page counts as live).
var noLiveHostedPageSQL = domain.NoLiveHostedPageSQL("invoices")

// openForPaymentSQL admits the invoices a charge may be sent for
// (domain.Invoice.OpenForPayment).
var openForPaymentSQL = domain.OpenForPaymentSQL("invoices")

// lockInvoiceForChargeClaim takes the invoice row lock before a charge
// claim's UPDATE. Without it the UPDATE could miss a hosted session created
// concurrently: the hosted claim (payment.CheckoutSessionStore.ClaimOpenAudited)
// holds FOR SHARE on this row while it inserts the session, but never changes
// the row, so an UPDATE whose snapshot predates that commit waits for the
// lock and then proceeds on its old snapshot, blind to the new session.
// Taking the lock in its own statement means the UPDATE that follows reads a
// snapshot taken after any such commit. found is false when the row is not
// visible. holdSet says whether a hold is set, live or ended: under the lock
// no other writer can change it before the claim's UPDATE.
func lockInvoiceForChargeClaim(ctx context.Context, tx *sql.Tx, id string) (found, holdSet bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT auto_charge_claimed_until IS NOT NULL FROM invoices WHERE id = $1 FOR UPDATE`, id).Scan(&holdSet)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return err == nil, holdSet, err
}

// chargeHoldFree is the claims' condition on the hold: no live hold
// (domain.ChargeHoldFreeSQL). Shared by every claim so they cannot drift
// apart.
var chargeHoldFree = domain.ChargeHoldFreeSQL("invoices")

// chargeHoldTTLSecs is domain.ChargeHoldTTL in the form the claims' SQL takes,
// so the TTL has one source (TestChargeHoldTiming pins the relations).
var chargeHoldTTLSecs = domain.ChargeHoldTTL.Seconds()

// claimChargeHold runs one claim: lock the row, then the UPDATE. `where` is
// the claim's whole predicate, and args fill its placeholders from $3. It
// returns the hold value written — the claim's token — or the zero
// ChargeHold when the claim was refused.
//
// When a hold is set, the claim can take it only if it has ended, and then
// it also moves charge_attempt_seq (domain/charge_hold.go says why). A caller
// reads the invoice again after its claim, so the key it builds uses the
// moved counter.
func (s *PostgresStore) claimChargeHold(ctx context.Context, tenantID, id, where string, args ...any) (domain.ChargeHold, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.ChargeHold{}, err
	}
	defer postgres.Rollback(tx)

	found, holdSet, err := lockInvoiceForChargeClaim(ctx, tx, id)
	if err != nil || !found {
		return domain.ChargeHold{}, err
	}
	claim := chargeClaimSQL(where)
	if holdSet {
		claim = chargeClaimEndedHoldSQL(where)
	}
	var until time.Time
	err = tx.QueryRowContext(ctx, claim, append([]any{id, chargeHoldTTLSecs}, args...)...).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ChargeHold{}, nil
	}
	if err != nil {
		return domain.ChargeHold{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ChargeHold{}, err
	}
	if holdSet {
		// Logs the taking of an ended hold, which leaves no other trace.
		slog.InfoContext(ctx, "charge claim took an ended hold: the earlier attempt confirmed nothing, and the charge counter moved",
			"invoice_id", id)
	}
	return domain.ChargeHold{Until: until}, nil
}

// chargeClaimSQL is a claim's UPDATE on an invoice with no hold set. Its
// WHERE is the invoice and the claim's predicate, and nothing else, so
// ChargeClaimStateOf, which reads ClaimAutoCollect's predicate, reads all of
// that claim (TestChargeClaimSQL_WhereIsThePredicateAlone).
func chargeClaimSQL(where string) string {
	return `
		UPDATE invoices
		SET auto_charge_claimed_until = now() + make_interval(secs => $2)
		WHERE id = $1 AND (` + where + `)
		RETURNING auto_charge_claimed_until`
}

// chargeClaimEndedHoldSQL is a claim's UPDATE on an invoice with a hold set.
// The predicate admits that hold only if it has ended, and then the UPDATE
// moves charge_attempt_seq too. It is its own literal, with the counter's
// "+ 1" written out, so TestChargeAttemptSeqBumpedByEveryPIStamp finds this
// writer of the counter.
func chargeClaimEndedHoldSQL(where string) string {
	return `
		UPDATE invoices
		SET auto_charge_claimed_until = now() + make_interval(secs => $2),
		    charge_attempt_seq = charge_attempt_seq + 1
		WHERE id = $1 AND (` + where + `)
		RETURNING auto_charge_claimed_until`
}

// chargeClaimWhere is the predicate of the claims other than
// ClaimAutoCollect: their own eligibility, a free hold, and no live hosted
// page. ClaimAutoCollect's predicate is autoCollectClaim, which
// ChargeClaimStateOf reads too.
func chargeClaimWhere(eligibility string) string {
	return eligibility + `
		  AND ` + chargeHoldFree + `
		  AND ` + noLiveHostedPageSQL
}

// ClaimAutoCollect takes the invoice's charge hold (migration 0141) for
// automatic collection, the collect sweep and the collect after a finalize:
// a 5-minute hold that lets exactly one run at a time collect the invoice,
// from credit, by settling it at $0, or with a card charge. The full
// eligibility predicate is re-asserted so the claim doubles as a freshness
// gate — under READ COMMITTED the UPDATE re-evaluates against the latest
// committed row, so an invoice settled by a webhook (or marked failed/unknown
// by a rival leader) between list and claim fails the claim rather than being
// charged stale. It refuses while a live hold is set, and takes an ended
// one (chargeHoldFree, claimChargeHold).
//
// Two load-bearing choices:
//   - updated_at is NOT touched. It feeds the attention banner's age
//     ("since"), the reconciler sweeps' staleness cool-offs, and the past-due
//     view's proxies — a claim write that touched it would make every
//     claimed invoice look freshly-active once per window.
//   - DB-side now() on both sides of the hold comparison, so the hold and
//     its expiry are measured on one clock.
//
// Deliberately per-invoice, not stamped at list time — a batch-wide hold
// cannot cover a serial 50-invoice loop. The list stays claim-blind: a held
// row is listed and skipped here when its claim fails.
func (s *PostgresStore) ClaimAutoCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	return s.claimChargeHold(ctx, tenantID, id, autoCollectClaim.where())
}

// claimCondition is one condition of a claim's predicate, and what
// ChargeClaimStateOf answers when it is the first that does not hold.
type claimCondition struct {
	sql     string
	ifFalse domain.ChargeClaimState
}

type claimConditions []claimCondition

// autoCollectClaim is ClaimAutoCollect's whole predicate, one list for the
// claim and the read: the claim's WHERE is the AND of the conditions, and
// ChargeClaimStateOf answers for the first that does not hold. So a condition
// is in both or in neither; adding one means adding an entry with its
// answer. The order picks the answer when several do not hold.
var autoCollectClaim = claimConditions{
	{`status = 'finalized'`, domain.ChargeNothingToCharge},
	// A charge whose result is not known yet holds the invoice.
	{domain.PaymentNotInFlightSQL("invoices"), domain.ChargeHeldByAttempt},
	{`payment_status = 'pending'`, domain.ChargeNothingToCharge},
	{`auto_charge_pending = TRUE`, domain.ChargeNothingToCharge},
	{chargeHoldFree, domain.ChargeHeldByAttempt},
	{noLiveHostedPageSQL, domain.ChargePayingOnHostedPage},
}

// where is the conditions' AND: the claim's predicate.
func (cs claimConditions) where() string {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = "(" + c.sql + ")"
	}
	return strings.Join(parts, "\n\t\t  AND ")
}

// state is the read's answer: for the first condition that is not true (false
// or NULL, as the WHERE takes neither), its answer; else claimable.
func (cs claimConditions) state() string {
	var b strings.Builder
	b.WriteString("CASE")
	for _, c := range cs {
		fmt.Fprintf(&b, "\n\t\t  WHEN (%s) IS NOT TRUE THEN %d", c.sql, int(c.ifFalse))
	}
	fmt.Fprintf(&b, "\n\t\t  ELSE %d\n\t\tEND", int(domain.ChargeClaimable))
	return b.String()
}

// ChargeClaimStateOf says whether ClaimAutoCollect would take the invoice now,
// and if not, why not, in one read outside any lock: it walks the claim's
// own conditions (autoCollectClaim). Only to say what is left of a charge a
// run did not make; never a gate. An invoice RLS does not show, or that does
// not exist, has nothing to charge, as the claim's row lock finds nothing.
func (s *PostgresStore) ChargeClaimStateOf(ctx context.Context, tenantID, id string) (domain.ChargeClaimState, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)
	var state domain.ChargeClaimState
	err = tx.QueryRowContext(ctx, `SELECT `+autoCollectClaim.state()+` FROM invoices WHERE id = $1`, id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ChargeNothingToCharge, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the invoice's charge claim: %w", err)
	}
	return state, nil
}

// ReleaseChargeHold clears the hold its owner took, and only that hold: the
// UPDATE compares the value the owner's claim wrote. An owner that stalled
// past its hold would otherwise clear the hold of the charge that took the
// invoice next. domain/charge_hold.go lists the other writes that clear a
// hold.
//
// Owners call it on paths that can have taken no money: a failed credit
// apply, no card, nothing owed, the charge's re-check refusing, unreadable
// credentials, or a 429 or a refused key on the create. It does not write
// updated_at (see ClaimAutoCollect).
//
// It runs to completion even when the caller's context has ended (an operator
// closing the tab, a shutdown). A lost release would leave the invoice
// refused by every charge, void and offline payment until the hold ended.
func (s *PostgresStore) ReleaseChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold) error {
	if !hold.Held() {
		return nil
	}
	ctx, cancel := run.Record(ctx)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	if _, err := tx.ExecContext(ctx,
		`UPDATE invoices SET auto_charge_claimed_until = NULL
		 WHERE id = $1 AND auto_charge_claimed_until = $2`,
		id, hold.Until); err != nil {
		return err
	}
	return tx.Commit()
}

// EndUnstampedAttempt ends a charge attempt that put no PaymentIntent on the
// invoice, so it confirmed nothing (ADR-137): its create got an unclear
// answer, or StampPendingConfirm did not apply or failed. It clears the hold
// and moves the charge counter (domain/charge_hold.go says why).
//
// The UPDATE applies only when both of these hold:
//   - The hold is still the caller's. Without it, the write would clear a
//     hold another charge has taken since.
//   - charge_attempt_seq is still the one the caller's key was built from.
//     Without it, the counter would move again after another writer moved it.
//
// Both prevent the harm this write must avoid: ending an attempt that is not
// the caller's.
//
// When it does not apply or fails, the hold ends by itself, at most 5 minutes
// after its claim, and the next claim moves the counter. It runs to completion
// after the caller's context has ended, as ReleaseChargeHold does.
func (s *PostgresStore) EndUnstampedAttempt(ctx context.Context, tenantID, id string, hold domain.ChargeHold, attemptSeq int64) error {
	if !hold.Held() {
		return nil
	}
	clearCtx, cancel := run.Record(ctx)
	defer cancel()
	tx, err := s.db.BeginTx(clearCtx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(clearCtx, `
		UPDATE invoices
		SET auto_charge_claimed_until = NULL, charge_attempt_seq = charge_attempt_seq + 1
		WHERE id = $1 AND auto_charge_claimed_until = $2 AND charge_attempt_seq = $3
	`, id, hold.Until, attemptSeq); err != nil {
		return err
	}
	return tx.Commit()
}

// ChargeHoldStateTx reads whether the invoice's charge hold is live (ADR-127). The
// caller must hold the invoice's row lock on tx — every claim takes that lock
// before it writes the hold, so the answer cannot change before tx commits.
// Read on the database's clock (the claims write the hold with now(), so a
// Go-side compare would mix clocks). Void and offline payment refuse on it
// (#975, PaymentBlocksActionHeld).
func (s *PostgresStore) ChargeHoldStateTx(ctx context.Context, tx *sql.Tx, id string) (domain.ChargeHoldState, error) {
	var live bool
	if err := tx.QueryRowContext(ctx,
		`SELECT `+domain.ChargeHoldLiveSQL("invoices")+` FROM invoices WHERE id = $1`, id,
	).Scan(&live); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ChargeHoldNone, errs.ErrNotFound
		}
		return domain.ChargeHoldNone, fmt.Errorf("read charge hold: %w", err)
	}
	if live {
		return domain.ChargeHoldLive, nil
	}
	return domain.ChargeHoldNone, nil
}

// ChargeHoldState reads the invoice's hold outside any lock. Only for
// choosing what to tell an operator whose claim was refused; never a gate.
func (s *PostgresStore) ChargeHoldState(ctx context.Context, tenantID, id string) (domain.ChargeHoldState, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.ChargeHoldNone, err
	}
	defer postgres.Rollback(tx)
	return s.ChargeHoldStateTx(ctx, tx, id)
}

// ChargesHeld reports which of the invoices have a live charge hold, read
// outside any lock. One read for a list page; invoices with no live hold are
// absent. Display only, never a gate.
func (s *PostgresStore) ChargesHeld(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]bool, error) {
	held, err := s.invoicesMatching(ctx, tenantID, invoiceIDs, domain.ChargeHoldLiveSQL("invoices"))
	if err != nil {
		return nil, fmt.Errorf("charges held: %w", err)
	}
	return held, nil
}

// ConfirmChargeHold is the charge's re-check right before it sends
// (ADR-127). The charge sends nothing on false. It is true only when all of
// these hold (domain/charge_hold.go):
//   - The hold is still the one the owner wrote. Without it, a charge that
//     stalled past its hold would send while another charges.
//   - The hold has at least domain.ChargeSendMargin left. Without it, a
//     request for this attempt could start after its hold ends.
//   - charge_attempt_seq is still the one the idempotency key was built
//     from. Without it, the charge would send on a read that a later write
//     has changed.
//
// The invoice's status and payment status need no check, as in
// StampPendingConfirm.
func (s *PostgresStore) ConfirmChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold, attemptSeq int64) (bool, error) {
	if !hold.Held() {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)

	var ok bool
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(
			auto_charge_claimed_until = $2
			AND auto_charge_claimed_until > clock_timestamp() + make_interval(secs => $3)
			AND charge_attempt_seq = $4,
			false)
		FROM invoices WHERE id = $1
	`, id, hold.Until, domain.ChargeSendMargin.Seconds(), attemptSeq).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("confirm charge hold: %w", err)
	}
	return ok, nil
}

// ClaimManualCollect takes the charge hold for Collect payment
// (POST /invoices/{id}/collect). It shares the auto-charge sweep's hold, so
// the two never charge one invoice at once: they send the same idempotency
// key only while they read the same counter and card, so Stripe alone cannot
// be relied on to dedupe them. 'unknown' is excluded: a payment that
// may have succeeded is the reconciler's, never charged again blind.
//
// It admits an invoice open for payment (domain.Invoice.OpenForPayment): a
// finalized one, or an unpaid top-up, which its payment issues. An uncollectible
// invoice is excluded (ADR-113): a written-off invoice is settled only by a
// recorded payment, never by a charge Hardcount starts. So is a top-up past
// its pay window, at the request's instant (domain.TopupPayableSQL).
func (s *PostgresStore) ClaimManualCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	return s.claimChargeHold(ctx, tenantID, id, chargeClaimWhere(`payment_status IN ('pending', 'failed')
		  AND `+openForPaymentSQL+`
		  AND `+domain.TopupPayableSQL("invoices", "$3")+`
		  AND amount_due_cents > 0`), clock.Now(ctx))
}

// ListAutoChargePending returns one page of invoices queued for the
// auto-charge sweep, after the cursor `after`, oldest first. The engine pages
// through the whole queue every tick, because some invoices stay queued: a
// usage invoice until credit covers it, an operator's until there is a card.
// Enough of them would fill the first page for good, and hide newer ones.
func (s *PostgresStore) ListAutoChargePending(ctx context.Context, after walk.Key, limit int) ([]domain.Invoice, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	if limit <= 0 {
		limit = 50
	}

	// TxBypass crosses tenants for the scheduler sweep; livemode must still
	// be honoured explicitly from ctx (see scheduler fan-out in #13).
	rows, err := tx.QueryContext(ctx, `
		SELECT `+invCols+` FROM invoices i
		WHERE i.auto_charge_pending = TRUE
		  AND i.payment_status = 'pending'
		  AND i.status = 'finalized'
		  AND i.livemode = $1
		  AND (i.created_at, i.id) > ($3, $4)
		ORDER BY i.created_at ASC, i.id ASC
		LIMIT $2
	`, livemode, limit, after.At, after.ID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var invoices []domain.Invoice
	for rows.Next() {
		var inv domain.Invoice
		if err := rows.Scan(s.scanInvDest(&inv)...); err != nil {
			return nil, err
		}
		invoices = append(invoices, inv)
	}
	return invoices, rows.Err()
}

// HostedPaymentUnsettledTx reads domain.HostedPaymentUnsettledSQL for one
// invoice on tx. Run after the row lock, in its own statement, so it sees a
// hosted claim that committed while this transaction waited for the lock:
// under READ COMMITTED each statement reads the latest commits.
func (s *PostgresStore) HostedPaymentUnsettledTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var live bool
	if err := tx.QueryRowContext(ctx, `SELECT `+domain.HostedPaymentUnsettledSQL("$1::text"), id).Scan(&live); err != nil {
		return false, fmt.Errorf("read the invoice's payment page: %w", err)
	}
	return live, nil
}

// PaymentPagesLive reports which of the invoices have a hosted payment page
// that may still take the customer's money, or a hosted payment not yet
// recorded: the same domain.HostedCheckoutLiveSQL rule the charge claims
// refuse on, so the banner and the refusal cannot disagree. One read for a
// whole list page (issue #1142); invoices without a live page are absent.
func (s *PostgresStore) PaymentPagesLive(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(invoiceIDs))
	if len(invoiceIDs) == 0 {
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `SELECT q.id FROM unnest($1::text[]) AS q(id) WHERE `+
		domain.HostedCheckoutLiveSQL("q.id"), invoiceIDs)
	if err != nil {
		return nil, fmt.Errorf("payment pages live: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
