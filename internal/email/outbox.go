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

// OutboxRow is one email that waits to be sent. A receipt and a payment-failed
// email are queued in the transaction of the payment (Enqueue). Every other
// email is queued in a transaction of its own, after the change it tells of
// (EnqueueStandalone).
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

// The statuses of an outbox row.
const (
	OutboxPending    = "pending"
	OutboxDispatched = "dispatched"
	OutboxFailed     = "failed"
)

// MaxOutboxAttempts is how often an email is tried. After that it is marked
// 'failed' and not tried again. The waits between the tries are about 52 hours
// (outboxBackoff), longer than most outages of a mail server.
const MaxOutboxAttempts = 15

// The time limits depend on each other:
//
//	BatchSize × PerRowBudget ≤ BatchTimeout < ClaimLease(BatchSize)
//
// With a lease that is too short, another claim could send an email that this
// one is still sending.
//
// PerRowBudget is the most one email may take: 5 s to read the branding, 10 s
// to connect and 30 s to send, rounded up. An email that was claimed but not
// tried is claimed again when its lease ends. So is one that was sent but
// could not be marked, and then the customer gets it twice.
const (
	PerRowBudget = 60 * time.Second
	// minRowStartBudget is how much of the batch's time must be left to start
	// another email.
	minRowStartBudget = 10 * time.Second
	// claimLeaseMargin allows for a slow claim and for clocks that differ.
	claimLeaseMargin = 60 * time.Second
)

// ClaimLease returns how long a claimed batch is kept from other claims. After
// a crash the emails wait that long. It follows from the batch size, so the
// two cannot get out of step.
func ClaimLease(batchSize int) time.Duration {
	return time.Duration(batchSize)*PerRowBudget + claimLeaseMargin
}

// IsPermanentSendError reports whether sending again cannot help. ProcessBatch
// gives such an email up at once, so that an operator sees it now and not
// after two days.
func IsPermanentSendError(err error) bool {
	// An email type that this process does not know is tried again, because a
	// newer version may know it.
	if errors.Is(err, ErrUnknownEmailType) {
		return false
	}
	// Without SMTP_HOST every try fails, because it is read only at start-up.
	// Another process might have it, but the email is given up for all of
	// them, so each one needs it. After SMTP_HOST is set, the runbook says how
	// to send these emails again.
	if errors.Is(err, ErrInvalidRecipient) || errors.Is(err, ErrPayloadDecode) || errors.Is(err, ErrSMTPNotConfigured) {
		return true
	}
	return isPermanentSMTPBounce(err)
}

// ErrPayloadDecode means that a row's payload cannot be read. It would fail
// every time.
var ErrPayloadDecode = errors.New("email outbox: payload decode failed")

// ErrUnknownEmailType means that this process does not know the row's email
// type. During an upgrade, an old process can claim an email that a new one
// queued. The email is tried again, so that a new process sends it. A type
// that none of them knows is given up after MaxOutboxAttempts.
var ErrUnknownEmailType = errors.New("email outbox: unknown email_type")

// ErrEmailObsolete means that the email became pointless while it waited
// (obsoleteStates). It is marked 'skipped'.
var ErrEmailObsolete = errors.New("email outbox: obsolete — invoice settled before delivery")

// Why an email was skipped: the state that its invoice reached. It is stored
// in email_outbox.skip_reason, whose CHECK allows only these values, and the
// activity line names it ("The invoice was already paid").
const (
	SkipReasonPaid          = "paid"
	SkipReasonVoided        = "voided"
	SkipReasonUncollectible = "uncollectible"
	// SkipReasonGone means that no such invoice exists.
	SkipReasonGone = "gone"
)

// SkipReasons returns every skip reason. Tests compare the CHECK and the
// activity lines with it.
func SkipReasons() []string {
	return []string{SkipReasonPaid, SkipReasonVoided, SkipReasonUncollectible, SkipReasonGone}
}

// ObsoleteError is an ErrEmailObsolete that names the invoice and its state.
type ObsoleteError struct {
	InvoiceNumber string
	// State is one of the SkipReason constants.
	State string
}

func (e *ObsoleteError) Error() string {
	return fmt.Sprintf("%v: invoice %s reached %s before delivery", ErrEmailObsolete, e.InvoiceNumber, e.State)
}

func (e *ObsoleteError) Unwrap() error { return ErrEmailObsolete }

// skipReasonOf returns what to store in skip_reason. A state that the CHECK
// does not allow becomes NULL. Otherwise the mark would fail, and the row
// would be claimed again after every lease without end.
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

// outboxBackoff returns the wait after a failed try, where 1 is the first. 15
// tries use the first 14 waits, so the last entry is never used.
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

// OutboxStore keeps the emails that wait to be sent.
type OutboxStore struct {
	db *postgres.DB
}

func NewOutboxStore(db *postgres.DB) *OutboxStore {
	return &OutboxStore{db: db}
}

// Enqueue queues an email in the caller's transaction, so the email is sent if
// the change commits, and only then. Prefer it to EnqueueStandalone.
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
	// effective_at is when the action happened, which a test clock may set
	// (ADR-104). created_at is the database's time, and orders the queue.
	effectiveAt := clock.Now(ctx).UTC()
	// Save who caused the email, as the audit log does: the operator or API
	// key behind the request, or the customer on a public page. That is so
	// also when their request led to a charge that sends the email. Work that
	// no request started is the system's. Save it here, because the job that
	// sends the email later cannot know it (ADR-128).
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

