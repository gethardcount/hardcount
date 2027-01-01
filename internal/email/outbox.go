package email

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/activity"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

// OutboxRow is a single queued outbound-email intent, produced one of two
// ways. The money emails that follow a state change (payment receipt and
// payment failed on settlement) are written
// IN the business transaction via Enqueue(ctx, tx), through OutboxSender's
// *Tx methods (ADR-040 amendment 2026-08-30), so the email row commits only
// with the state change (the caller wraps the insert in a savepoint, so an
// email failure never vetoes the state). Every other email is written
// POST-COMMIT via EnqueueStandalone, its own transaction after the business
// one. Drained by the dispatcher.
type OutboxRow struct {
	ID            string
	TenantID      string
	Livemode      bool
	EmailType     string
	Payload       map[string]any
	Status        string
	Attempts      int
	NextAttemptAt time.Time
	LastError     string
	CreatedAt     time.Time
	DispatchedAt  *time.Time
}

// outbox row statuses.
const (
	OutboxPending    = "pending"
	OutboxDispatched = "dispatched"
	OutboxFailed     = "failed"
)

// MaxOutboxAttempts is the DLQ threshold. After this many failed attempts a
// row becomes terminal ('failed') and is no longer retried automatically.
// Same shape as webhook_outbox — backoff ramp (see outboxBackoff) totals
// about 52h across 15 attempts, which covers most transient SMTP provider outages.
const MaxOutboxAttempts = 15

// Lease arithmetic (P5 panel — lease_arithmetic). The invariant chain the
// dispatcher must satisfy is
//
//	BatchSize × PerRowBudget ≤ BatchTimeout < ClaimLease(BatchSize)
//
// with the marks each on a run.Record of its own.
// PerRowBudget is the worst-case cost of one row end-to-end: branding 5s +
// dial 10s + SMTP exchange 30s = 45s, rounded to 60s and
// ENFORCED by a per-row ctx — the budget is a guarantee, not an estimate.
// A row claimed but not attempted (budget exhausted) simply waits out its
// lease and is re-claimed; a row attempted but whose mark is lost is
// re-sent after the lease (at-least-once; the duplicate is one invoice
// email, bounded to one per crash).
const (
	PerRowBudget = 60 * time.Second
	// minRowStartBudget is the floor of remaining batch-ctx time below
	// which no new row is started (see the gate in ProcessBatch).
	minRowStartBudget = 10 * time.Second
	// claimLeaseMargin absorbs claim-tx latency + clock skew between the
	// claimer and a competing replica.
	claimLeaseMargin = 60 * time.Second
)

// ClaimLease is how far a claim pushes next_attempt_at into the future —
// the crash-recovery bound AND the double-send guard for a live-but-slow
// worker. Derived, never hand-tuned.
func ClaimLease(batchSize int) time.Duration {
	return time.Duration(batchSize)*PerRowBudget + claimLeaseMargin
}

// IsPermanentSendError classifies handler failures that retrying in this
// process cannot fix: riding the ~52h backoff ramp on these wastes 15
// cycles before an operator sees 'failed'. ProcessBatch DLQs these
// immediately.
func IsPermanentSendError(err error) bool {
	// Classification statement, not a second guard: an email_type this
	// binary does not know is RETRYABLE (rolling-deploy skew — a newer
	// replica will claim it), so it is decided here, before the
	// SMTP-bounce classifier below gets a say.
	if errors.Is(err, ErrUnknownEmailType) {
		return false
	}
	// A missing SMTP_HOST is permanent too: the sender reads it only at
	// start-up, so every retry in this process fails the same way. The mark
	// holds for every replica, so each one needs SMTP_HOST; after a restart
	// that adds it, the runbook's Fix step 4 sends these emails again.
	if errors.Is(err, ErrInvalidRecipient) || errors.Is(err, ErrPayloadDecode) || errors.Is(err, ErrSMTPNotConfigured) {
		return true
	}
	return isPermanentSMTPBounce(err)
}

// ErrPayloadDecode marks a row whose payload cannot be decoded — it will
// fail identically on every attempt.
var ErrPayloadDecode = errors.New("email outbox: payload decode failed")

