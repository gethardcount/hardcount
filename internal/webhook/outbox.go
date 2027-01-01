package webhook

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

// OutboxRow is one webhook event that waits to be dispatched. It is written in
// the transaction of the change it tells of.
type OutboxRow struct {
	ID            string
	TenantID      string
	Livemode      bool // Carries the producer tx's mode; dispatcher propagates this into ctx so delivery hits only same-mode endpoints.
	EventType     string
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

// MaxOutboxAttempts is how often a row is tried. After that it is marked
// 'failed' and not tried again. The 14 waits between 15 tries are about 52
// hours (outboxBackoff).
const MaxOutboxAttempts = 15

// The time a claimed row may take. Dispatching only writes to the database, so
// each row needs little. internal/email/outbox.go explains how the values
// depend on each other.
const (
	outboxPerRowBudget         = 10 * time.Second
	outboxMinRowStartBudget    = 3 * time.Second
	outboxClaimLeaseMarginSecs = 60
)

func outboxClaimLease(batchSize int) time.Duration {
	return time.Duration(batchSize)*outboxPerRowBudget + outboxClaimLeaseMarginSecs*time.Second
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

// OutboxStore keeps the webhook events that wait to be dispatched.
type OutboxStore struct {
	db *postgres.DB
}

func NewOutboxStore(db *postgres.DB) *OutboxStore {
	return &OutboxStore{db: db}
}

// Enqueue queues a webhook event in the caller's transaction, so the event is
// sent if the change commits, and only then.
//
// It is the only way to queue one. A version with a transaction of its own
// could lose the event in a crash after the change (ADR-040).
// internal/arch/webhook_emit_catalog_test.go fails if someone adds one.
func (s *OutboxStore) Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error) {
	if tenantID == "" {
		return "", fmt.Errorf("outbox: tenant_id required")
	}
	if eventType == "" {
		return "", fmt.Errorf("outbox: event_type required")
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("outbox: marshal payload: %w", err)
	}

	id := postgres.NewID("hc_whob")
	_, err = tx.ExecContext(ctx, `
		INSERT INTO webhook_outbox (id, tenant_id, event_type, payload, status, attempts, next_attempt_at)
		VALUES ($1, $2, $3, $4, 'pending', 0, now())
	`, id, tenantID, eventType, payloadJSON)
	if err != nil {
		return "", fmt.Errorf("outbox: insert: %w", err)
	}
	return id, nil
}

// OutboxHandler dispatches one claimed row. After an error the row is tried
// again, until MaxOutboxAttempts.
type OutboxHandler func(ctx context.Context, row OutboxRow) error

// ProcessBatch claims up to limit rows that are due, across all tenants, and
// calls handler for each. It works in three steps (ADR-072):
//
//  1. Claim. One short transaction adds one to attempts and moves
//     next_attempt_at past the end of the lease. After it commits, the lease
//     keeps others off the rows. SKIP LOCKED keeps two claims that run at
//     once apart, which happens while the leader changes. Otherwise one try
//     could be counted as two.
//  2. Handle. Each row has its own time limit. No new row starts when the
//     batch has little time left, and the rest wait until their lease ends.
//  3. Mark. Each failed row is marked in a short transaction that runs even
//     when the batch's time is over (attemptRow). The handler itself marks a
//     row that succeeded.
//
// It returns how many rows it tried.
func (s *OutboxStore) ProcessBatch(ctx context.Context, limit int, handler OutboxHandler) (int, error) {
	if limit <= 0 {
		limit = 10
	}
	if handler == nil {
		return 0, fmt.Errorf("outbox: handler required")
	}

	// Claim the rows. attempts is counted here and nowhere else, so a row
	// counts a try even when the process stops during it.
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return 0, fmt.Errorf("outbox: begin claim tx: %w", err)
	}
	defer postgres.Rollback(tx)

	// The WITH runs the SELECT once; a repeat would take more than limit
	// (see claimBatch in internal/email/outbox.go).
	rows, err := tx.QueryContext(ctx, `
		WITH due AS MATERIALIZED (
			SELECT id FROM webhook_outbox
			WHERE status = 'pending' AND next_attempt_at <= now()
			ORDER BY next_attempt_at
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE webhook_outbox
		SET attempts = attempts + 1,
		    next_attempt_at = now() + make_interval(secs => $1)
		WHERE id IN (SELECT id FROM due)
		RETURNING id, tenant_id, livemode, event_type, payload, status, attempts,
		          next_attempt_at, COALESCE(last_error,''), created_at, dispatched_at
	`, int(outboxClaimLease(limit).Seconds()), limit)
	if err != nil {
		return 0, fmt.Errorf("outbox: claim: %w", err)
	}

	var batch []OutboxRow
	for rows.Next() {
		var r OutboxRow
		var payloadJSON []byte
		if err := rows.Scan(&r.ID, &r.TenantID, &r.Livemode, &r.EventType, &payloadJSON,
			&r.Status, &r.Attempts, &r.NextAttemptAt, &r.LastError,
			&r.CreatedAt, &r.DispatchedAt); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("outbox: scan: %w", err)
		}
		if len(payloadJSON) > 0 {
			_ = json.Unmarshal(payloadJSON, &r.Payload)
		}
		batch = append(batch, r)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("outbox: rows err: %w", err)
	}
	_ = rows.Close()
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("outbox: commit claim: %w", err)
	}

	if len(batch) == 0 {
		return 0, nil
	}

	attempted := 0
	for _, row := range batch {
		// Stop when the tick is told to stop, as the email outbox does.
		if ctx.Err() != nil {
			break
		}
		// Do not start a row when little time is left. The limit is below
		// outboxPerRowBudget, so that a caller with a short ctx still gets
		// something done. ProcessBatch in internal/email/outbox.go does the
		// same.
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < outboxMinRowStartBudget {
			slog.WarnContext(ctx, "webhook outbox: batch budget exhausted — leaving remaining rows leased",
				"remaining", len(batch)-attempted)
			break
		}
		attempted++
		s.attemptRow(ctx, row, handler)
	}
	return attempted, nil
}

