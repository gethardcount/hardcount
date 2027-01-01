package payment

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// CheckoutClaim is one row of checkout_sessions: one hosted payment page of an
// invoice (ADR-068). The row is written before the Stripe session exists
// (StripeSessionID empty) and filled once Stripe answers. The create's Stripe
// idempotency key is the claim's id, so sending the create again, after a
// crash or from a second Pay press at the same moment, gets the same session.
//
// Status is one of five. "Blocks a charge" is domain.HostedCheckoutLiveSQL's
// answer: whether a card on file may be charged beside the page.
//
//	status           written by                               blocks a charge
//	open             ClaimOpenAudited: the customer pressed   yes: with no session, for
//	                 Pay. One per invoice.                    domain.UnfilledClaimBlock; with
//	                                                          one, as below
//	superseded       Supersede: the page went stale and the   yes, once a session is recorded:
//	                 customer pressed Pay again               it may still be payable
//	completed        MarkCompleted (the webhook) and          yes, until the payment is
//	                 MarkSessionCompleted (the hosted         recorded
//	                 sweep): the customer paid on the page
//	invoice_settled  invoice.PostgresStore, from open, when   no: nothing is left to charge
//	                 the invoice is paid or voided
//	expired          MarkExpired: the session is closed at    no: nothing can be paid on it
//	                 Stripe. ReleaseRefused: Stripe refused
//	                 to make one
//
// A recorded session stops blocking 24 hours after its expiry in any status.
type CheckoutClaim struct {
	ID              string
	TenantID        string
	InvoiceID       string
	Livemode        bool
	StripeSessionID string
	URL             string
	AmountCents     int64
	Currency        string
	Status          string
	ExpiresAt       *time.Time
	CreatedAt       time.Time
}

// ErrInvoiceNotPayable means the invoice was paid or voided after the caller
// read it. ClaimOpenAudited checks that again under a lock that waits for a
// payment being saved. So either the claim is refused here, or it commits
// first and the payment closes it. The API answers 409.
var ErrInvoiceNotPayable = errs.InvalidState("invoice is not in a payable state").WithCode("not_payable")

// ErrTopupExpired refuses a page for an unpaid top-up that is too old
// (domain.Invoice.TopupTooOld). Its message is for the customer.
var ErrTopupExpired = errs.InvalidState("this offer has expired, so it can't be paid").WithCode(domain.TopupTooOldCode)

// ErrChargeInFlight refuses a new payment page while a payment may already be
// on its way: a charge (the auto-charge sweep or Collect) is running, or the
// customer has just paid on an earlier page and that payment is not recorded
// yet.
var ErrChargeInFlight = errs.InvalidState("a payment for this invoice is already in progress").WithCode("payment_in_progress")

// CheckoutSessionStore keeps the claims in checkout_sessions. Its methods run
// as the tenant they are given, except those that say they read across
// tenants.
type CheckoutSessionStore struct {
	db *postgres.DB
}

func NewCheckoutSessionStore(db *postgres.DB) *CheckoutSessionStore {
	return &CheckoutSessionStore{db: db}
}