// ErrUnknownEmailType marks a row whose email_type has no dispatcher case
// in THIS binary — not necessarily in the fleet. During a rolling deploy an
// old replica can claim a row a newer producer enqueued (email_outbox.
// email_type deliberately has no CHECK constraint, so a new type needs no
// migration). The row is retryable: it rides the ordinary backoff so a
// replica that knows the type delivers it, and the attempt cap still lands
// a type NO binary knows in the DLQ. Before 2026-08-30 this was
// ErrPayloadDecode — permanent — and the row was dead on first claim
// (ha-readiness hazard 2).
var ErrUnknownEmailType = errors.New("email outbox: unknown email_type")

// ErrEmailObsolete marks a row that its invoice's state made obsolete while
// the row sat queued (obsoleteStates). ProcessBatch marks it 'skipped'
// — deliberately not sent; nothing failed, nothing was delivered.
var ErrEmailObsolete = errors.New("email outbox: obsolete — invoice settled before delivery")

// Why a queued email was skipped: the final state its invoice reached while
// the row waited. ProcessBatch stores it in email_outbox.skip_reason, whose
// CHECK lists exactly these values (migration 00187), and the activity line
// names it ("The invoice was already paid").
const (
	SkipReasonPaid          = "paid"
	SkipReasonVoided        = "voided"
	SkipReasonUncollectible = "uncollectible"
	// SkipReasonGone: no invoice row has the email's invoice number.
	SkipReasonGone = "gone"
)

// SkipReasons lists every skip reason. Tests keep the CHECK constraint and the
// activity words in step with it.
func SkipReasons() []string {
	return []string{SkipReasonPaid, SkipReasonVoided, SkipReasonUncollectible, SkipReasonGone}
}

// ObsoleteError is ErrEmailObsolete with the state that made the email
// obsolete. errors.Is(err, ErrEmailObsolete) holds for it.
type ObsoleteError struct {
	InvoiceNumber string
	// State is the invoice's final state, as InvoiceSettledChecker reports
	// it: one of the SkipReason constants.
	State string
}

func (e *ObsoleteError) Error() string {
	return fmt.Sprintf("%v: invoice %s reached %s before delivery", ErrEmailObsolete, e.InvoiceNumber, e.State)
}

func (e *ObsoleteError) Unwrap() error { return ErrEmailObsolete }

// skipReasonOf is the skip_reason a skip mark stores: the state an
// ObsoleteError names, or NULL. A state outside the CHECK's list is stored
// as NULL rather than written: the CHECK would refuse the whole skip mark,
// and a row whose skip mark always fails is re-claimed after every lease
// and never ends, neither sent nor skipped.
func skipReasonOf(err error) any {
	var oe *ObsoleteError
	if !errors.As(err, &oe) {
		return nil
	}
	for _, r := range SkipReasons() {
		if oe.State == r {
			return r
		}
	}
	slog.Warn("email outbox: obsolete row names a state with no skip reason; recording none",
		"state", oe.State, "invoice_number", oe.InvoiceNumber)
	return nil
}

// outboxBackoff returns the delay before the next attempt given the current
// attempt count (1 = after the first failure). Ramp: 1s, 5s, 30s, 2m, 5m,
// 15m, 30m, 1h, 2h, 4h, 8h, 12h, 12h, 12h, 12h. 15 tries use the first 14
// waits, about 52h; the row is given up on after the 15th, so the last entry
// is never waited.
func outboxBackoff(attempt int) time.Duration {
	ramp := []time.Duration{
		1 * time.Second,
		5 * time.Second,
		30 * time.Second,
		2 * time.Minute,
		5 * time.Minute,
		15 * time.Minute,
		30 * time.Minute,
		1 * time.Hour,
		2 * time.Hour,
		4 * time.Hour,
		8 * time.Hour,
		12 * time.Hour,
		12 * time.Hour,
		12 * time.Hour,
		12 * time.Hour,
	}
	idx := max(attempt-1, 0)
	if idx >= len(ramp) {
		idx = len(ramp) - 1
	}
	return ramp[idx]
}

// OutboxStore persists email-emission intents.
type OutboxStore struct {
	db *postgres.DB
}

func NewOutboxStore(db *postgres.DB) *OutboxStore {
	return &OutboxStore{db: db}
}

