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

// noLiveHostedPageSQL keeps a charge off an invoice that the customer may be
// paying on the hosted page (domain.HostedCheckoutLiveSQL).
var noLiveHostedPageSQL = domain.NoLiveHostedPageSQL("invoices")

// openForPaymentSQL is domain.Invoice.OpenForPayment in SQL.
var openForPaymentSQL = domain.OpenForPaymentSQL("invoices")

// lockInvoiceForChargeClaim locks the invoice before a claim's UPDATE. The
// lock must be a statement of its own, or the UPDATE could miss a payment page
// that is just being made. The page's claim
// (payment.CheckoutSessionStore.ClaimOpenAudited) locks the invoice FOR SHARE
// while it adds the page. An UPDATE alone would wait for that lock and then go
// on with what it read before. After this lock, it reads the new page too.
//
// found is false when there is no such invoice. holdSet says whether a hold is
// set, live or ended. It cannot change while the lock is held.
func lockInvoiceForChargeClaim(ctx context.Context, tx *sql.Tx, id string) (found, holdSet bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT auto_charge_claimed_until IS NOT NULL FROM invoices WHERE id = $1 FOR UPDATE`, id).Scan(&holdSet)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return err == nil, holdSet, err
}

// chargeHoldFree is true when no hold is live (domain.ChargeHoldFreeSQL).
var chargeHoldFree = domain.ChargeHoldFreeSQL("invoices")

// chargeHoldTTLSecs is domain.ChargeHoldTTL in seconds, for SQL.
var chargeHoldTTLSecs = domain.ChargeHoldTTL.Seconds()

// claimChargeHold takes the invoice's charge hold when where is true of the
// invoice. args fill its placeholders from $3. It returns the hold, or an
// empty one when it was refused.
//
// When it takes a hold that has ended, it also moves charge_attempt_seq
// (domain/charge_hold.go). So read the invoice again after a claim, and build
// the idempotency key from that.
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
		// Nothing else shows that an ended hold was taken.
		slog.InfoContext(ctx, "charge claim took an ended hold: the earlier attempt confirmed nothing, and the charge counter moved",
			"invoice_id", id)
	}
	return domain.ChargeHold{Until: until}, nil
}

// chargeClaimSQL is the UPDATE of a claim on an invoice without a hold. Add no
// condition to it. ChargeClaimStateOf reads autoCollectClaim, and would not
// see it (TestChargeClaimSQL_WhereIsThePredicateAlone).
func chargeClaimSQL(where string) string {
	return `
		UPDATE invoices
		SET auto_charge_claimed_until = now() + make_interval(secs => $2)
		WHERE id = $1 AND (` + where + `)
		RETURNING auto_charge_claimed_until`
}

// chargeClaimEndedHoldSQL is the UPDATE of a claim on an invoice with a hold,
// which where allows only when the hold has ended. It also moves
// charge_attempt_seq. Keep the "+ 1" written out here, because
// TestChargeAttemptSeqBumpedByEveryPIStamp looks for it.
func chargeClaimEndedHoldSQL(where string) string {
	return `
		UPDATE invoices
		SET auto_charge_claimed_until = now() + make_interval(secs => $2),
		    charge_attempt_seq = charge_attempt_seq + 1
		WHERE id = $1 AND (` + where + `)
		RETURNING auto_charge_claimed_until`
}

// chargeClaimWhere is the condition of a claim other than ClaimAutoCollect:
// eligibility, no live hold and no live payment page.
func chargeClaimWhere(eligibility string) string {
	return eligibility + `
		  AND ` + chargeHoldFree + `
		  AND ` + noLiveHostedPageSQL
}

// ClaimAutoCollect takes the charge hold for the automatic charge and for the
// collection after a finalize. The hold lasts 5 minutes, and while it is live
// nothing else collects the invoice.
//
// It checks again that the invoice can be collected (autoCollectClaim),
// because it may have been paid, or have failed, since it was listed.
//
// Two rules for the write:
//
//   - Do not change updated_at. The notice, the reconciler and the past-due
//     view go by it, and every claimed invoice would look new.
//   - Use the database's now() to set the hold and to compare it, so that one
//     clock decides.
//
// Take the hold for one invoice at a time, not for the whole list, because
// working through a list can take longer than a hold lasts.
func (s *PostgresStore) ClaimAutoCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	return s.claimChargeHold(ctx, tenantID, id, autoCollectClaim.where())
}

// claimCondition is one condition of a claim, and the answer of
// ChargeClaimStateOf when it is the first that is not true.
type claimCondition struct {
	sql     string
	ifFalse domain.ChargeClaimState
}

type claimConditions []claimCondition

// autoCollectClaim is the whole condition of ClaimAutoCollect.
// ChargeClaimStateOf reads the same list, so the claim and the answer agree.
// The order decides the answer when several are not true.
var autoCollectClaim = claimConditions{
	{`status = 'finalized'`, domain.ChargeNothingToCharge},
	// A charge whose result is not known yet blocks another.
	{domain.PaymentNotInFlightSQL("invoices"), domain.ChargeHeldByAttempt},
	{`payment_status = 'pending'`, domain.ChargeNothingToCharge},
	{`auto_charge_pending = TRUE`, domain.ChargeNothingToCharge},
	{chargeHoldFree, domain.ChargeHeldByAttempt},
	{noLiveHostedPageSQL, domain.ChargePayingOnHostedPage},
}

// where joins the conditions with AND.
func (cs claimConditions) where() string {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = "(" + c.sql + ")"
	}
	return strings.Join(parts, "\n\t\t  AND ")
}

// state is SQL that returns the answer of the first condition that is false or
// NULL, or claimable when there is none.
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
// and if not, why. It takes no lock, so use it only to report and never to
// decide. An invoice that is not found has nothing to charge.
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

// ReleaseChargeHold releases hold, if the invoice still has it. A charge that
// stalled past the end of its hold must not clear the hold of the next one.
//
// Call it only when no money can have been taken, for example because there is
// no card, credit could not be applied, or Stripe refused the key before a
// payment was confirmed. It does not change updated_at (ClaimAutoCollect).
//
// It goes on when ctx has ended, because the invoice would otherwise refuse
// every charge, void and offline payment until the hold ends.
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

// EndUnstampedAttempt ends a charge that put no PaymentIntent on the invoice,
// and so confirmed nothing (ADR-137). Creating the payment had an unclear
// result, or StampPendingConfirm wrote nothing. It clears the hold and moves
// the charge counter (domain/charge_hold.go).
//
// It writes only when both are true, so that it never ends another charge:
//
//   - the hold is still the caller's;
//   - charge_attempt_seq is the one in the caller's idempotency key. Otherwise
//     another writer has moved it already.
//
// When it writes nothing, the hold ends by itself, at most 5 minutes after its
// claim, and the next claim moves the counter. It goes on when ctx has ended,
// as ReleaseChargeHold does.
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

// ChargeHoldStateTx implements Store. Every claim locks the row first, so the
// answer stays true until tx commits. It uses the database's clock, by which
// the hold was set.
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

// ChargeHoldState implements Store.
func (s *PostgresStore) ChargeHoldState(ctx context.Context, tenantID, id string) (domain.ChargeHoldState, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.ChargeHoldNone, err
	}
	defer postgres.Rollback(tx)
	return s.ChargeHoldStateTx(ctx, tx, id)
}

// ChargesHeld implements Store.
func (s *PostgresStore) ChargesHeld(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]bool, error) {
	held, err := s.invoicesMatching(ctx, tenantID, invoiceIDs, domain.ChargeHoldLiveSQL("invoices"))
	if err != nil {
		return nil, fmt.Errorf("charges held: %w", err)
	}
	return held, nil
}

// ConfirmChargeHold is the check right before a charge calls Stripe (ADR-127).
// On false the charge must not run. It returns true only when all of these are
// true (domain/charge_hold.go):
//
//   - The hold is still the caller's. Otherwise another charge is running.
//   - The hold has at least domain.ChargeSendMargin left. Otherwise a request
//     could start after it has ended.
//   - charge_attempt_seq is the one in the idempotency key. Otherwise the
//     invoice changed after the charge read it.
//
// The status and the payment status are not checked, for the reason at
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

// ClaimManualCollect implements Store. It uses the automatic charge's hold,
// because Stripe cannot be relied on to stop a second charge: the two have the
// same idempotency key only when they read the same counter and card.
//
// It takes an invoice that is open for payment
// (domain.Invoice.OpenForPayment). It refuses:
//
//   - an invoice whose payment result is unknown, because the customer may
//     have paid;
//   - a written-off invoice, which only a recorded payment settles (ADR-113);
//   - a top-up past its pay window at ctx's time (domain.TopupPayableSQL).
func (s *PostgresStore) ClaimManualCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	return s.claimChargeHold(ctx, tenantID, id, chargeClaimWhere(`payment_status IN ('pending', 'failed')
		  AND `+openForPaymentSQL+`
		  AND `+domain.TopupPayableSQL("invoices", "$3")+`
		  AND amount_due_cents > 0`), clock.Now(ctx))
}

// ListAutoChargePending returns one page of the invoices queued for the
// automatic charge, the oldest first, after the cursor after. The engine must
// read every page. Some invoices stay queued until there is credit or a card,
// and would hide the newer ones if only the first page were read.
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

	// This reads across tenants, so filter by ctx's mode here.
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

// HostedPaymentUnsettledTx implements Store. Call it after the row is locked,
// so that it sees a page that was added while this transaction waited for the
// lock.
func (s *PostgresStore) HostedPaymentUnsettledTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var live bool
	if err := tx.QueryRowContext(ctx, `SELECT `+domain.HostedPaymentUnsettledSQL("$1::text"), id).Scan(&live); err != nil {
		return false, fmt.Errorf("read the invoice's payment page: %w", err)
	}
	return live, nil
}

// PaymentPagesLive implements PaymentPageReader.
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