// EnqueueStandalone queues an email in a transaction of its own. If that
// fails, the change it tells of stays and the email is lost; the caller gets
// the error.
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

// OutboxHandler sends one claimed email. Dispatcher.handle says what its
// errors mean.
type OutboxHandler func(ctx context.Context, row OutboxRow) error

// ProcessBatch claims up to limit emails that are due, and calls handler for
// each. It works in three steps (ADR-072):
//
//  1. Claim. One short transaction adds one to attempts and moves
//     next_attempt_at past the end of the lease. attempts is counted here
//     and nowhere else, so an email that crashes the process is given up in
//     the end. After the commit, the lease keeps others off the rows.
//  2. Send. Each email has its own time limit. No new one starts when the
//     batch has little time left, and the rest wait until their lease ends.
//     A panic counts as one failed try, and the next email still goes out.
//  3. Mark. Each result is saved in a short transaction that runs even when
//     the batch's time is over. Otherwise an email that was sent would be
//     sent again. attemptRow says which rows a mark may change.
//
// It returns how many emails it tried.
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
		// Stop when ctx has ended: a shutdown, a pause, or another process
		// became leader. Every further send would fail at once, and an email
		// on its last try would be given up without being sent. The rest are
		// claimed again when their lease ends, but this try has been counted.
		if ctx.Err() != nil {
			break
		}
		// Do not start an email when little time is left. One that is cut off
		// in the middle may have arrived, and would be sent again. The limit
		// is below PerRowBudget, so that a caller with a short ctx still gets
		// something done.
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

// claimBatch claims the emails that are due. It adds one to attempts and
// leases them, in one statement.
//
// The SELECT is in a WITH so that Postgres runs it once. As a subquery of the
// UPDATE, it could run again for each row of the table. Each run would skip
// the rows already updated and take others, so one claim could take the whole
// queue. Postgres never folds a WITH that has FOR UPDATE into the main query;
// MATERIALIZED says so to the reader.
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

// attemptRow sends one email and saves the result.
//
// Another claim may have taken the row in the meantime, if this one's lease
// ran out. So each mark names the rows it may change:
//
//   - Retry and give up: a pending row whose attempts is still row.Attempts,
//     which every claim changes. Otherwise a late mark could end the new
//     claim's lease early, or give up an email that the new claim sends.
//   - Sent: any row that is not marked sent yet, also a failed or skipped one,
//     because the email did go out. Left as it was, it could be sent again.
//   - Skipped: any pending row. An invoice that is settled stays settled, so a
//     later claim would skip it too. If a later claim did send it, its mark
//     replaces this one.
//
// (ADR-072)
func (s *OutboxStore) attemptRow(ctx context.Context, row OutboxRow, handler OutboxHandler) {
	rowCtx, cancel := context.WithTimeout(ctx, PerRowBudget)
	hErr := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				// A panic counts as a failed try, not as a permanent error,
				// because a new version may fix it before the tries run out.
				// Log the stack, which exists only here.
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

	// Save the result even when the batch's time is over. Otherwise an email
	// that was sent would be sent again.
	markCtx, markCancel := run.Record(ctx)
	defer markCancel()

	// Sent and skipped also remove the tokens and the PDF from the payload, in
	// the same UPDATE. A failed row keeps them, because an operator can send
	// it again.
	if hErr == nil {
		// Change every row that is not dispatched, whatever its status,
		// because the email did go out. Only a skipped row has a skip_reason,
		// so clear it.
		s.markCAS(markCtx, row.ID, `
			UPDATE email_outbox
			SET status = 'dispatched', dispatched_at = now(), last_error = NULL,
			    skip_reason = NULL,
			    payload = `+scrubbedPayloadSQL+`
			WHERE id = $1 AND status <> 'dispatched'
		`)
		return
	}

	// The marks below save the error in last_error, cut to 500 bytes.
	errMsg := errs.Clip(hErr.Error(), 500)

	// Check this first: a pointless email is not tried again and has not
	// failed.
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

	// row.Attempts includes this try.
	permanent := IsPermanentSendError(hErr)
	if row.Attempts >= MaxOutboxAttempts || permanent {
		// Count it only when the mark changed the row. markCAS logs it
		// otherwise.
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

// markCAS runs one mark in a short transaction and reports whether it changed
// the row. When it did not, another worker has finished the row or claimed it
// again, and that is logged.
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

// PendingCount returns how many emails wait to be sent.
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

// ListByInvoice returns the emails about an invoice, for its timeline. They
// name it by its number, or by its ID for the offer of a top-up, which has no
// number until it is paid. invoiceNumber is then empty. The dunning_* types
// are reminders that older versions sent, and are still listed.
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

// ListByCustomer returns the emails about a customer's invoices in the last 30
// days, the newest first, for the customer page. It finds them through the
// invoice that each one names. It also returns the IDs of that invoice and
// credit note, which the page links to. Older emails stay in the table.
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

// scanCustomerEmails reads the rows of the two lists above and closes them.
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

// suppressedBefore00275 is the error of emails that an older version refused
// to send, because the address had bounced before. Hardcount no longer tracks
// that, but those rows are still shown.
const suppressedBefore00275 = "email: recipient suppressed (bounced or complained)"

// sendFailure returns the kind of failure to show for a failed email
// (activity.SendFailure*), or "" when none fits. It looks for the message of
// this package's errors in the stored text.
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

// FailedCount returns how many emails were given up.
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