// Enqueue inserts a pending outbox row inside the caller's tx. Use this from
// a business-op store method so the email is persisted atomically with the
// state change — if the tx rolls back, no email is sent; if it commits, the
// dispatcher will eventually deliver.
// Production callers: OutboxSender.enqueueTx, which the settlement paths
// (receipt, payment failed) call on their own transaction per ADR-040's
// 2026-08-30 amendment, and
// EnqueueStandalone for every other email. The rollback/commit semantics are
// pinned by outbox_integration_test.go.
func (s *OutboxStore) Enqueue(ctx context.Context, tx *sql.Tx, tenantID, emailType string, payload map[string]any) (string, error) {
	if tenantID == "" {
		return "", fmt.Errorf("email outbox: tenant_id required")
	}
	if emailType == "" {
		return "", fmt.Errorf("email outbox: email_type required")
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("email outbox: marshal payload: %w", err)
	}

	id := postgres.NewID("hc_emob")
	// effective_at is the instant of the send's action, read from ctx now
	// because it is not known later. created_at stays SQL now(): the queue's
	// own order and the "Recorded" time (ADR-104).
	effectiveAt := clock.Now(ctx).UTC()
	// Who caused this email (ADR-128 §4), resolved exactly as the audit log
	// resolves it: whoever's request led to the write. That is the operator
	// or API key behind a resend, the customer on a public page, and also
	// the operator or API key whose finalize led to a charge that sends a
	// receipt or a failure email. Only work no request started (the cycle
	// scheduler, a webhook, the reconciler) records the system.
	// Stamped here: this is the one insert, and the only moment the request
	// identity is in hand.
	actorType, actorID := audit.ResolveActor(ctx)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO email_outbox (id, tenant_id, email_type, payload, status, attempts, next_attempt_at,
			effective_at, actor_type, actor_id)
		VALUES ($1, $2, $3, $4, 'pending', 0, now(), $5, $6, $7)
	`, id, tenantID, emailType, payloadJSON, effectiveAt, actorType, actorID)
	if err != nil {
		return "", fmt.Errorf("email outbox: insert: %w", err)
	}
	return id, nil
}

// EnqueueStandalone opens its own tenant-scoped tx to insert the outbox row.
// Used by the OutboxSender adapter since the existing email interfaces don't
// carry a *sql.Tx. Durable (commits before return) but not atomic with the
// preceding business op — if the business tx committed and this insert
// fails, the caller just sees the error and logs it, same as the pre-outbox
// behaviour. Prefer Enqueue in new code that has a tx in scope.
func (s *OutboxStore) EnqueueStandalone(ctx context.Context, tenantID, emailType string, payload map[string]any) (string, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return "", fmt.Errorf("email outbox: begin tx: %w", err)
	}
	defer postgres.Rollback(tx)

	id, err := s.Enqueue(ctx, tx, tenantID, emailType, payload)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("email outbox: commit: %w", err)
	}
	return id, nil
}

// OutboxHandler is called once per claimed row by ProcessBatch. Returning nil
// means the email was dispatched successfully; returning an error schedules a
// retry (or DLQ once MaxOutboxAttempts is reached; permanent errors per
// IsPermanentSendError DLQ immediately).
type OutboxHandler func(ctx context.Context, row OutboxRow) error

// ProcessBatch drains up to `limit` due rows in the CLAIM-LEASE shape (P5):
//
//  1. CLAIM (one short tx): atomically bump attempts and push
//     next_attempt_at to now()+ClaimLease — the claim IS the attempt
//     counter (single increment site; a claim-then-crash row still
//     advances toward DLQ instead of cycling forever) and the lease is
//     both the crash-recovery bound and the double-send guard against a
//     live-but-slow sibling. FOR UPDATE SKIP LOCKED keeps concurrent
//     claimers disjoint; locks release at commit, NOT for the batch
//     duration — the old whole-batch tx held locks across every SMTP
//     round-trip, and its single commit LOST every mark when a later row
//     stalled past the tick deadline: delivered invoices re-sent.
//  2. SEND (per row): each row runs under its own PerRowBudget ctx; the
//     loop stops starting new rows when the batch ctx has less than one
//     budget remaining (unattempted rows just wait out their lease). A
//     panicking row is recovered per-row so it cannot strand the rest of
//     the batch, and its panic counts as one retryable failed attempt.
//  3. MARK (per row, short tx on a ctx DETACHED from the batch deadline):
//     work already performed must always be recorded — a mark that dies
//     with the tick deadline is exactly the delivered-email-re-sent bug
//     this rewrite closes. Each mark names the rows it may change (see
//     attemptRow): a retry or give-up only a row still pending under this
//     claim, a skip any pending row, and a send any row not yet marked
//     sent.
//
// Returns the number of rows attempted.
func (s *OutboxStore) ProcessBatch(ctx context.Context, limit int, handler OutboxHandler) (int, error) {
	if limit <= 0 {
		limit = 5
	}
	if handler == nil {
		return 0, fmt.Errorf("email outbox: handler required")
	}

	batch, err := s.claimBatch(ctx, limit)
	if err != nil {
		return 0, err
	}
	if len(batch) == 0 {
		return 0, nil
	}

	attempted := 0
	for _, row := range batch {
		// Stop when the tick is told to stop (a shutdown, a pause, a lost
		// lease). Each remaining row's send would fail at once on the ended
		// ctx, and a row on its last try would be marked failed without
		// being sent. A row left here stays pending and is claimed again
		// when its lease ends; the claim has already counted this try.
		if ctx.Err() != nil {
			break
		}
		// Budget gate: don't start a row into a nearly-dead batch ctx —
		// a send cancelled mid-DATA can be a delivered-but-errored
		// duplicate. Marks are DETACHED, so no outcome is ever lost;
		// this floor only shrinks the duplicate window. The floor is
		// deliberately below PerRowBudget: the dispatcher's sizing
		// (BatchSize×PerRowBudget ≤ BatchTimeout) means it never trips
		// this except after pathologically slow rows, while callers
		// with shorter ctxs (tests, ad-hoc drains) still make progress.
		// Unattempted remainder stays leased (attempts already bumped
		// at claim; one skipped cycle costs one backoff slot).
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < minRowStartBudget {
			slog.WarnContext(ctx, "email outbox: batch budget exhausted — leaving remaining rows leased",
				"remaining", len(batch)-attempted)
			break
		}
		attempted++
		s.attemptRow(ctx, row, handler)
	}
	return attempted, nil
}

// claimBatch is phase 1: one short tx that selects due rows with
// FOR UPDATE SKIP LOCKED and, in the same statement, bumps attempts and
// leases them via next_attempt_at.
//
// The SELECT is in a WITH so that Postgres runs it once. As a subquery of the
// UPDATE, it may run again for each row of the table. Each run skips the rows
// this statement has already updated and takes up to limit others, so one
// claim could take the whole queue. MATERIALIZED says so in the SQL: Postgres
// never folds a WITH that has FOR UPDATE into the main query.
func (s *OutboxStore) claimBatch(ctx context.Context, limit int) ([]OutboxRow, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, fmt.Errorf("email outbox: begin claim tx: %w", err)
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		WITH due AS MATERIALIZED (
			SELECT id FROM email_outbox
			WHERE status = 'pending' AND next_attempt_at <= now()
			ORDER BY next_attempt_at
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE email_outbox
		SET attempts = attempts + 1,
		    next_attempt_at = now() + make_interval(secs => $1)
		WHERE id IN (SELECT id FROM due)
		RETURNING id, tenant_id, livemode, email_type, payload, status, attempts,
		          next_attempt_at, COALESCE(last_error,''), created_at, dispatched_at
	`, int(ClaimLease(limit).Seconds()), limit)
	if err != nil {
		return nil, fmt.Errorf("email outbox: claim: %w", err)
	}

	var batch []OutboxRow
	for rows.Next() {
		var r OutboxRow
		var payloadJSON []byte
		if err := rows.Scan(&r.ID, &r.TenantID, &r.Livemode, &r.EmailType, &payloadJSON,
			&r.Status, &r.Attempts, &r.NextAttemptAt, &r.LastError,
			&r.CreatedAt, &r.DispatchedAt); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("email outbox: scan: %w", err)
		}
		if len(payloadJSON) > 0 {
			_ = json.Unmarshal(payloadJSON, &r.Payload)
		}
		batch = append(batch, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("email outbox: rows err: %w", err)
	}
	_ = rows.Close()

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("email outbox: commit claim: %w", err)
	}
	return batch, nil
}