// ClaimOpenAudited creates the invoice's open claim, for the amount the
// invoice has due now. It returns true when this call created it, and false
// with the existing one when there is one already. A unique index allows one
// for each invoice, so of two Pay presses at once the second gets the first
// one's claim.
//
// It is refused while a charge holds the invoice: a claim here is a row of
// checkout_sessions, and not the charge hold on the invoice
// (domain/charge_hold.go).
//
// emit writes the audit row in the same transaction (ADR-090), and only when
// the claim is new. nil writes none.
func (s *CheckoutSessionStore) ClaimOpenAudited(ctx context.Context, tenantID, invoiceID, currency string, livemode bool, emit func(tx *sql.Tx, claim CheckoutClaim) error) (CheckoutClaim, bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return CheckoutClaim{}, false, err
	}
	defer postgres.Rollback(tx)

	// Check again that the invoice can be paid, under a share lock that waits
	// for a payment being recorded. Otherwise a session could be created just
	// after that payment expired the open ones, and nothing would close it.
	var openForPayment, topupPayable bool
	var paymentStatus string
	var amountDue int64
	var charging bool
	err = tx.QueryRowContext(ctx, `
		SELECT `+domain.OpenForPaymentSQL("invoices")+`, `+domain.TopupPayableSQL("invoices", "$2")+`,
		       payment_status, amount_due_cents, `+domain.ChargeHoldLiveSQL("invoices")+`
		FROM invoices WHERE id = $1 FOR SHARE
	`, invoiceID, clock.Now(ctx)).Scan(&openForPayment, &topupPayable, &paymentStatus, &amountDue, &charging)
	if err != nil {
		return CheckoutClaim{}, false, fmt.Errorf("payable re-check: %w", err)
	}
	// A finalized invoice, or an unpaid top-up, which the payment issues
	// (domain.Invoice.OpenForPayment).
	if !openForPayment || amountDue <= 0 {
		return CheckoutClaim{}, false, ErrInvoiceNotPayable
	}
	// A PaymentIntent may be live and charging, so letting the customer pay
	// through the hosted page could charge them twice.
	if domain.InvoicePaymentStatus(paymentStatus) == domain.PaymentUnknown {
		return CheckoutClaim{}, false, ErrChargeInFlight
	}
	// Refuse while a charge hold is live: a charge is on its way to Stripe,
	// and payment_status does not show it yet (domain/charge_hold.go).
	// Every charge claim locks this row FOR UPDATE first, so this read sees
	// its hold, or the claim sees the session inserted here. That write
	// (StampPendingConfirm) locks the row before it reads the clock, so once
	// this read saw the hold ended it can no longer apply, as long as the
	// database clock does not step back between the two reads.
	if charging {
		return CheckoutClaim{}, false, ErrChargeInFlight
	}
	// The customer already paid a session whose payment is not recorded yet:
	// a new page would let them pay twice. Settling the invoice ends this.
	var paidUnrecorded bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM checkout_sessions
			WHERE invoice_id = $1 AND status = 'completed'
			  AND `+domain.RecordedSessionWithinLapseSQL("")+`
		)
	`, invoiceID).Scan(&paidUnrecorded); err != nil {
		return CheckoutClaim{}, false, fmt.Errorf("completed session check: %w", err)
	}
	if paidUnrecorded {
		return CheckoutClaim{}, false, ErrChargeInFlight
	}
	// Refuse a top-up past its pay window, at the request's instant. It comes
	// after the in-flight checks: a payment started before the window closed
	// is answered as in progress, not as expired.
	if !topupPayable {
		return CheckoutClaim{}, false, ErrTopupExpired
	}
	claim := CheckoutClaim{
		ID:          postgres.NewID("hc_cks"),
		TenantID:    tenantID,
		InvoiceID:   invoiceID,
		Livemode:    livemode,
		AmountCents: amountDue,
		Currency:    currency,
		Status:      "open",
	}
	// Return created_at, because the session's expiry counts from it: sending
	// the create again must send the same values (mintForClaim).
	err = tx.QueryRowContext(ctx, `
		INSERT INTO checkout_sessions (id, tenant_id, invoice_id, livemode, amount_cents, currency, status)
		VALUES ($1, $2, $3, $4, $5, $6, 'open')
		RETURNING created_at
	`, claim.ID, tenantID, invoiceID, livemode, amountDue, currency).Scan(&claim.CreatedAt)
	if err != nil {
		if postgres.IsUniqueViolation(err) {
			// Another Pay press claimed first. The violation aborted this
			// transaction, so read that claim on a new one. If it has closed
			// since, try the whole claim again, up to three times.
			postgres.Rollback(tx)
			for attempt := 0; attempt < 3; attempt++ {
				existing, gErr := s.GetOpenForInvoice(ctx, tenantID, invoiceID)
				if gErr == nil {
					return existing, false, nil
				}
				if !errors.Is(gErr, errs.ErrNotFound) {
					return CheckoutClaim{}, false, fmt.Errorf("fetch winning claim after unique violation: %w", gErr)
				}
				// That claim has closed: claim again.
				c, w, rErr := s.ClaimOpenAudited(ctx, tenantID, invoiceID, currency, livemode, emit)
				if rErr == nil || !postgres.IsUniqueViolation(rErr) {
					return c, w, rErr
				}
			}
			return CheckoutClaim{}, false, fmt.Errorf("claim contention did not converge for invoice %s", invoiceID)
		}
		return CheckoutClaim{}, false, fmt.Errorf("insert claim: %w", err)
	}
	if emit != nil {
		if err := emit(tx, claim); err != nil {
			return CheckoutClaim{}, false, fmt.Errorf("audit emission: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return CheckoutClaim{}, false, err
	}
	return claim, true, nil
}

// GetOpenForInvoice returns the invoice's open claim, errs.ErrNotFound when
// none.
func (s *CheckoutSessionStore) GetOpenForInvoice(ctx context.Context, tenantID, invoiceID string) (CheckoutClaim, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return CheckoutClaim{}, err
	}
	defer postgres.Rollback(tx)
	return scanOpenClaim(ctx, tx, invoiceID)
}

func scanOpenClaim(ctx context.Context, tx *sql.Tx, invoiceID string) (CheckoutClaim, error) {
	var c CheckoutClaim
	var sessID, url sql.NullString
	var expiresAt sql.NullTime
	err := tx.QueryRowContext(ctx, `
		SELECT id, tenant_id, invoice_id, livemode, stripe_session_id, url, amount_cents, currency, status, expires_at, created_at
		FROM checkout_sessions WHERE invoice_id = $1 AND status = 'open'
	`, invoiceID).Scan(&c.ID, &c.TenantID, &c.InvoiceID, &c.Livemode, &sessID, &url,
		&c.AmountCents, &c.Currency, &c.Status, &expiresAt, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return CheckoutClaim{}, errs.ErrNotFound
	}
	if err != nil {
		return CheckoutClaim{}, err
	}
	c.StripeSessionID = sessID.String
	c.URL = url.String
	if expiresAt.Valid {
		t := expiresAt.Time
		c.ExpiresAt = &t
	}
	return c, nil
}

// FillSession saves the Stripe session on the claim, unless one is saved
// already. That one is then the same, because both creates sent the claim's
// idempotency key.
//
// It returns the claim's status after the write. A claim superseded meanwhile
// still saves its session, for the sweeps to find, but its URL must not be
// given out.
func (s *CheckoutSessionStore) FillSession(ctx context.Context, tenantID, claimID, stripeSessionID, url string, expiresAt time.Time) (string, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return "", err
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `
		UPDATE checkout_sessions
		SET stripe_session_id = $1, url = $2, expires_at = $3, updated_at = now()
		WHERE id = $4 AND stripe_session_id IS NULL
	`, stripeSessionID, url, expiresAt, claimID); err != nil {
		return "", err
	}
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM checkout_sessions WHERE id = $1`, claimID).Scan(&status); err != nil {
		return "", err
	}
	return status, tx.Commit()
}

