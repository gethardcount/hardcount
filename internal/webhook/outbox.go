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

// OutboxRow is a single queued outbound-event intent. Produced inside the
// business-op transaction, drained by the dispatcher.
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

// outbox row statuses.
const (
	OutboxPending    = "pending"
	OutboxDispatched = "dispatched"
	OutboxFailed     = "failed"
)

// MaxOutboxAttempts is the DLQ threshold. After this many failed attempts a
// row becomes terminal ('failed') and is no longer retried automatically.
// The 14 waits between 15 attempts (see outboxBackoff) total about 52h.
const MaxOutboxAttempts = 15

// Claim-lease sizing (P5, symmetric with the email outbox — see
// internal/email/outbox.go for the full model). The webhook outbox
// handler is DB-bound (event + delivery rows in one tx + goroutine
// spawns; no network wait), so its per-row budget is small.
const (
	outboxPerRowBudget         = 10 * time.Second
	outboxMinRowStartBudget    = 3 * time.Second
	outboxClaimLeaseMarginSecs = 60
)

func outboxClaimLease(batchSize int) time.Duration {
	return time.Duration(batchSize)*outboxPerRowBudget + outboxClaimLeaseMarginSecs*time.Second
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

// OutboxStore persists webhook-event emission intents.
type OutboxStore struct {
	db *postgres.DB
}

func NewOutboxStore(db *postgres.DB) *OutboxStore {
	return &OutboxStore{db: db}
}

// Enqueue inserts a pending outbox row inside the caller's tx. Use this from
// a business-op store method so the event is persisted atomically with the
// state change — if the tx rolls back, no event is emitted; if it commits,
// the dispatcher will eventually deliver.
//
// It is the only way to queue a webhook event. A variant that opened a
// transaction of its own would commit the event after its change, and a
// crash in between would lose it (ADR-040);
// internal/arch/webhook_emit_catalog_test.go fails if one is added.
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

// OutboxHandler is called once per claimed row by ProcessBatch. Returning nil
// means the row is dispatched successfully; returning an error schedules a
// retry (or DLQ once MaxOutboxAttempts is reached).
type OutboxHandler func(ctx context.Context, row OutboxRow) error

// ProcessBatch claims up to `limit` due pending rows across all tenants,
// hands each to `handler`, and marks it from the handler's result. Same
// claim-lease shape as the email outbox (P5):
//
//  1. CLAIM: one short tx bumps attempts and pushes next_attempt_at out by
//     the claim lease. FOR UPDATE SKIP LOCKED keeps concurrent claimers
//     disjoint, and the locks end at its commit; the lease, not a lock,
//     keeps another dispatcher off a claimed row. Two claimers exist only
//     while the leader lease changes hands; without the lock both could
//     claim one row and count one try as two toward MaxOutboxAttempts.
//  2. HANDLE: each row under its own per-row budget, panic-recovered. No
//     new row starts once the batch ctx is nearly spent; the rest wait out
//     their lease.
//  3. MARK: each row in its own short tx on a ctx detached from the batch
//     deadline. A retry or give-up mark applies only to a row that is
//     still pending under this claim (see attemptRow). A success is already
//     marked by the handler, in the tx that writes the event and its
//     deliveries.
//
// Returns the number of rows attempted, whatever their outcome. The batch
// ctx's deadline bounds how long the loop keeps starting rows.
func (s *OutboxStore) ProcessBatch(ctx context.Context, limit int, handler OutboxHandler) (int, error) {
	if limit <= 0 {
		limit = 10
	}
	if handler == nil {
		return 0, fmt.Errorf("outbox: handler required")
	}

	// CLAIM (one short tx, P5 — same shape as the email outbox): bump
	// attempts and lease via next_attempt_at, locks released at commit.
	// The old whole-batch tx held row locks across every handler call
	// and lost ALL marks if a late row pushed past the tick deadline.
	// The attempts bump at claim is the single increment site — a
	// claim-then-crash row still advances toward DLQ.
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
		// Floor, not the full budget: marks are detached so outcomes
		// are never lost; see the email outbox's gate rationale.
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

// attemptRow runs the handler under the per-row budget (panic-recovered)
// then CAS-marks on a ctx detached from the batch deadline. With
// handler-owns-mark (dispatchFromOutbox marks the row inside the event
// tx), the success mark here is a no-op backstop — the CAS's zero-row
// case, expected and silent for success.
//
// Another claim may have taken the row by the time this one marks it: this
// claim's lease ran out while its handler was still at work. So the retry
// and give-up marks apply only to a pending row whose attempts still equals
// row.Attempts. Only a claim adds to attempts, so a later claim carries a
// higher value, and this claim's mark then matches no row and is dropped
// with a warning. Without that check, a late retry mark would end the new
// claim's lease early, and a late give-up would mark failed a row the new
// claim dispatches. (See ADR-072, amendment 2026-11-10.)
func (s *OutboxStore) attemptRow(ctx context.Context, row OutboxRow, handler OutboxHandler) {
	rowCtx, cancel := context.WithTimeout(ctx, outboxPerRowBudget)
	hErr := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				// The stack exists only here, so it is logged here. The
				// error carries the panic value and counts one failed
				// attempt on the backoff ramp.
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
		// Backstop only — dispatchFromOutbox already marked it in-tx.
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
		// Counted and logged only when this mark moved the row. Zero rows:
		// after this claim's lease ran out, another processor resolved the
		// row or claimed it again.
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

// PendingCount returns the current number of rows awaiting dispatch. Intended
// for metrics (operator gauge) — not on the hot path.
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

// FailedCount returns rows currently in the DLQ — used for alerting. If this
// grows, an endpoint is persistently broken or a producer is emitting
// malformed events.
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