// attemptRow is phases 2+3 for one row: budget-bounded handler call
// (panic-recovered) followed by a detached-ctx CAS mark.
//
// Another claim may have taken the row by the time this one marks it: this
// claim's lease ran out while its handler was still at work. Each mark
// therefore names the rows it may change:
//   - Retry and give-up: a pending row whose attempts still equals
//     row.Attempts. Only a claim adds to attempts, so a later claim carries
//     a higher value. Without that check, a late retry mark would end the
//     new claim's lease early, and a late give-up would mark failed an
//     email the new claim sends.
//   - Sent: any row not yet marked sent, whichever claim sent it, and over
//     another claim's failed or skipped. The email reached the relay. Left
//     failed, the row would be sent again by an operator's requeue, and
//     left pending, by the next claim.
//   - Skipped: any pending row. A skip does not go stale, because the
//     invoice states it reads only move toward settled, so a later claim
//     would skip too. If a later claim did send, its sent mark replaces
//     the skip.
//
// See ADR-072, amendment 2026-11-10.
func (s *OutboxStore) attemptRow(ctx context.Context, row OutboxRow, handler OutboxHandler) {
	rowCtx, cancel := context.WithTimeout(ctx, PerRowBudget)
	hErr := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				// A panic is one failed attempt on the retry ramp, like any
				// other error. It is not permanent: a panic can come from a
				// bug that a deploy fixes before the ramp ends. A payload
				// that cannot be decoded is refused by the handler itself,
				// with ErrPayloadDecode. The stack exists only here, so it
				// is logged here, and the error carries the panic value.
				slog.ErrorContext(ctx, "email outbox: handler panicked; counting a failed attempt",
					"outbox_id", row.ID,
					"tenant_id", row.TenantID,
					"email_type", row.EmailType,
					"attempts", row.Attempts,
					"panic", r,
					"stack", string(debug.Stack()),
				)
				err = fmt.Errorf("email outbox: handler panic: %v", r)
			}
		}()
		return handler(rowCtx, row)
	}()
	cancel()

	// Marks run detached from the batch deadline: the work already
	// happened; failing to record it re-sends a delivered email.
	markCtx, markCancel := run.Record(ctx)
	defer markCancel()

	// The two marks that end a row's sending life (dispatched, skipped)
	// also drop the link tokens and PDF from the payload, in the same
	// UPDATE so no committed terminal row still holds them. A failed row
	// keeps its payload: an operator can still re-send it.
	if hErr == nil {
		// Every status but dispatched, not a list of the statuses the row
		// may come from: a send that happened is recorded over any other
		// state, one added later included. skip_reason is cleared because
		// only a skipped row has one.
		s.markCAS(markCtx, row.ID, `
			UPDATE email_outbox
			SET status = 'dispatched', dispatched_at = now(), last_error = NULL,
			    skip_reason = NULL,
			    payload = `+scrubbedPayloadSQL+`
			WHERE id = $1 AND status <> 'dispatched'
		`)
		return
	}

	// Every mark below saves the error in last_error, cut to 500 bytes.
	errMsg := errs.Clip(hErr.Error(), 500)

	// Obsolete beats every other classification: the email must not be
	// sent, retried, or DLQ'd — the world moved on while it waited.
	if errors.Is(hErr, ErrEmailObsolete) {
		s.markCAS(markCtx, row.ID, `
			UPDATE email_outbox
			SET status = 'skipped', last_error = `+"$2"+`, skip_reason = `+"$3"+`,
			    payload = `+scrubbedPayloadSQL+`
			WHERE id = $1 AND status = 'pending'
		`, errMsg, skipReasonOf(hErr))
		slog.InfoContext(ctx, "email outbox: row skipped as obsolete",
			"outbox_id", row.ID,
			"tenant_id", row.TenantID,
			"email_type", row.EmailType,
		)
		return
	}

	// row.Attempts is the CLAIM-persisted count (the single increment
	// site) — DLQ once the budget is spent, or immediately for errors
	// that can never succeed.
	permanent := IsPermanentSendError(hErr)
	if row.Attempts >= MaxOutboxAttempts || permanent {
		// Counted and logged only when this mark moved the row: a mark
		// that matched nothing moved nothing (markCAS logs the drop).
		if !s.markCAS(markCtx, row.ID, `
			UPDATE email_outbox
			SET status = 'failed', last_error = `+"$2"+`
			WHERE id = $1 AND status = 'pending' AND attempts = `+"$3"+`
		`, errMsg, row.Attempts) {
			return
		}
		cause := deadLetterMaxAttempts
		if permanent {
			cause = deadLetterPermanent
		}
		recordOutboxDeadLettered(cause, row.Livemode)
		slog.ErrorContext(ctx, "email outbox: row moved to DLQ",
			"outbox_id", row.ID,
			"tenant_id", row.TenantID,
			"email_type", row.EmailType,
			"attempts", row.Attempts,
			"permanent", permanent,
			"error", errMsg,
		)
		return
	}

	nextAt := time.Now().UTC().Add(outboxBackoff(row.Attempts))
	s.markCAS(markCtx, row.ID, `
		UPDATE email_outbox
		SET next_attempt_at = $2, last_error = $3
		WHERE id = $1 AND status = 'pending' AND attempts = $4
	`, nextAt, errMsg, row.Attempts)
}