// Supersede marks an open claim as superseded, and reports whether this call
// did it. The Pay button calls it for a claim that is too old to use, and then
// makes a new one.
func (s *CheckoutSessionStore) Supersede(ctx context.Context, tenantID, claimID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	res, err := tx.ExecContext(ctx, `
		UPDATE checkout_sessions SET status = 'superseded', updated_at = now()
		WHERE id = $1 AND status = 'open'
	`, claimID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n == 1, nil
}

// MarkCompleted records the checkout.session.completed webhook: the customer
// finished the page at Stripe. It finds the claim by the Stripe session id,
// across tenants (TxBypass), because the webhook's ctx names no tenant.
func (s *CheckoutSessionStore) MarkCompleted(ctx context.Context, stripeSessionID string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `
		UPDATE checkout_sessions SET status = 'completed', updated_at = now()
		WHERE stripe_session_id = $1 AND status IN ('open', 'superseded')
	`, stripeSessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// ListUnresolvedForInvoice returns every claim whose Stripe session may still
// be payable, for the caller to expire. That is more than the open one: a
// superseded or invoice_settled claim's session stays live at Stripe until an
// expire call succeeds.
func (s *CheckoutSessionStore) ListUnresolvedForInvoice(ctx context.Context, tenantID, invoiceID string) ([]CheckoutClaim, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT id, tenant_id, invoice_id, livemode, stripe_session_id, url, amount_cents, currency, status, expires_at, created_at
		FROM checkout_sessions
		WHERE invoice_id = $1
		  AND stripe_session_id IS NOT NULL
		  AND status IN ('open', 'superseded', 'invoice_settled')
		  AND (expires_at IS NULL OR expires_at > now())
	`, invoiceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []CheckoutClaim
	for rows.Next() {
		var c CheckoutClaim
		var sessID, url sql.NullString
		var expiresAt sql.NullTime
		if err := rows.Scan(&c.ID, &c.TenantID, &c.InvoiceID, &c.Livemode, &sessID, &url,
			&c.AmountCents, &c.Currency, &c.Status, &expiresAt, &c.CreatedAt); err != nil {
			return nil, err
		}
		c.StripeSessionID = sessID.String
		c.URL = url.String
		if expiresAt.Valid {
			t := expiresAt.Time
			c.ExpiresAt = &t
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MarkExpired records that the claim's session is closed at Stripe: Stripe
// expired it now, or answered that it already had.
func (s *CheckoutSessionStore) MarkExpired(ctx context.Context, tenantID, claimID string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `
		UPDATE checkout_sessions SET status = 'expired', updated_at = now() WHERE id = $1
	`, claimID); err != nil {
		return err
	}
	return tx.Commit()
}

// ReleaseRefused closes a claim whose Checkout Session create Stripe refused
// outright (payment.IsDefiniteRefusal): no session exists, so nothing can be
// paid on it. It becomes 'expired', which domain.HostedCheckoutLiveSQL does
// not count, so charges on the invoice are no longer held for it. Only an
// open claim with no session moves: one a concurrent create filled is a real
// page and stays.
func (s *CheckoutSessionStore) ReleaseRefused(ctx context.Context, tenantID, claimID string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `
		UPDATE checkout_sessions SET status = 'expired', updated_at = now()
		WHERE id = $1 AND status = 'open' AND stripe_session_id IS NULL
	`, claimID); err != nil {
		return err
	}
	return tx.Commit()
}

// ErrSessionCompleted says that an expire call found the session completed: the
// customer has paid it. The caller must not create another page, which could
// take a second payment; the webhook records this one.
var ErrSessionCompleted = errors.New("checkout session already completed")

// ExpireStripeSession expires a Checkout session at Stripe. When the call
// fails it reads the session: one that has already expired counts as success,
// and one the customer has paid returns ErrSessionCompleted. Any other failure
// returns the expire call's error, and the page may still take a payment.
func ExpireStripeSession(ctx context.Context, sc *stripe.Client, sessionID string) error {
	_, err := sc.V1CheckoutSessions.Expire(ctx, sessionID, &stripe.CheckoutSessionExpireParams{})
	if err == nil {
		return nil
	}
	// The session's status decides, not the error's text, which Stripe may
	// change.
	sess, readErr := sc.V1CheckoutSessions.Retrieve(ctx, sessionID, &stripe.CheckoutSessionRetrieveParams{})
	if readErr != nil {
		return err
	}
	switch sess.Status {
	case stripe.CheckoutSessionStatusComplete:
		return ErrSessionCompleted
	case stripe.CheckoutSessionStatusExpired:
		return nil
	}
	return err
}

// ListHostedToReconcile is the hosted sweep's input (reconciler_hosted.go):
//   - recorded sessions whose outcome Hardcount has not seen ('open',
//     'superseded', and 'invoice_settled', where the customer may have paid in
//     the same moment the invoice was settled another way); and
//   - 'completed' sessions whose invoice is still unpaid: the
//     checkout.session.completed webhook arrived but the payment's own did
//     not. They leave this list when the payment settles.
//
// Each row waits until it is checkedBefore old (created, filled or last
// looked at), so the ordinary webhook records a payment first and the sweep
// spends no call on it. Not until the session expires: a paid session is
// final at Stripe as soon as the customer pays, so waiting would only leave
// the invoice unpaid longer. An unpaid session reads 'open' and is touched to
// the back of the queue until it is paid or expires.
//
// Cross-tenant (TxBypass) for the ctx's mode, least recently looked at first
// so a session that keeps erroring cannot hold the head of the queue.
func (s *CheckoutSessionStore) ListHostedToReconcile(ctx context.Context, checkedBefore time.Time, limit int) ([]CheckoutClaim, error) {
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
	rows, err := tx.QueryContext(ctx, `
		SELECT cs.id, cs.tenant_id, cs.invoice_id, cs.livemode, cs.stripe_session_id, cs.url, cs.amount_cents,
		       cs.currency, cs.status, cs.expires_at, cs.created_at
		FROM checkout_sessions cs
		WHERE cs.stripe_session_id IS NOT NULL
		  AND cs.livemode = $2
		  AND cs.updated_at < $1
		  AND (
		    cs.status IN ('open', 'superseded', 'invoice_settled')
		    OR (cs.status = 'completed'
		      AND EXISTS (
		        SELECT 1 FROM invoices i
		        WHERE i.id = cs.invoice_id
		          AND `+domain.OpenForPaymentSQL("i")+`
		          AND i.payment_status <> 'succeeded'
		      ))
		  )
		ORDER BY cs.updated_at ASC
		LIMIT $3
	`, checkedBefore, livemode, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []CheckoutClaim
	for rows.Next() {
		var c CheckoutClaim
		var sessID, url sql.NullString
		var expiresAt sql.NullTime
		if err := rows.Scan(&c.ID, &c.TenantID, &c.InvoiceID, &c.Livemode, &sessID, &url,
			&c.AmountCents, &c.Currency, &c.Status, &expiresAt, &c.CreatedAt); err != nil {
			return nil, err
		}
		c.StripeSessionID = sessID.String
		c.URL = url.String
		if expiresAt.Valid {
			t := expiresAt.Time
			c.ExpiresAt = &t
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// TouchReconcile moves a session to the back of the sweep's queue, when its
// result is not known yet.
func (s *CheckoutSessionStore) TouchReconcile(ctx context.Context, tenantID, claimID string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx,
		`UPDATE checkout_sessions SET updated_at = now() WHERE id = $1`, claimID); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkSessionCompleted records that the customer paid on the page, as
// sweepHostedSessions found. It does so whatever the claim's status is, unlike
// MarkCompleted: the sweep also reads 'invoice_settled' claims, and would read
// one it did not change again on every run.
func (s *CheckoutSessionStore) MarkSessionCompleted(ctx context.Context, tenantID, claimID string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx,
		`UPDATE checkout_sessions SET status = 'completed', updated_at = now() WHERE id = $1`, claimID); err != nil {
		return err
	}
	return tx.Commit()
}