// attemptRow calls handler for one row, turns a panic into an error, and marks
// the row if it failed. The mark is written even when the batch's time is
// over.
//
// Another claim may have taken the row in the meantime, if this one's lease
// ran out. So a failure is recorded only on a pending row whose attempts is
// still row.Attempts, which every claim changes. Without that check, a late
// mark could end the new claim's lease early, or mark a row as failed that the
// new claim dispatches (ADR-072).
func (s *OutboxStore) attemptRow(ctx context.Context, row OutboxRow, handler OutboxHandler) {
	rowCtx, cancel := context.WithTimeout(ctx, outboxPerRowBudget)
	hErr := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				// Log the stack, which exists only here. The panic counts as
				// one failed try.
				slog.ErrorContext(ctx, "webhook outbox: handler panicked; counting a failed attempt",
					"outbox_id", row.ID,
					"tenant_id", row.TenantID,
					"event_type", row.EventType,
					"attempts", row.Attempts,
					"panic", r,
					"stack", string(debug.Stack()),
				)
				err = fmt.Errorf("outbox handler panic: %v", r)
			}
		}()
		return handler(rowCtx, row)
	}()
	cancel()

	markCtx, markCancel := run.Record(ctx)
	defer markCancel()

	mtx, err := s.db.BeginTx(markCtx, postgres.TxBypass, "")
	if err != nil {
		slog.ErrorContext(ctx, "webhook outbox: begin mark tx", "outbox_id", row.ID, "error", err)
		return
	}
	defer postgres.Rollback(mtx)

	if hErr == nil {
		// The handler has marked the row already (dispatchFromOutbox). This
		// changes only a row that it left pending.
		_, _ = mtx.ExecContext(markCtx, `
			UPDATE webhook_outbox
			SET status = 'dispatched', dispatched_at = now(), last_error = NULL
			WHERE id = $1 AND status = 'pending'
		`, row.ID)
		if err := mtx.Commit(); err != nil {
			slog.ErrorContext(ctx, "webhook outbox: commit backstop mark", "outbox_id", row.ID, "error", err)
		}
		return
	}

	errMsg := errs.Clip(hErr.Error(), 500)
	if row.Attempts >= MaxOutboxAttempts {
		res, err := mtx.ExecContext(markCtx, `
			UPDATE webhook_outbox
			SET status = 'failed', last_error = $2
			WHERE id = $1 AND status = 'pending' AND attempts = $3
		`, row.ID, errMsg, row.Attempts)
		if err != nil {
			slog.ErrorContext(ctx, "webhook outbox: DLQ mark failed", "outbox_id", row.ID, "error", err)
			return
		}
		// Count it only when this changed the row. Otherwise another claim has
		// taken the row or finished it.
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			slog.WarnContext(markCtx, "webhook outbox: stale DLQ mark dropped (row no longer pending, or claimed again)", "outbox_id", row.ID, "error", err)
			return
		}
		if err := mtx.Commit(); err != nil {
			slog.ErrorContext(ctx, "webhook outbox: commit DLQ mark", "outbox_id", row.ID, "error", err)
			return
		}
		recordOutboxDeadLettered(row.Livemode)
		slog.ErrorContext(ctx, "webhook outbox: row moved to DLQ after max attempts",
			"outbox_id", row.ID,
			"tenant_id", row.TenantID,
			"event_type", row.EventType,
			"attempts", row.Attempts,
			"error", errMsg,
		)
		return
	}

	nextAt := time.Now().UTC().Add(outboxBackoff(row.Attempts))
	res, err := mtx.ExecContext(markCtx, `
		UPDATE webhook_outbox
		SET next_attempt_at = $2, last_error = $3
		WHERE id = $1 AND status = 'pending' AND attempts = $4
	`, row.ID, nextAt, errMsg, row.Attempts)
	if err != nil {
		slog.ErrorContext(ctx, "webhook outbox: retry mark failed", "outbox_id", row.ID, "error", err)
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		slog.ErrorContext(markCtx, "webhook outbox: retry mark rows-affected", "outbox_id", row.ID, "error", err)
		return
	}
	if n == 0 {
		// The handler's error is logged here, because no row keeps it.
		slog.WarnContext(markCtx, "webhook outbox: stale retry mark dropped (row no longer pending, or claimed again)", "outbox_id", row.ID, "error", errMsg)
		return
	}
	if err := mtx.Commit(); err != nil {
		slog.ErrorContext(ctx, "webhook outbox: commit retry mark", "outbox_id", row.ID, "error", err)
	}
}

// PendingCount returns how many rows wait to be dispatched.
func (s *OutboxStore) PendingCount(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)

	var n int64
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM webhook_outbox WHERE status = 'pending'`,
	).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// FailedCount returns how many rows were given up.
func (s *OutboxStore) FailedCount(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)

	var n int64
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM webhook_outbox WHERE status = 'failed'`,
	).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}