// markCAS executes a per-row mark in its own short tx and reports whether
// it applied (one row moved, committed). The query's WHERE says which rows
// the mark may change (see attemptRow). A mark that matches zero rows is
// dropped and logged: the row changed after this claim took it, because
// another worker resolved it or claimed it again.
func (s *OutboxStore) markCAS(ctx context.Context, rowID, query string, args ...any) bool {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		slog.ErrorContext(ctx, "email outbox: begin mark tx", "outbox_id", rowID, "error", err)
		return false
	}
	defer postgres.Rollback(tx)
	res, err := tx.ExecContext(ctx, query, append([]any{rowID}, args...)...)
	if err != nil {
		slog.ErrorContext(ctx, "email outbox: mark failed", "outbox_id", rowID, "error", err)
		return false
	}
	n, raErr := res.RowsAffected()
	if raErr != nil {
		slog.ErrorContext(ctx, "email outbox: mark rows-affected", "outbox_id", rowID, "error", raErr)
		return false
	}
	if n == 0 {
		slog.WarnContext(ctx, "email outbox: mark dropped: the row changed since this claim", "outbox_id", rowID)
		return false
	}
	if err := tx.Commit(); err != nil {
		slog.ErrorContext(ctx, "email outbox: commit mark", "outbox_id", rowID, "error", err)
		return false
	}
	return true
}

// PendingCount returns the current number of rows awaiting dispatch. Intended
// for metrics — not on the hot path.
func (s *OutboxStore) PendingCount(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)

	var n int64
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM email_outbox WHERE status = 'pending'`,
	).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// ListByInvoice returns all email_outbox rows whose payload names the
// invoice: by its number, or by its id for a top-up's offer, which is sent
// before the top-up has a number. invoiceNumber is empty for an unpaid
// top-up. Used by the invoice timeline to surface
// customer-notification events ("Customer notified — payment method
// required", receipts) alongside Stripe webhook events. Filters to
// invoice-relevant email types; password resets are excluded by their
// email_type since they aren't invoice-scoped. The dunning_* types are
// reminders sent before migration 00278, still listed as history.
func (s *OutboxStore) ListByInvoice(ctx context.Context, tenantID, invoiceID, invoiceNumber string) ([]domain.CustomerEmail, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT id, email_type, payload, status, COALESCE(last_error,''),
		       created_at, dispatched_at, effective_at, COALESCE(skip_reason,''),
		       '', ''
		FROM email_outbox
		WHERE email_type IN ('invoice', 'payment_receipt', 'payment_failed',
		                     'payment_setup_request', 'dunning_warning',
		                     'dunning_escalation', 'credit_note', 'topup_offer')
		  AND ((payload->>'invoice_number' = $1 AND $1 <> '') OR payload->>'invoice_id' = $2)
		ORDER BY created_at ASC
	`, invoiceNumber, invoiceID)
	if err != nil {
		return nil, err
	}
	return scanCustomerEmails(rows)
}

// ListByCustomer returns email_outbox rows associated with the given
// customer, last 30 days, newest first. Rows are matched by joining
// payload->>'invoice_number' to invoices.invoice_number (or a top-up
// offer's payload->>'invoice_id' to invoices.id) and filtering
// on invoices.customer_id — same email_type allowlist as ListByInvoice
// (excludes platform-internal mail like password_reset that isn't
// customer-scoped). Powers the "Sent emails" section on the customer
// detail page (Stripe shape — docs.stripe.com/invoicing/send-email).
// Each row also carries the ids of the invoice and credit note its payload
// names (RLS keeps the joins to the row's own tenant and mode), so the
// card's activity line can link them.
//
// 30-day window is a deliberate operator-UX choice matching Stripe's
// retention. Older audit history stays in the email_outbox table for
// log inspection but doesn't bloat the customer page.
func (s *OutboxStore) ListByCustomer(ctx context.Context, tenantID, customerID string) ([]domain.CustomerEmail, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT eo.id, eo.email_type, eo.payload, eo.status, COALESCE(eo.last_error,''),
		       eo.created_at, eo.dispatched_at, eo.effective_at, COALESCE(eo.skip_reason,''),
		       i.id, COALESCE(cn.id,'')
		FROM email_outbox eo
		JOIN invoices i
		  ON i.tenant_id = eo.tenant_id
		 AND (i.invoice_number = eo.payload->>'invoice_number' OR i.id = eo.payload->>'invoice_id')
		LEFT JOIN credit_notes cn
		  ON cn.tenant_id = eo.tenant_id
		 AND cn.livemode = eo.livemode
		 AND cn.credit_note_number = eo.payload->>'credit_note_number'
		WHERE eo.email_type IN ('invoice', 'payment_receipt', 'payment_failed',
		                        'payment_setup_request', 'dunning_warning',
		                        'dunning_escalation', 'credit_note', 'topup_offer')
		  AND i.customer_id = $1
		  AND eo.created_at >= now() - interval '30 days'
		ORDER BY eo.effective_at DESC, eo.id DESC
	`, customerID)
	if err != nil {
		return nil, err
	}
	return scanCustomerEmails(rows)
}

// scanCustomerEmails reads the rows of the two lists above, which select the
// same columns, and closes them.
func scanCustomerEmails(rows *sql.Rows) ([]domain.CustomerEmail, error) {
	defer func() { _ = rows.Close() }()
	var out []domain.CustomerEmail
	for rows.Next() {
		var e domain.CustomerEmail
		var payload []byte
		if err := rows.Scan(&e.ID, &e.EmailType, &payload, &e.Status, &e.LastError,
			&e.CreatedAt, &e.DispatchedAt, &e.EffectiveAt, &e.SkipReason,
			&e.InvoiceID, &e.CreditNoteID); err != nil {
			return nil, err
		}
		var fields map[string]any
		if err := json.Unmarshal(payload, &fields); err != nil {
			return nil, fmt.Errorf("decode payload for %s: %w", e.ID, err)
		}
		e.To, _ = fields["to"].(string)
		e.Trigger, _ = fields["trigger"].(string)
		e.InvoiceNumber, _ = fields["invoice_number"].(string)
		e.CreditNoteNumber, _ = fields["credit_note_number"].(string)
		e.SendFailure = sendFailure(e.Status, e.LastError)
		out = append(out, e)
	}
	return out, rows.Err()
}

// suppressedBefore00275 is the text of the error that refused a bounced or
// complained address until migration 00275 removed bounce tracking. Rows that
// failed with it before the upgrade keep their line.
const suppressedBefore00275 = "email: recipient suppressed (bounced or complained)"

// sendFailure names a failed row's stored error in one of the kinds an
// activity line can show (activity.SendFailure*), or returns "" when none
// fits. The stored text holds the message of the package error that caused
// the failure, so finding that message is an exact match.
func sendFailure(status, lastError string) string {
	if status != "failed" || lastError == "" {
		return ""
	}
	switch {
	case strings.Contains(lastError, ErrSMTPNotConfigured.Error()):
		return activity.SendFailureSMTPNotConfigured
	case strings.Contains(lastError, suppressedBefore00275):
		return activity.SendFailureRecipientSuppressed
	case strings.Contains(lastError, ErrInvalidRecipient.Error()):
		return activity.SendFailureInvalidRecipient
	}
	return ""
}

// FailedCount returns rows currently in the DLQ — used for alerting. Growth
// means SMTP persistently broken, a producer emitting malformed payloads, or
// bounced or invalid recipients — permanent failures land here immediately.
func (s *OutboxStore) FailedCount(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)

	var n int64
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM email_outbox WHERE status = 'failed'`,
	).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}
