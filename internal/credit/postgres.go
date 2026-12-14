package credit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/activity"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/listorder"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

type PostgresStore struct {
	db     *postgres.DB
	outbox OutboxEnqueuer
	// beforeRestore, when set (tests only, export_test.go), runs inside
	// ReturnCreditTx after the source blocks are read under the locks and
	// before the first restore write: the concurrent-resolver seam.
	beforeRestore func(ctx context.Context, tx *sql.Tx)
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

// OutboxEnqueuer enqueues an outbound webhook event inside the caller's tx, so
// the event is persisted atomically with the balance change (ADR-040
// transactional outbox). Satisfied by *webhook.OutboxStore; declared as a
// narrow consumer-side interface so the credit store needs no webhook import.
type OutboxEnqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// SetOutboxEnqueuer wires transactional balance-crossing events (ADR-078:
// credit.balance_depleted / balance_recovered). Optional — when unset, no
// events are enqueued.
func (s *PostgresStore) SetOutboxEnqueuer(o OutboxEnqueuer) { s.outbox = o }

// emitBalanceCrossings enqueues the ADR-078 balance-VALUE crossing events for
// a before→after balance change in one currency, on the caller's tx. Callers
// MUST hold the per-customer advisory lock — that lock is what makes crossings
// well-ordered per customer (every balance writer acquires it:
// append/adjust/apply/expiry).
//
// Crossings are defined on the raw SUM(amount_cents) balance of the currency
// the write is in (ADR-129): a customer whose EUR credit runs out is depleted
// in EUR even while it holds USD credit. Known, accepted lag: an
// expired-but-unswept block keeps SUM positive until the expiry sweep retires
// it — the sweep's expiry entry produces the crossing then (minutes-scale,
// matches the expiry discipline). credit.balance_low follows the live figure
// instead, and gate.Warner sends it.
//
// reason is why the balance fell, which depleted carries: the caller states
// it, since one ledger kind (adjustment) is written for an operator's
// deduction and for a note taking bought credit back alike.
func (s *PostgresStore) emitBalanceCrossings(ctx context.Context, tx *sql.Tx, tenantID, customerID, currency string, before, after int64, reason domain.CreditBalanceReason) error {
	if s.outbox == nil || before == after {
		return nil
	}
	// Each event carries the balance as the API returns it, read on tx
	// after the write (its balance_cents is after).
	data := func(extra map[string]any) (map[string]any, error) {
		return balanceEventDataTx(ctx, tx, tenantID, customerID, currency, extra)
	}
	if before > 0 && after <= 0 {
		d, err := data(map[string]any{"reason": string(reason)})
		if err != nil {
			return err
		}
		if _, err := s.outbox.Enqueue(ctx, tx, tenantID, domain.EventCreditBalanceDepleted, d); err != nil {
			return fmt.Errorf("enqueue credit.balance_depleted: %w", err)
		}
	}
	if before <= 0 && after > 0 {
		d, err := data(nil)
		if err != nil {
			return err
		}
		if _, err := s.outbox.Enqueue(ctx, tx, tenantID, domain.EventCreditBalanceRecovered, d); err != nil {
			return fmt.Errorf("enqueue credit.balance_recovered: %w", err)
		}
	}
	return nil
}

func (s *PostgresStore) AppendEntry(ctx context.Context, tenantID string, entry domain.CreditLedgerEntry) (domain.CreditLedgerEntry, error) {
	return s.AppendEntryAudited(ctx, tenantID, entry, nil)
}

// AppendEntryAudited is AppendEntry with an in-tx audit emission hook: the
// ledger write and its audit row commit or roll back together (ADR-090
// shared fate). The service builds the emission (it owns row content); the
// store owns the transaction and exposes it to the closure — never the
// other way around. emit receives the persisted entry so the audit row can
// reference the store-assigned id. nil emit = unaudited append (engine
// paths that carry their own coverage story).
func (s *PostgresStore) AppendEntryAudited(ctx context.Context, tenantID string, entry domain.CreditLedgerEntry, emit func(tx *sql.Tx, out domain.CreditLedgerEntry) error) (domain.CreditLedgerEntry, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	defer postgres.Rollback(tx)
	out, err := s.appendEntryInTx(ctx, tx, tenantID, entry, domain.CreditBalanceAdjustment)
	if err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	if emit != nil {
		if err := emit(tx, out); err != nil {
			return domain.CreditLedgerEntry{}, fmt.Errorf("audit emission: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	return out, nil
}

// AppendEntryTx is AppendEntry on the caller's tx, so the entry commits or
// rolls back with the caller's other writes: a top-up's payment writes its
// commit grant in the settle transaction. The caller owns Begin and Commit.
func (s *PostgresStore) AppendEntryTx(ctx context.Context, tx *sql.Tx, tenantID string, entry domain.CreditLedgerEntry) (domain.CreditLedgerEntry, error) {
	return s.appendEntryInTx(ctx, tx, tenantID, entry, domain.CreditBalanceAdjustment)
}

// LockCustomerCreditTx takes the customer's credit lock on tx: the
// transaction-scoped advisory lock every balance writer takes before its
// ledger rows (insertEntryInTx). A transaction that must hold it before
// another lock takes it here first. It is re-entrant within tx, so the
// writer's own take of it later is free.
func (s *PostgresStore) LockCustomerCreditTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string) error {
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		tenantID+":"+customerID,
	); err != nil {
		return fmt.Errorf("acquire credit ledger lock: %w", err)
	}
	return nil
}

// appendEntryInTx is the shared body. AppendEntry opens+commits its
// own tx; AppendEntryTx delegates to the caller. It inserts the entry and
// enqueues the balance crossings the entry causes, saying reason when the
// balance falls. The public appends write grants, which only raise it, so
// they state adjustment.
func (s *PostgresStore) appendEntryInTx(ctx context.Context, tx *sql.Tx, tenantID string, entry domain.CreditLedgerEntry, reason domain.CreditBalanceReason) (domain.CreditLedgerEntry, error) {
	out, before, err := s.insertEntryInTx(ctx, tx, tenantID, entry)
	if err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	// ADR-078 balance-crossing events, atomic with the entry (the advisory
	// lock insertEntryInTx takes keeps crossings well-ordered per customer).
	if err := s.emitBalanceCrossings(ctx, tx, tenantID, out.CustomerID, out.Currency, before, out.BalanceAfter, reason); err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	return out, nil
}

// insertEntryInTx inserts one ledger entry and returns it with the balance in
// its currency before it. It enqueues no balance crossing: a writer that
// makes several entries as one change (a credit return, ADR-132) inserts each
// through here and emits the crossings once, for the net change.
//
// entry.ConsumedCents is written as given. Only a return row sets it (the
// part it restored to other blocks); it must be within the row's amount.
func (s *PostgresStore) insertEntryInTx(ctx context.Context, tx *sql.Tx, tenantID string, entry domain.CreditLedgerEntry) (domain.CreditLedgerEntry, int64, error) {
	// Every row stores its currency (ADR-129), uppercase. This is the
	// chokepoint for every writer that appends through the store; a row with
	// no currency is a caller bug, so the error is plain, not a 4xx.
	entry.Currency = strings.ToUpper(strings.TrimSpace(entry.Currency))
	if entry.Currency == "" {
		return domain.CreditLedgerEntry{}, 0, fmt.Errorf("credit ledger entry for customer %s has no currency", entry.CustomerID)
	}
	if entry.ConsumedCents < 0 || (entry.ConsumedCents > 0 && entry.ConsumedCents > entry.AmountCents) {
		return domain.CreditLedgerEntry{}, 0, fmt.Errorf("credit ledger entry for customer %s: consumed %d is outside its amount %d", entry.CustomerID, entry.ConsumedCents, entry.AmountCents)
	}
	// Serialize concurrent AppendEntry-path writers for this customer so two
	// grants can't compute the same balance_after off a stale snapshot. A
	// `SELECT ... FOR UPDATE` over customer_credit_ledger only locks EXISTING
	// rows — for a customer with an empty ledger (the very first grant) it
	// matches zero rows and acquires no lock, so the first concurrent appends
	// raced. A per-customer transaction advisory lock always serializes,
	// regardless of ledger state; it releases automatically on commit/rollback.
	//
	// Since ADR-078 this advisory lock is the UNIVERSAL per-customer
	// serializer: ApplyToInvoiceAtomic and AdjustAtomic acquire it too
	// (before their row locks), so every balance writer is mutually
	// serialized — which is what makes balance_after snapshots and the
	// emitBalanceCrossings before/after computations well-ordered per
	// customer. Global lock order: invoice-row → advisory → ledger-rows.
	//
	// tenant_id is folded into the lock key as defense-in-depth (RLS already
	// scopes the tx to this tenant).
	if err := s.LockCustomerCreditTx(ctx, tx, tenantID, entry.CustomerID); err != nil {
		return domain.CreditLedgerEntry{}, 0, err
	}
	// A second entry for the same source (credit note, invoice reversal,
	// commit funding) is refused by the dedup indexes; the INSERT
	// fails, the tx is aborted, and every caller returns the error. A
	// different amount for the same source is a worse fault: some code path
	// computed it differently (P06). This check names it and logs it at
	// ERROR. It runs here, under the customer lock and before the INSERT,
	// because after a unique violation the tx is aborted and nothing more
	// can be read.
	if err := checkSameSourceAmount(ctx, tx, tenantID, entry); err != nil {
		return domain.CreditLedgerEntry{}, 0, err
	}
	var currentBalance int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(amount_cents), 0) FROM customer_credit_ledger WHERE tenant_id = $1 AND customer_id = $2 AND currency = $3`,
		tenantID, entry.CustomerID, entry.Currency,
	).Scan(&currentBalance); err != nil {
		return domain.CreditLedgerEntry{}, 0, err
	}

	balanceAfter, serr := domain.SumCents(currentBalance, entry.AmountCents)
	if serr != nil {
		return domain.CreditLedgerEntry{}, 0, fmt.Errorf("credit balance after entry: %w", serr)
	}
	entry.BalanceAfter = balanceAfter
	entry.ID = postgres.NewID("hc_ccl")

	metaJSON, _ := json.Marshal(entry.Metadata)
	if entry.Metadata == nil {
		metaJSON = []byte("{}")
	}

	// Date the entry at entry.CreatedAt, or clock.Now(ctx) when that is
	// zero. An expiry keeps that date, when the credit stopped being
	// spendable: its grant's expires_at, not the sweep's tick, or the date of
	// the return that wrote it off. Any other entry is dated after the
	// customer's latest entry (entryDateTx).
	createdAt := entry.CreatedAt
	if createdAt.IsZero() {
		createdAt = clock.Now(ctx)
	}
	if entry.EntryType != domain.CreditExpiry {
		var err error
		if createdAt, err = entryDateTx(ctx, tx, tenantID, entry.CustomerID, createdAt); err != nil {
			return domain.CreditLedgerEntry{}, 0, err
		}
	}
	err := tx.QueryRowContext(ctx, `
		INSERT INTO customer_credit_ledger (id, tenant_id, customer_id, entry_type,
			amount_cents, balance_after, description, invoice_id, expires_at, metadata, created_at,
			source_credit_note_id, source_invoice_reversal_id, grant_kind, source_invoice_id, currency,
			consumed_cents)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
		RETURNING id, tenant_id, customer_id, entry_type, amount_cents, balance_after,
			description, COALESCE(invoice_id,''), expires_at, metadata, created_at,
			COALESCE(source_credit_note_id,''), COALESCE(grant_kind,''), COALESCE(source_invoice_id,''), currency,
			consumed_cents
	`, entry.ID, tenantID, entry.CustomerID, entry.EntryType,
		entry.AmountCents, entry.BalanceAfter, entry.Description,
		postgres.NullableString(entry.InvoiceID), postgres.NullableTime(entry.ExpiresAt),
		metaJSON, createdAt,
		postgres.NullableString(entry.SourceCreditNoteID),
		postgres.NullableString(entry.SourceInvoiceReversalID),
		postgres.NullableString(string(entry.GrantKind)),
		postgres.NullableString(entry.SourceInvoiceID),
		entry.Currency,
		entry.ConsumedCents,
	).Scan(&entry.ID, &entry.TenantID, &entry.CustomerID, &entry.EntryType,
		&entry.AmountCents, &entry.BalanceAfter, &entry.Description,
		&entry.InvoiceID, &entry.ExpiresAt, &metaJSON, &entry.CreatedAt,
		&entry.SourceCreditNoteID, (*string)(&entry.GrantKind), &entry.SourceInvoiceID, &entry.Currency,
		&entry.ConsumedCents)

	if err != nil {
		if postgres.IsUniqueViolation(err) {
			// Route by constraint name so the error says which source
			// was already taken. The violation has aborted the tx, so no
			// caller can recover inside it: each one returns the error
			// and its tx rolls back.
			switch postgres.UniqueViolationConstraint(err) {
			case "idx_credit_ledger_credit_note_dedup":
				return domain.CreditLedgerEntry{}, 0, errs.AlreadyExists("credit_note_source",
					"credit ledger entry already exists for this credit note").WithCode("credit_note_source_taken")
			case "idx_credit_ledger_reversal_dedup":
				return domain.CreditLedgerEntry{}, 0, errs.AlreadyExists("invoice_reversal_source",
					"credit ledger reversal already exists for this invoice").WithCode("credit_reversal_source_taken")
			case "idx_credit_ledger_commit_fund_dedup":
				// ADR-078 fund-once backstop. The finalize CAS already
				// guarantees the commit granter runs at most once per
				// invoice, so hitting this index means an invariant broke —
				// and inside the finalize coordinator tx the violation has
				// poisoned the tx anyway (never catch-and-continue here).
				return domain.CreditLedgerEntry{}, 0, errs.AlreadyExists("commit_fund_source",
					"commit grant already exists for this funding invoice").WithCode("credit_commit_fund_taken")
			}
			return domain.CreditLedgerEntry{}, 0, errs.AlreadyExists("",
				fmt.Sprintf("unique constraint %q violated on credit ledger insert",
					postgres.UniqueViolationConstraint(err))).WithCode("credit_unique_violation")
		}
		if postgres.IsForeignKeyViolation(err) {
			return domain.CreditLedgerEntry{}, 0, fmt.Errorf("customer %q not found", entry.CustomerID)
		}
		return domain.CreditLedgerEntry{}, 0, err
	}
	_ = json.Unmarshal(metaJSON, &entry.Metadata)
	return entry, currentBalance, nil
}

// entryDateTx returns the date for a ledger entry written now: at, or one
// microsecond after the customer's latest-dated entry when at is not after
// it. at is the instant bound to ctx when the request or run began, and
// another entry may have been written since. Dated before that entry, one
// that spends from it would list first, at a balance the customer never
// had. The caller holds the customer's credit lock, so nothing is written
// between this read and its insert. Every entry but an expiry is dated here.
func entryDateTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string, at time.Time) (time.Time, error) {
	var newest sql.NullTime
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(created_at) FROM customer_credit_ledger WHERE tenant_id = $1 AND customer_id = $2`,
		tenantID, customerID,
	).Scan(&newest); err != nil {
		return time.Time{}, fmt.Errorf("read latest credit entry: %w", err)
	}
	if floor := newest.Time.Add(time.Microsecond); newest.Valid && at.Before(floor) {
		return floor, nil
	}
	return at, nil
}

// ExpireGrantAtomic retires one expired grant: it flips the grant's
// consumed_cents to amount_cents AND appends the -remaining expiry entry in a
// SINGLE transaction. Returns the retired (expired) amount in cents; 0 when
// the grant was already fully consumed or retired by the time the lock was
// held (clean no-op — nothing written).
//
// Why one tx, and why the locks (P14, plan §4.4):
//
//   - The caller's candidate snapshot (ListExpiredGrants*) is stale by
//     construction — it was read on a different, already-closed tx. A
//     backdated ApplyToInvoiceAtomic (at <= expires_at passes the eligibility
//     filter on a not-yet-retired grant) can drain the grant between the
//     list read and this call. `remaining` is therefore recomputed HERE,
//     under the customer advisory lock that every balance writer takes
//     first (apply, adjust, relief and the append path).
//   - The consumed_cents flip and the expiry entry must commit together.
//     Entry-then-flip split: a crash in between leaves phantom headroom on
//     a grant the candidate queries no longer re-list — the backdated-apply
//     hole persists forever for that grant. Flip-then-entry split: the
//     remainder is excluded from draining but never deducted from the
//     balance — permanently inflated, unspendable, undrainable.
//   - The flip's `consumed_cents = amount_cents - remaining` predicate
//     (expireGrantRemainderTx) is the exactly-once gate for the expiry
//     entry: duplicate/overlapping sweeps
//     serialize on the row lock, the loser re-reads remaining == 0 and
//     no-ops. No description-matching dedup needed (the old LIKE filter was
//     operator-visible display copy doubling as an idempotency key).
//
// Lock order is advisory → ledger rows, matching every other writer;
// pg_advisory_xact_lock is reentrant within the tx, so appendEntryInTx
// re-acquiring it below is a no-op.
func (s *PostgresStore) ExpireGrantAtomic(ctx context.Context, tenantID, customerID, grantID string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)

	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		tenantID+":"+customerID,
	); err != nil {
		return 0, fmt.Errorf("acquire credit ledger lock: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT 1 FROM customer_credit_ledger WHERE tenant_id = $1 AND customer_id = $2 FOR UPDATE`,
		tenantID, customerID,
	); err != nil {
		return 0, fmt.Errorf("lock credit ledger: %w", err)
	}

	var amount, consumed int64
	var expiresAt sql.NullTime
	var currency string
	err = tx.QueryRowContext(ctx, `
		SELECT amount_cents, consumed_cents, expires_at, currency
		FROM customer_credit_ledger
		WHERE tenant_id = $1 AND customer_id = $2 AND id = $3 AND entry_type = 'grant'
	`, tenantID, customerID, grantID).Scan(&amount, &consumed, &expiresAt, &currency)
	if err == sql.ErrNoRows {
		return 0, fmt.Errorf("expire grant %s: %w", grantID, errs.ErrNotFound)
	}
	if err != nil {
		return 0, fmt.Errorf("re-read grant %s under lock: %w", grantID, err)
	}
	remaining := amount - consumed
	if remaining <= 0 {
		// Drained or retired between the candidate snapshot and our lock —
		// nothing left to expire. No entry, no error.
		return 0, nil
	}
	if !expiresAt.Valid {
		// Candidate queries require expires_at IS NOT NULL and nothing
		// un-sets it; reaching here means the caller passed a non-expiring
		// grant. Fail loud rather than fabricate an expiry timestamp.
		return 0, fmt.Errorf("expire grant %s: grant has no expires_at", grantID)
	}

	// Stamp the expiry entry at the grant's own expires_at, the instant it
	// expired, so the customer's Credits timeline shows per-fact
	// chronology, not the sweep tick time.
	expired, entry, before, err := s.expireGrantRemainderTx(ctx, tx, tenantID, customerID, grantID, currency, remaining, expiresAt.Time)
	if err != nil {
		return 0, err
	}
	if !expired {
		// Unreachable after the locked re-read above; the CAS inside is kept
		// as the structural exactly-once gate so the entry can never
		// double-append.
		return 0, nil
	}
	if err := s.emitBalanceCrossings(ctx, tx, tenantID, customerID, currency, before, entry.BalanceAfter, domain.CreditBalanceExpiry); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit expiry of grant %s: %w", grantID, err)
	}
	return remaining, nil
}

// expireGrantRemainderTx is the expiry write itself, shared by the sweep
// (ExpireGrantAtomic) and a credit return that hands credit back to a grant
// already past its expiry (ADR-132): it marks the grant fully used and
// appends the -remaining expiry entry stamped at stampAt, on the caller's tx.
// The caller holds the customer advisory lock and the ledger row locks and
// read `remaining` under them.
//
// The UPDATE applies only while the grant still has exactly `remaining` left
// (CAS); expired=false, with nothing written, when it does not. The entry's
// balance crossings are the caller's to emit: the sweep emits them for this
// entry, a return emits them once for its net change.
func (s *PostgresStore) expireGrantRemainderTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, grantID, currency string, remaining int64, stampAt time.Time) (expired bool, entry domain.CreditLedgerEntry, before int64, err error) {
	if remaining <= 0 {
		return false, domain.CreditLedgerEntry{}, 0, fmt.Errorf("expire grant %s: remaining %d is not positive", grantID, remaining)
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE customer_credit_ledger
		SET consumed_cents = amount_cents
		WHERE tenant_id = $1 AND id = $2 AND consumed_cents = amount_cents - $3
	`, tenantID, grantID, remaining)
	if err != nil {
		return false, domain.CreditLedgerEntry{}, 0, fmt.Errorf("retire grant %s: %w", grantID, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return false, domain.CreditLedgerEntry{}, 0, fmt.Errorf("retire grant %s: rows affected: %w", grantID, err)
	} else if n == 0 {
		return false, domain.CreditLedgerEntry{}, 0, nil
	}
	entry, before, err = s.insertEntryInTx(ctx, tx, tenantID, domain.CreditLedgerEntry{
		CustomerID:  customerID,
		EntryType:   domain.CreditExpiry,
		Currency:    currency, // the grant's own (ADR-129)
		AmountCents: -remaining,
		// hardcount-doctor's expired_grant_headroom_reopened check and
		// ListGrantSummaries' expired_cents JOIN on this exact string
		// ('Expired grant ' || grant id) to pair expiry entries with their
		// grants — change the format and both go silently blind. Change
		// them together (internal/doctor/checks.go). A credit return
		// (ADR-132) pairs its at-once expiry entries the same way.
		Description: fmt.Sprintf("Expired grant %s", grantID),
		CreatedAt:   stampAt,
	})
	if err != nil {
		return false, domain.CreditLedgerEntry{}, 0, fmt.Errorf("append expiry entry for grant %s: %w", grantID, err)
	}
	return true, entry, before, nil
}

// AdjustAtomic inserts a manual adjustment entry while holding a row lock on
// the customer's ledger, so the balance check and the insert observe the same
// snapshot. Without the lock, two concurrent deductions can each read the
// full balance, each pass "balance + amount >= 0", and both commit — driving
// the ledger negative.
//
// Per-block consumed_cents attribution (Orb credit-block model). A negative
// adjustment (clawback) FIFO-drains across active positive blocks (grants +
// prior positive adjustments + invoice reversals), bumping each block's
// consumed_cents by the drained amount. Without this attribution, balance
// drops below sum(grant.remaining) and subsequent ApplyToInvoiceAtomic or
// processExpiry calls drive the ledger negative — the customer's $30 balance
// + $80 grant remaining drift documented 2026-05-24. Positive adjustments
// don't drain; they're themselves drainable by future operations because
// ApplyToInvoiceAtomic now selects any positive entry, not only grants.
func (s *PostgresStore) AdjustAtomic(
	ctx context.Context, tenantID, customerID, currency, description string, amountCents int64,
) (domain.CreditLedgerEntry, error) {
	return s.AdjustAtomicAudited(ctx, tenantID, customerID, currency, description, amountCents, nil)
}

// AdjustAtomicAudited is AdjustAtomic with an in-tx audit emission hook —
// same contract as AppendEntryAudited (ADR-090 shared fate). The balance
// check, the drain and the entry are all in `currency` (ADR-129): a EUR
// deduction draws only on EUR blocks.
func (s *PostgresStore) AdjustAtomicAudited(
	ctx context.Context, tenantID, customerID, currency, description string, amountCents int64,
	emit func(tx *sql.Tx, out domain.CreditLedgerEntry) error,
) (domain.CreditLedgerEntry, error) {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if currency == "" {
		return domain.CreditLedgerEntry{}, fmt.Errorf("credit adjustment for customer %s has no currency", customerID)
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	defer postgres.Rollback(tx)

	// Per-customer advisory lock BEFORE the row locks (ADR-078 global lock
	// order: invoice-row → advisory → ledger-rows; AdjustAtomic takes no
	// invoice locks, so its order starts at the advisory). This closes the
	// grant-vs-adjust unserialized window — grants take the advisory lock
	// but no row locks, so before ADR-078 the two writers shared no lock at
	// all and balance_after / crossing computations could interleave.
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		tenantID+":"+customerID,
	); err != nil {
		return domain.CreditLedgerEntry{}, fmt.Errorf("acquire credit ledger lock: %w", err)
	}

	// Lock customer's ledger rows (defense-in-depth: tenant_id predicate in
	// addition to RLS — see AppendEntry).
	if _, err := tx.ExecContext(ctx,
		`SELECT 1 FROM customer_credit_ledger WHERE tenant_id = $1 AND customer_id = $2 FOR UPDATE`,
		tenantID, customerID,
	); err != nil {
		return domain.CreditLedgerEntry{}, fmt.Errorf("lock credit ledger: %w", err)
	}

	var currentBalance int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(amount_cents), 0) FROM customer_credit_ledger WHERE tenant_id = $1 AND customer_id = $2 AND currency = $3`,
		tenantID, customerID, currency,
	).Scan(&currentBalance); err != nil {
		return domain.CreditLedgerEntry{}, fmt.Errorf("read credit balance: %w", err)
	}

	balanceAfter, err := domain.SumCents(currentBalance, amountCents)
	if err != nil {
		return domain.CreditLedgerEntry{}, fmt.Errorf("credit balance after adjustment: %w", err)
	}
	if amountCents < 0 && balanceAfter < 0 {
		// errs.Invalid so the API surfaces a 422 — this is operator input
		// exceeding the available balance, not a server fault (was a plain
		// fmt.Errorf that respond.FromError mapped to 500 internal_error).
		return domain.CreditLedgerEntry{}, errs.Invalid("amount_cents",
			fmt.Sprintf("Insufficient balance: only %.2f %s is available, so %.2f %s can't be deducted.",
				float64(currentBalance)/100, currency, float64(-amountCents)/100, currency))
	}

	// One instant dates the adjustment and judges which blocks its drain
	// may still spend: after the customer's latest entry (entryDateTx).
	now, err := entryDateTx(ctx, tx, tenantID, customerID, clock.Now(ctx))
	if err != nil {
		return domain.CreditLedgerEntry{}, err
	}

	// Negative adjustment: FIFO-drain positive blocks so each block's
	// consumed_cents stays consistent with the ledger sum. The raw-SUM
	// balance check above is NOT sufficient on its own: it counts
	// expired-but-unswept grant headroom that drainPositiveBlocks
	// rightly refuses to drain (expires_at < now). Booking the full
	// deduction against blocks that only partially absorbed it would
	// drive SUM(amount_cents) below the blocks' remaining capacity —
	// the exact negative-ledger drift the attribution model exists to
	// prevent. Fail loud on the shortfall instead (P14, plan §4.4).
	var drainedFrom []drainedBlock
	if amountCents < 0 {
		drained, _, blocks, err := s.drainPositiveBlocks(ctx, tx, tenantID, customerID, currency, -amountCents, now)
		if err != nil {
			return domain.CreditLedgerEntry{}, fmt.Errorf("attribute clawback: %w", err)
		}
		if drained != -amountCents {
			// errs.Invalid → 400 for the same reason as the balance check
			// above: operator asked for more than the drainable balance.
			return domain.CreditLedgerEntry{}, errs.Invalid("amount_cents", fmt.Sprintf(
				"Insufficient balance: only %.2f of the %.2f %s can be deducted. The rest of the balance has expired.",
				float64(drained)/100, float64(-amountCents)/100, currency))
		}
		drainedFrom = blocks
	}

	entry := domain.CreditLedgerEntry{
		ID:           postgres.NewID("hc_ccl"),
		TenantID:     tenantID,
		CustomerID:   customerID,
		EntryType:    domain.CreditAdjustment,
		Currency:     currency,
		AmountCents:  amountCents,
		BalanceAfter: balanceAfter,
		Description:  description,
		CreatedAt:    now,
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO customer_credit_ledger (id, tenant_id, customer_id, entry_type,
			amount_cents, balance_after, description, metadata, created_at, currency)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
	`, entry.ID, entry.TenantID, entry.CustomerID, entry.EntryType,
		entry.AmountCents, entry.BalanceAfter, entry.Description, drainMetadataJSON(drainedFrom), entry.CreatedAt, entry.Currency,
	); err != nil {
		if postgres.IsForeignKeyViolation(err) {
			return domain.CreditLedgerEntry{}, fmt.Errorf("customer %q not found", customerID)
		}
		return domain.CreditLedgerEntry{}, fmt.Errorf("insert adjustment: %w", err)
	}

	// ADR-078 balance-crossing events (advisory lock held above).
	if err := s.emitBalanceCrossings(ctx, tx, tenantID, customerID, currency, currentBalance, entry.BalanceAfter, domain.CreditBalanceAdjustment); err != nil {
		return domain.CreditLedgerEntry{}, err
	}

	if emit != nil {
		if err := emit(tx, entry); err != nil {
			return domain.CreditLedgerEntry{}, fmt.Errorf("audit emission: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	return entry, nil
}

// drainPositiveBlocks FIFO-drains up to `wantDrain` cents across active
// positive blocks (grants + positive adjustments + invoice reversals),
// bumping each block's consumed_cents. Returns (drained, available):
// drained = min(wantDrain, available); available = the total remaining
// capacity across the selected blocks (sum of amount_cents-consumed_cents).
//
// Order (ADR-078): promotional (zero-cost-basis) blocks first — free
// marketing credits burn before paid-class blocks (commits + legacy
// NULL-kind money-derived credits), the peer-verified revenue-preserving
// rule. WITHIN a cost-basis class: soonest-expiring first (NULL last) so
// usage minimizes wasted expiring credits, earliest-created as the
// tie-breaker. The promotional predicate MUST be NULL-safe (IS NOT
// DISTINCT FROM): a bare `grant_kind = 'promotional'` evaluates NULL for
// every legacy block, and `DESC` sorts NULL FIRST — draining money-derived
// legacy credits before free promo, the exact inversion this order exists
// to prevent (panel-verified against live Postgres). Applies to BOTH
// callers — drawdown (ApplyToInvoiceAtomic) AND clawback attribution
// (AdjustAtomic) — promotional-first is intended for both. Skips blocks
// past their expires_at — those will be retired by the expiry path;
// draining them here would mask the retirement. A block is live at liveAt
// when liveAt <= expires_at (ADR-071 §2, amended 2026-10-22): a grant valid
// through Nov 30 is stored as the next midnight, the instant the November
// period ends, and pays that period's invoice. The expiry sweeps use the
// same rule (`expires_at < now` is expired). liveAt is the clock for an
// adjustment, and the invoice's own instant for a draw (ApplyToInvoiceAtomic).
//
// Only blocks in `currency` drain (ADR-129): a credit pays only what is in its
// own currency, never converted.
//
// Caller MUST hold a FOR UPDATE lock on the customer's ledger rows.
// In a clean ledger `available` equals the SUM(amount_cents) balance of the
// currency (every negative ledger entry attributes via this path).
// ApplyToInvoiceAtomic compares the two to detect drift and caps its drain at
// the balance.
func (s *PostgresStore) drainPositiveBlocks(
	ctx context.Context, tx *sql.Tx, tenantID, customerID, currency string, wantDrain int64, liveAt time.Time,
) (int64, int64, []drainedBlock, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, amount_cents, consumed_cents
		FROM customer_credit_ledger
		WHERE tenant_id = $1
		  AND customer_id = $2
		  AND amount_cents > 0
		  AND consumed_cents < amount_cents
		  AND (expires_at IS NULL OR expires_at >= $3)
		  AND currency = $4
		ORDER BY (grant_kind IS NOT DISTINCT FROM 'promotional') DESC,
		         expires_at NULLS LAST, created_at, id
	`, tenantID, customerID, liveAt, currency)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("scan positive blocks: %w", err)
	}
	type block struct {
		id        string
		remaining int64
	}
	var blocks []block
	var available int64
	for rows.Next() {
		var id string
		var amount, consumed int64
		if err := rows.Scan(&id, &amount, &consumed); err != nil {
			_ = rows.Close()
			return 0, 0, nil, fmt.Errorf("scan block: %w", err)
		}
		rem := amount - consumed // 0 <= consumed < amount (the query's filter)
		blocks = append(blocks, block{id: id, remaining: rem})
		var serr error
		if available, serr = domain.SumCents(available, rem); serr != nil {
			_ = rows.Close()
			return 0, 0, nil, fmt.Errorf("credit available to drain: %w", serr)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, 0, nil, fmt.Errorf("close blocks cursor: %w", err)
	}
	if err := rows.Err(); err != nil {
		return 0, 0, nil, fmt.Errorf("iterate blocks: %w", err)
	}

	remaining := wantDrain
	var drainedFrom []drainedBlock
	for _, b := range blocks {
		if remaining <= 0 {
			break
		}
		take := min(b.remaining, remaining)
		if take <= 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE customer_credit_ledger
			SET consumed_cents = consumed_cents + $1
			WHERE id = $2 AND tenant_id = $3
		`, take, b.id, tenantID); err != nil {
			return 0, 0, nil, fmt.Errorf("update block %s consumed_cents: %w", b.id, err)
		}
		drainedFrom = append(drainedFrom, drainedBlock{BlockID: b.id, TakeCents: take})
		remaining -= take
	}
	return wantDrain - remaining, available, drainedFrom, nil
}

// drainedBlock is one (block, amount) leg of a drain — the attribution
// record stamped into the consuming ledger entry's metadata as
// {"drained_blocks": [...]}. Persisting it is deliberate (2026-07-05
// reassessment): drainPositiveBlocks always computed this list and threw
// it away while the entry's metadata was written as '{}', so every drain
// permanently destroyed the block-level attribution any future
// per-block reversal or commit-burndown reporting needs. The eventual
// reversal-semantics redesign stays deferred; the DATA is not deferrable
// — a drain that happened unrecorded is unrecoverable.
//
// ListGrantSummaries reads this document back on negative adjustment
// entries to report each grant's deducted_cents; keep the key names.
type drainedBlock struct {
	BlockID   string `json:"block_id"`
	TakeCents int64  `json:"take_cents"`
}

// drainMetadataJSON renders the drained-block attribution as the ledger
// entry's metadata document. Empty drain → '{}' (metadata column is NOT NULL).
func drainMetadataJSON(drainedFrom []drainedBlock) []byte {
	if len(drainedFrom) == 0 {
		return []byte("{}")
	}
	doc, err := json.Marshal(map[string]any{"drained_blocks": drainedFrom})
	if err != nil {
		// A map of two scalar-field structs cannot fail to marshal; keep
		// the entry writable regardless — the drain itself must not abort
		// over its audit stamp.
		return []byte("{}")
	}
	return doc
}

// ApplyToInvoiceAtomic debits the customer's credit balance and reduces the
// invoice's amount_due_cents in a SINGLE transaction. Either both writes
// succeed or both are rolled back. This closes the dual-write hole where a
// credit ledger entry could be created but the invoice's denormalized
// amount_due fail to update, leaving the customer double-billed.
//
// Returns the amount deducted (0 if balance is zero or invoice is free). An
// invoice that is not a usage invoice is refused (errs.ErrInvalidState).
// Writes across two tables (customer_credit_ledger + invoices) inside one
// tenant-scoped tx — intentional: the invoice's credit fields are a cache of
// the ledger's source of truth, and they must stay in lockstep.
//
// Only credit in the invoice's currency is drawn (ADR-129). The currency is
// read from the locked invoice row, which no writer changes after insert, so
// no concurrent write can make the drain read a different one.
func (s *PostgresStore) ApplyToInvoiceAtomic(ctx context.Context, tenantID, customerID, invoiceID, invoiceDesc string, invoiceAmountCents int64, at time.Time) (int64, error) {
	if invoiceAmountCents <= 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)

	// ADR-078 global lock order: invoice-row → customer advisory → ledger
	// rows. The invoice row is locked FIRST and its state re-read IN-TX —
	// the caller's invoiceAmountCents is a stale pre-read (the auto-charge
	// sweep or Collect read it on an earlier connection), and before
	// ADR-078 a settle racing this apply silently burned credits into an
	// already-paid invoice (usage entry + credits_applied bump committed
	// while GREATEST capped the due at 0).
	//
	// The same read takes billing_reason and issued_at: billing_reason for the
	// rule below, and a period close's or a cancel's invoice tests grant
	// expiry at its issued_at (see liveAt below).
	var (
		invStatus     string
		invAmountDue  int64
		billingReason sql.NullString
		issuedAt      sql.NullTime
		currency      string
		periodStart   time.Time
		periodEnd     time.Time
		billingTZ     sql.NullString
	)
	// invoices.currency has no CHECK and only the store's insert uppercases
	// it, so the read uppercases too: a stored "eur" must not miss EUR blocks.
	// The zone is the one the invoice's page shows its period in: its own, or
	// the tenant's for an invoice that has none (invoiceDisplayLocCached).
	err = tx.QueryRowContext(ctx, `
		SELECT i.status, i.amount_due_cents, i.billing_reason, i.issued_at, UPPER(i.currency),
			i.billing_period_start, i.billing_period_end,
			COALESCE(NULLIF(i.billing_timezone, ''),
				(SELECT ts.timezone FROM tenant_settings ts WHERE ts.tenant_id = i.tenant_id))
		FROM invoices i
		WHERE i.id = $1 AND i.tenant_id = $2
		FOR UPDATE OF i
	`, invoiceID, tenantID).Scan(&invStatus, &invAmountDue, &billingReason, &issuedAt, &currency,
		&periodStart, &periodEnd, &billingTZ)
	if err == sql.ErrNoRows {
		return 0, fmt.Errorf("apply credits: invoice %s: %w", invoiceID, errs.ErrNotFound)
	}
	if err != nil {
		return 0, fmt.Errorf("apply credits: lock invoice %s: %w", invoiceID, err)
	}
	// Credit pays only a usage invoice (ADR-088's 2026-12-09 amendment): an
	// invoice the operator makes, and a top-up, are paid in money. The callers
	// do not apply credit to any other kind; this refusal under the row lock
	// stops a caller that would.
	if !(domain.Invoice{BillingReason: domain.InvoiceBillingReason(billingReason.String)}).PaidFromCreditOnly() {
		return 0, errs.InvalidState(fmt.Sprintf("credit pays only usage invoices; invoice %s is paid in money", invoiceID))
	}
	switch domain.InvoiceStatus(invStatus) {
	case domain.InvoiceDraft, domain.InvoiceFinalized:
		// Payable. A draft is admitted, but no caller applies credits to
		// one: processAutoCharge and ApplyCreditBalance each act on a
		// finalized invoice.
	default:
		// Paid / voided / uncollectible: nothing to cover — uncollectible
		// lands here since ADR-113 (no charge path admits it, so credit
		// must not drain against it either). Also the caller's
		// pre-read went stale (e.g. the customer settled via checkout while
		// the auto-charge sweep was in flight).
		slog.DebugContext(ctx, "credit apply skipped: invoice no longer payable",
			"invoice_id", invoiceID, "status", invStatus)
		return 0, nil
	}
	if invAmountDue <= 0 {
		return 0, nil
	}

	// Per-customer advisory lock (ADR-078): serializes this drain against
	// grant-path writers (which take the advisory lock but no row locks),
	// making balance_after snapshots and alert crossings well-ordered.
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		tenantID+":"+customerID,
	); err != nil {
		return 0, fmt.Errorf("acquire credit ledger lock: %w", err)
	}

	// Lock the customer's ledger rows to serialize concurrent applications —
	// without this, two simultaneous billing runs on the same customer could
	// each see the full balance and over-deduct.
	//
	// tenant_id included in predicate as defense-in-depth (see AppendEntry).
	if _, err := tx.ExecContext(ctx,
		`SELECT 1 FROM customer_credit_ledger WHERE tenant_id = $1 AND customer_id = $2 FOR UPDATE`,
		tenantID, customerID,
	); err != nil {
		return 0, fmt.Errorf("lock credit ledger: %w", err)
	}

	var currentBalance int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(amount_cents), 0) FROM customer_credit_ledger WHERE tenant_id = $1 AND customer_id = $2 AND currency = $3`,
		tenantID, customerID, currency,
	).Scan(&currentBalance); err != nil {
		return 0, fmt.Errorf("read credit balance: %w", err)
	}

	if currentBalance <= 0 {
		return 0, nil // No credit in the invoice's currency — nothing to write.
	}

	appliedAt := at
	if appliedAt.IsZero() {
		appliedAt = clock.Now(ctx)
	}
	// liveAt is the instant a grant must not yet have expired at to pay this
	// invoice (ADR-071 §2). A period close's or a cancel's invoice uses its
	// issued_at (the period's end, or the cancel), however late it is
	// collected: a close that failed and waited on the retry ladder, a usage
	// draft an earlier release left and the operator finalized later, a crash
	// before the inline collection. The expiry sweep holds such a grant until
	// then (domain.CreditDrawOwedSQL). Only the expiry test moves: the invoice
	// stays stamped at appliedAt (at, or clock.Now(ctx) when at is zero), and
	// the usage entry is dated when it is written (below).
	liveAt := appliedAt
	if issuedAt.Valid && domain.DrawsCreditAsOfIssue(domain.InvoiceBillingReason(billingReason.String)) {
		liveAt = issuedAt.Time
	}

	// FIFO-drain active positive blocks (Orb's credit-block model).
	// drainPositiveBlocks returns the actual drained amount (≤
	// requested) — partial-application (invoice > balance) naturally
	// drains only what's available; the leftover stays due on the
	// invoice, for the customer's next credit purchase. Negative balance was
	// short-circuited above.
	//
	// Cap the drain at the authoritative balance, NOT the sum of blocks'
	// remaining-to-drain. In a clean ledger these are equal: every negative
	// entry (clawback via AdjustAtomic, expiry) attributes to a block by
	// bumping consumed_cents, so block-remaining stays in lockstep with the
	// SUM(amount_cents) balance, and this cap is a no-op. The cap is a loud
	// defensive guard against a *future* path that adds a negative entry
	// WITHOUT attributing it: that drift would leave blocks with more
	// remaining than the balance, and an uncapped drain would write a negative
	// balance_after — silent money corruption. We cap (balance can't go
	// negative) AND warn (the drift is surfaced, never absorbed).
	// Drain against the IN-TX re-read amount_due, never the caller's stale
	// invoiceAmountCents (ADR-078: the pre-read may predate a concurrent
	// settle or credit note).
	drainTarget := min(invAmountDue, currentBalance)
	deduct, drainable, drainedFrom, err := s.drainPositiveBlocks(ctx, tx, tenantID, customerID, currency, drainTarget, liveAt)
	if err != nil {
		return 0, fmt.Errorf("drain credits for invoice: %w", err)
	}
	if drainable != currentBalance {
		// Drift: the positive blocks' total remaining capacity disagrees with
		// the authoritative SUM(amount_cents) balance — a negative entry was
		// not attributed to a block, or a block's expiry is out of sync. The
		// drain above stayed capped at the balance so the ledger can't go
		// negative; surface the drift so it's reconciled, never absorbed.
		slog.WarnContext(ctx, "credit ledger drift: drainable block capacity != balance",
			"customer_id", customerID,
			"currency", currency,
			"balance_cents", currentBalance,
			"drainable_cents", drainable,
		)
	}
	if deduct <= 0 {
		// All drainable "balance" was in expired/exhausted grants.
		return 0, nil
	}

	entryID := postgres.NewID("hc_ccl")
	balanceAfter := currentBalance - deduct
	desc := invoiceDesc
	if p := domain.FormatInclusivePeriod(periodStart, periodEnd, domain.LoadLocationOrUTC(billingTZ.String)); p != "" {
		desc += " for " + p
	}

	// Date the usage entry at ctx's instant (entryDateTx), not at the at
	// argument: for a period close that is the period's end, which would
	// list before credit bought since, at a balance below zero.
	createdAt, err := entryDateTx(ctx, tx, tenantID, customerID, clock.Now(ctx))
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO customer_credit_ledger (id, tenant_id, customer_id, entry_type,
			amount_cents, balance_after, description, invoice_id, metadata, created_at, currency)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
	`, entryID, tenantID, customerID, domain.CreditUsage,
		-deduct, balanceAfter, desc, invoiceID, drainMetadataJSON(drainedFrom), createdAt, currency,
	); err != nil {
		if postgres.IsForeignKeyViolation(err) {
			return 0, fmt.Errorf("customer %q not found", customerID)
		}
		return 0, fmt.Errorf("insert credit usage: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE invoices
		SET amount_due_cents = GREATEST(amount_due_cents - $1, 0),
		    credits_applied_cents = credits_applied_cents + $1,
		    updated_at = $2
		WHERE id = $3 AND tenant_id = $4
	`, deduct, appliedAt, invoiceID, tenantID); err != nil {
		return 0, fmt.Errorf("update invoice amount_due: %w", err)
	}

	// Any amount_due change invalidates an open checkout claim — its Stripe
	// session was minted for the OLD amount, and a customer paying it after
	// this credit overpays (ADR-068). The settle-time sweep expires any
	// superseded row whose Stripe session is still live.
	if _, err := tx.ExecContext(ctx, `
		UPDATE checkout_sessions SET status = 'superseded', updated_at = now()
		WHERE invoice_id = $1 AND tenant_id = $2 AND status = 'open'
	`, invoiceID, tenantID); err != nil {
		return 0, fmt.Errorf("supersede checkout claims on credit apply: %w", err)
	}

	// ADR-078 balance-crossing events (advisory lock held above).
	if err := s.emitBalanceCrossings(ctx, tx, tenantID, customerID, currency, currentBalance, balanceAfter, domain.CreditBalanceUsage); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit credit application: %w", err)
	}
	return deduct, nil
}

// commitGrantState is the funded grant's live drawdown state, read under
// the customer advisory lock + grant row FOR UPDATE — one lock freezes
// every input of the relief cap formula (ADR-080).
type commitGrantState struct {
	GrantID        string
	CustomerID     string
	Currency       string // the grant's own; its retire entries carry it (ADR-129)
	AmountCents    int64  // G
	ConsumedCents  int64  // C
	CNRetiredCents int64  // K — cumulative credits retired by relief CNs
	// Live is whether the grant can still be spent at the instant the
	// caller passed: drainPositiveBlocks' predicate, so credit is live at
	// its expires_at and expired a moment later, swept or not.
	Live bool
	// PendingDraw is the oldest issued invoice still to draw on the grant
	// (domain.CreditDrawPendingInvoiceSQL), nil when there is none.
	PendingDraw *domain.PendingCreditDraw
}

func (g commitGrantState) Remaining() int64 { return g.AmountCents - g.ConsumedCents }

// LockCommitGrantTx locates the commit grant funded by invoiceID and
// returns its state under the ADR-078 lock discipline (customer advisory
// lock, then grant row FOR UPDATE re-read), with Live judged at `at` and
// PendingDraw read in the same statement.
// found=false when the invoice funded no grant; the relief callers treat
// that as corruption, since cash is about to move.
func (s *PostgresStore) LockCommitGrantTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (commitGrantState, bool, error) {
	g, found, err := findCommitGrantTx(ctx, tx, tenantID, invoiceID)
	if err != nil || !found {
		return commitGrantState{}, found, err
	}
	// The advisory lock comes before the row lock: grant-path writers
	// serialize on it, not on row locks.
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		tenantID+":"+g.CustomerID,
	); err != nil {
		return commitGrantState{}, false, fmt.Errorf("acquire credit ledger lock: %w", err)
	}
	// Re-read under the row lock — the pre-lock snapshot is stale by
	// construction (a concurrent drain can bump consumed_cents between
	// the lookup and the lock).
	if err := readCommitGrantStateTx(ctx, tx, commitGrantStateSQL+` FOR UPDATE OF g`, tenantID, at, &g); err != nil {
		return commitGrantState{}, false, err
	}
	return g, true, nil
}

// findCommitGrantTx locates the commit grant invoiceID funded, with no lock.
// At most one row: idx_credit_ledger_commit_fund_dedup.
func findCommitGrantTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string) (commitGrantState, bool, error) {
	var g commitGrantState
	err := tx.QueryRowContext(ctx, `
		SELECT id, customer_id, currency, amount_cents, consumed_cents, cn_retired_cents
		FROM customer_credit_ledger
		WHERE tenant_id = $1 AND source_invoice_id = $2 AND grant_kind = 'commit'
	`, tenantID, invoiceID).Scan(&g.GrantID, &g.CustomerID, &g.Currency, &g.AmountCents, &g.ConsumedCents, &g.CNRetiredCents)
	if err == sql.ErrNoRows {
		return commitGrantState{}, false, nil
	}
	if err != nil {
		return commitGrantState{}, false, fmt.Errorf("find commit grant for invoice %s: %w", invoiceID, err)
	}
	return g, true, nil
}

// commitGrantStateSQL reads a grant's figures, its liveness at $3 and the
// oldest issued invoice still to draw on it. LockCommitGrantTx adds the row
// lock to its end.
var commitGrantStateSQL = `
		SELECT g.amount_cents, g.consumed_cents, g.cn_retired_cents, (g.expires_at IS NULL OR g.expires_at >= $3),
		       d.*
		FROM customer_credit_ledger g
		LEFT JOIN LATERAL (` + domain.CreditDrawPendingInvoiceSQL("g") + `) d ON true
		WHERE g.tenant_id = $1 AND g.id = $2`

// readCommitGrantStateTx runs query, commitGrantStateSQL with or without the
// row lock at its end, for grant g, filling its figures, Live and
// PendingDraw.
func readCommitGrantStateTx(ctx context.Context, tx *sql.Tx, query, tenantID string, at time.Time, g *commitGrantState) error {
	var (
		drawNumber, drawStatus, drawTZ sql.NullString
		drawStart, drawEnd             sql.NullTime
	)
	if err := tx.QueryRowContext(ctx, query, tenantID, g.GrantID, at).Scan(&g.AmountCents, &g.ConsumedCents, &g.CNRetiredCents, &g.Live,
		&drawNumber, &drawStatus, &drawStart, &drawEnd, &drawTZ); err != nil {
		return fmt.Errorf("read commit grant %s: %w", g.GrantID, err)
	}
	if drawStatus.Valid { // NULL only when the lateral join found no invoice
		g.PendingDraw = &domain.PendingCreditDraw{
			InvoiceNumber: drawNumber.String, Status: domain.InvoiceStatus(drawStatus.String),
			PeriodStart: drawStart.Time, PeriodEnd: drawEnd.Time, Timezone: drawTZ.String,
		}
	}
	return nil
}

// ReadTopupGrantAndBalanceTx reads, on tx and with no lock, the grant the
// top-up invoiceID funded and the customer's spendable balance in its
// currency, both at `at` (liveness and the pending draw as in
// LockCommitGrantTx). It is a read for display and the refund's preview, so
// it takes neither the customer's lock nor the row lock and can be a moment
// stale beside a draw; every path that moves the credit reads it under them.
// found=false when the invoice funded no grant.
func (s *PostgresStore) ReadTopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (commitGrantState, int64, bool, error) {
	g, found, err := findCommitGrantTx(ctx, tx, tenantID, invoiceID)
	if err != nil || !found {
		return commitGrantState{}, 0, found, err
	}
	if err := readCommitGrantStateTx(ctx, tx, commitGrantStateSQL, tenantID, at, &g); err != nil {
		return commitGrantState{}, 0, false, err
	}
	spendable, err := s.GetSpendableBalanceTx(ctx, tx, tenantID, g.CustomerID, at)
	if err != nil {
		return commitGrantState{}, 0, false, err
	}
	return g, spendable[g.Currency], true, nil
}

// TopupGrant returns the credit a paid top-up granted: its amount and its
// expiry (nil: never). found is false when the invoice granted none. It is
// a display read for the top-up's Activity, so it takes no lock. Satisfies
// invoice.TopupGrantReader.
func (s *PostgresStore) TopupGrant(ctx context.Context, tenantID, invoiceID string) (amountCents int64, expiresAt *time.Time, found bool, err error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return 0, nil, false, err
	}
	defer postgres.Rollback(tx)

	var expires sql.NullTime
	// At most one row: idx_credit_ledger_commit_fund_dedup.
	err = tx.QueryRowContext(ctx, `
		SELECT amount_cents, expires_at FROM customer_credit_ledger
		WHERE tenant_id = $1 AND source_invoice_id = $2 AND grant_kind = 'commit'
	`, tenantID, invoiceID).Scan(&amountCents, &expires)
	if err == sql.ErrNoRows {
		return 0, nil, false, nil
	}
	if err != nil {
		return 0, nil, false, fmt.Errorf("read the top-up grant of invoice %s: %w", invoiceID, err)
	}
	if expires.Valid {
		t := expires.Time
		expiresAt = &t
	}
	return amountCents, expiresAt, true, nil
}

// retireCommitSliceTx retires exactly `slice` credits from the locked grant
// for a credit note's relief (ADR-080), the one commit-unwind writer: a
// CAS-guarded bump of consumed_cents and of cn_retired_cents (the relief
// anchor K), and ONE negative adjustment ledger entry. Caller holds the locks
// via LockCommitGrantTx.
//
// ListGrantSummaries pairs the entry with its grant by meta "grant_id" and
// recognises it by meta "reason" (commit_refund_retire) to report
// retired_cents, and the balance totals (balanceWriteOffColumns) tell a
// retire from an operator deduction by that reason — the caller must keep
// setting both keys.
func (s *PostgresStore) retireCommitSliceTx(ctx context.Context, tx *sql.Tx, tenantID string, g commitGrantState, slice int64, description string, meta map[string]any) error {
	if slice <= 0 || slice > g.Remaining() {
		return fmt.Errorf("retire slice %d out of range (remaining %d) on grant %s", slice, g.Remaining(), g.GrantID)
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE customer_credit_ledger
		SET consumed_cents = consumed_cents + $1,
		    cn_retired_cents = cn_retired_cents + $1
		WHERE tenant_id = $2 AND id = $3 AND consumed_cents + $1 <= amount_cents
	`, slice, tenantID, g.GrantID)
	if err != nil {
		return fmt.Errorf("retire commit grant %s: %w", g.GrantID, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("retire commit grant %s: rows affected: %w", g.GrantID, err)
	} else if n == 0 {
		// Unreachable after the locked re-read; kept as the structural
		// exactly-once gate so the entry below can never double-append.
		return fmt.Errorf("retire commit grant %s: concurrent drain won the CAS", g.GrantID)
	}

	if _, err := s.appendEntryInTx(ctx, tx, tenantID, domain.CreditLedgerEntry{
		CustomerID:  g.CustomerID,
		EntryType:   domain.CreditAdjustment,
		Currency:    g.Currency,
		AmountCents: -slice,
		Description: description,
		Metadata:    meta,
		CreatedAt:   clock.Now(ctx),
	}, domain.CreditBalanceRefund); err != nil {
		return fmt.Errorf("append commit retirement entry for grant %s: %w", g.GrantID, err)
	}
	return nil
}

// RetireForTopupNoteTx retires exactly `slice` credits from the
// commit grant funded by invoiceID for a credit note on the top-up (ADR-080).
// A missing grant is a LOUD error (cash is about to move against a grant
// that must exist — the top-up's payment funds it in the same tx, so absence
// is corruption), and cn_retired_cents is bumped (the telescoping anchor K
// advances with every note). The ledger entry names the credit note by its
// number, and says the credit was taken back rather than refunded when the
// note records a lost dispute (lostDispute). Returns the post-retire state so
// the caller can surface remaining/K without a re-read.
func (s *PostgresStore) RetireForTopupNoteTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID, creditNoteID, creditNoteNumber string, slice, refundedGrossCents, grossPaidCents int64, lostDispute bool) (commitGrantState, error) {
	g, found, err := s.LockCommitGrantTx(ctx, tx, tenantID, invoiceID, clock.Now(ctx))
	if err != nil {
		return commitGrantState{}, err
	}
	if !found {
		return commitGrantState{}, fmt.Errorf("commit relief: invoice %s has a commit line but no funded grant — its payment funds the grant in the same tx, so this is corrupted state; refusing to move cash", invoiceID)
	}
	if slice > g.Remaining() {
		return commitGrantState{}, fmt.Errorf("%w: %d requested, %d remaining", ErrCommitInsufficientRemaining, slice, g.Remaining())
	}
	description := fmt.Sprintf("Refunded by credit note %s — %s of bought credit", creditNoteNumber, activity.FormatMoney(activity.Money{Cents: slice, Currency: g.Currency}))
	if lostDispute {
		description = fmt.Sprintf("Taken back by credit note %s after a lost dispute — %s of bought credit", creditNoteNumber, activity.FormatMoney(activity.Money{Cents: slice, Currency: g.Currency}))
	}
	if err := s.retireCommitSliceTx(ctx, tx, tenantID, g, slice, description,
		map[string]any{
			"reason":               "commit_refund_retire",
			"grant_id":             g.GrantID,
			"funding_invoice_id":   invoiceID,
			"credit_note_id":       creditNoteID,
			"refunded_gross_cents": refundedGrossCents,
			"gross_paid_cents":     grossPaidCents,
			"granted_cents":        g.AmountCents,
		},
	); err != nil {
		return commitGrantState{}, err
	}
	g.ConsumedCents += slice
	g.CNRetiredCents += slice

	// credit.commit_retired rides the SAME tx (ADR-040 outbox) — the
	// entitlement consumer that tracks commit burndown must see every
	// relief exactly-once with the state change.
	if s.outbox != nil {
		// The balance in the grant's currency after the retire, and the
		// retire's own figures beside it (ADR-131).
		data, err := balanceEventDataTx(ctx, tx, tenantID, g.CustomerID, g.Currency, map[string]any{
			"grant_id":              g.GrantID,
			"funding_invoice_id":    invoiceID,
			"credit_note_id":        creditNoteID,
			"retired_cents":         slice,
			"refunded_gross_cents":  refundedGrossCents,
			"remaining_after_cents": g.Remaining(),
		})
		if err != nil {
			return commitGrantState{}, err
		}
		if _, err := s.outbox.Enqueue(ctx, tx, tenantID, domain.EventCreditCommitRetired, data); err != nil {
			return commitGrantState{}, fmt.Errorf("enqueue credit.commit_retired: %w", err)
		}
	}
	return g, nil
}

// ErrCommitInsufficientRemaining is returned when a relief requests more
// credits than the grant has remaining (a drawdown may have raced the
// operator's read). The caller surfaces the LIVE remaining so the operator
// re-decides — never a silent clamp of an approved money document.
var ErrCommitInsufficientRemaining = errors.New("commit grant has insufficient remaining credits")

// balanceWriteOffColumns are the CreditBalance totals that take credit away
// without an invoice using it: expiry, commit retires and operator
// deductions. With usage they cover every negative entry the ledger has
// (usage, expiry, adjustment — retire or deduction), so
// total_granted = total_used + total_expired + total_retired +
// total_deducted + balance. Retires are adjustments recognised by the
// reason retireCommitSliceTx writes; every other negative adjustment is a
// deduction (AdjustAtomicAudited is the only other writer of one). That
// reason, commit_refund_retire, is stored in ledger rows already written and
// read here and by the grants summary, so it keeps its name though the code
// now says "top-up note".
const balanceWriteOffColumns = `COALESCE(SUM(CASE WHEN entry_type = 'expiry' THEN ABS(amount_cents) ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN entry_type = 'adjustment' AND amount_cents < 0
			                   AND metadata->>'reason' = 'commit_refund_retire'
			              THEN ABS(amount_cents) ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN entry_type = 'adjustment' AND amount_cents < 0
			                   AND COALESCE(metadata->>'reason', '') <> 'commit_refund_retire'
			              THEN ABS(amount_cents) ELSE 0 END), 0)`

// restoredCentsSQL is what a return row (ADR-132) restored to the blocks the
// invoice drew from: metadata restored_cents, 0 on every other row.
const restoredCentsSQL = `CASE WHEN entry_type = 'grant' THEN COALESCE((metadata->>'restored_cents')::bigint, 0) ELSE 0 END`

// balanceGrantedUsedColumns are total_granted and total_used. A return row's
// restored part is not new credit and the draw it undoes is not use, so it
// comes off both (ADR-132): the totals then match ListGrantSummaries, and
// total_granted = total_used + total_expired + total_retired +
// total_deducted + balance still holds.
const balanceGrantedUsedColumns = `COALESCE(SUM(CASE WHEN amount_cents > 0 THEN amount_cents - ` + restoredCentsSQL + ` ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN entry_type = 'usage' THEN ABS(amount_cents) ELSE 0 END), 0) - COALESCE(SUM(` + restoredCentsSQL + `), 0)`

// GetBalance returns the customer's balances, one per currency the ledger
// holds (ADR-129), ordered by currency. An empty ledger returns none.
func (s *PostgresStore) GetBalance(ctx context.Context, tenantID, customerID string) ([]domain.CreditBalance, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	return balancesTx(ctx, tx, tenantID, customerID, "")
}

// balancesTx reads the customer's balances on tx, one per currency, or only
// the one in currency when it is set. GET /v1/credits/balance and the
// credit.* webhooks (ADR-131) read through it, so the two show the same
// figures.
func balancesTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, currency string) ([]domain.CreditBalance, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT
			currency,
			COALESCE(SUM(amount_cents), 0),
			`+balanceGrantedUsedColumns+`,
			`+balanceWriteOffColumns+`
		FROM customer_credit_ledger WHERE tenant_id = $1 AND customer_id = $2
			AND ($3 = '' OR currency = $3)
		GROUP BY currency
		ORDER BY currency
	`, tenantID, customerID, currency)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := []domain.CreditBalance{}
	for rows.Next() {
		b := domain.CreditBalance{CustomerID: customerID}
		if err := rows.Scan(&b.Currency, &b.BalanceCents, &b.TotalGranted, &b.TotalUsed, &b.TotalExpired, &b.TotalRetired, &b.TotalDeducted); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// balanceEventDataTx is the data of a credit.* event (ADR-131): the
// customer's balance in currency as this transaction leaves it, plus the
// event's extras.
func balanceEventDataTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, currency string, extra map[string]any) (map[string]any, error) {
	bs, err := balancesTx(ctx, tx, tenantID, customerID, currency)
	if err != nil {
		return nil, fmt.Errorf("read the %s balance for the webhook: %w", currency, err)
	}
	if len(bs) != 1 {
		return nil, fmt.Errorf("read the %s balance for the webhook: %d rows, want 1", currency, len(bs))
	}
	return domain.CreditBalanceWebhookData(bs[0], extra), nil
}

// BalanceLowDataTx is credit.balance_low's data, read on tx, for a crossing of
// the live figure (gate.Warner): the balance in currency as the API returns
// it, extra, and the reason. The reason is why the figure fell since `since`:
// refund when a refund took credit back, so a receiver that skips it never
// buys that credit back; otherwise usage when the customer sent any, since
// they still need credit; otherwise expiry, then adjustment. With none of them
// it is usage, which moves only the figure until an invoice draws it.
func (s *PostgresStore) BalanceLowDataTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, currency string, since time.Time, extra map[string]any) (map[string]any, error) {
	// rank is the reason's place in reasons, 0 when there is none.
	// commit_refund_retire marks a credit note's take-back
	// (retireCommitSliceTx). A grant past its expires_at with credit left is
	// an expiry the sweep has not written yet, which the figure already
	// leaves out (spendableSQL).
	reasons := []domain.CreditBalanceReason{domain.CreditBalanceUsage, domain.CreditBalanceRefund, domain.CreditBalanceUsage, domain.CreditBalanceExpiry, domain.CreditBalanceAdjustment}
	var rank int
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MIN(rank), 0) FROM (
			SELECT CASE
				WHEN metadata->>'reason' = 'commit_refund_retire' THEN 1
				WHEN entry_type = 'expiry' THEN 3
				WHEN entry_type = 'adjustment' THEN 4 END AS rank
			FROM customer_credit_ledger
			WHERE tenant_id = $1 AND customer_id = $2 AND currency = $3 AND created_at > $4 AND amount_cents < 0
			UNION ALL
			(SELECT 2 FROM usage_events WHERE tenant_id = $1 AND customer_id = $2 AND "timestamp" > $4 LIMIT 1)
			UNION ALL
			SELECT 3 FROM customer_credit_ledger
			WHERE tenant_id = $1 AND customer_id = $2 AND currency = $3 AND entry_type = 'grant'
			  AND consumed_cents < amount_cents AND expires_at > $4 AND expires_at < $5) falls`,
		tenantID, customerID, currency, since, clock.Now(ctx),
	).Scan(&rank); err != nil {
		return nil, fmt.Errorf("read why the %s balance fell: %w", currency, err)
	}
	data := map[string]any{"reason": string(reasons[rank])}
	for k, v := range extra {
		data[k] = v
	}
	return balanceEventDataTx(ctx, tx, tenantID, customerID, currency, data)
}

// GetSpendableBalanceTx is the credit a draw at `at` could use, per currency,
// on the caller's tx, so a writer holding the customer's credit lock reads the
// balance it is about to change. It is the ledger sum, less what is left of
// every positive block already past its expires_at. Such a block stays in the
// sum until the expiry sweep writes its expiry entry, but drainPositiveBlocks
// skips it (it takes expires_at >= now), so an invoice issued in between draws
// nothing from it. The expired predicate is the exact complement of the
// drain's liveness predicate; keep the two in step. One statement, so the sum
// and the expired part are the same snapshot. A currency the ledger does not
// hold is absent from the map.
func (s *PostgresStore) GetSpendableBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string, at time.Time) (map[string]int64, error) {
	return currencyCentsTx(ctx, tx, spendableSQL, tenantID, customerID, at)
}

// GetSpendableCredit is, per currency, GetSpendableBalanceTx's balance and
// what the customer's invoices still have to draw (domain.CustomerDrawsPendingSQL).
// Between a period's close and its draw the period's usage is billed and its
// credit still in the balance. One statement, so both are of one instant. A
// currency with a waiting invoice and no ledger entry has a zero balance.
func (s *PostgresStore) GetSpendableCredit(ctx context.Context, tenantID, customerID string, at time.Time) (map[string]domain.SpendableCredit, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT currency, SUM(spendable)::bigint, SUM(waiting)::bigint FROM (
			SELECT currency, cents, 0 FROM (`+spendableSQL+`) spendable (currency, cents)
			UNION ALL
			SELECT UPPER(i.currency), 0, i.amount_due_cents
			  FROM `+domain.CustomerDrawsPendingSQL("$1::text", "$2::text")+`
		) x (currency, spendable, waiting) GROUP BY currency`, tenantID, customerID, at)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]domain.SpendableCredit{}
	for rows.Next() {
		var c string
		var sc domain.SpendableCredit
		if err := rows.Scan(&c, &sc.BalanceCents, &sc.WaitingForCreditCents); err != nil {
			return nil, err
		}
		out[c] = sc
	}
	return out, rows.Err()
}

// spendableSQL: see GetSpendableBalanceTx. $1 is the tenant, $2 the customer, $3
// the instant.
const spendableSQL = `
		SELECT currency,
		       COALESCE(SUM(amount_cents), 0)
		     - COALESCE(SUM(CASE
		           WHEN amount_cents > 0
		            AND consumed_cents < amount_cents
		            AND expires_at IS NOT NULL AND expires_at < $3
		           THEN amount_cents - consumed_cents
		           ELSE 0
		       END), 0)
		FROM customer_credit_ledger WHERE tenant_id = $1 AND customer_id = $2
		GROUP BY currency`

// currencyCentsTx reads rows of a currency and cents.
func currencyCentsTx(ctx context.Context, tx *sql.Tx, query string, args ...any) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var c string
		var cents int64
		if err := rows.Scan(&c, &cents); err != nil {
			return nil, err
		}
		out[c] = cents
	}
	return out, rows.Err()
}

// ListBalances returns one page of the rows, one per (customer, currency)
// the tenant's ledger holds (ADR-129), largest balance first, and how many
// rows match. filter "" lists every row; otherwise only the rows
// balanceFilterSQL picks.
func (s *PostgresStore) ListBalances(ctx context.Context, tenantID string, filter domain.CreditBalanceFilter, limit, offset int) ([]domain.CreditBalance, int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	having := balanceFilterSQL(filter)

	var total int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT 1 FROM customer_credit_ledger WHERE tenant_id = $1 GROUP BY customer_id, currency`+having+`
		) pairs`, tenantID).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT
			customer_id,
			currency,
			SUM(amount_cents) AS balance_cents,
			`+balanceGrantedUsedColumns+`,
			`+balanceWriteOffColumns+`
		FROM customer_credit_ledger
		WHERE tenant_id = $1
		GROUP BY customer_id, currency`+having+`
		ORDER BY balance_cents DESC, customer_id, currency
		LIMIT $2 OFFSET $3
	`, tenantID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var balances []domain.CreditBalance
	for rows.Next() {
		var b domain.CreditBalance
		if err := rows.Scan(&b.CustomerID, &b.Currency, &b.BalanceCents, &b.TotalGranted, &b.TotalUsed, &b.TotalExpired, &b.TotalRetired, &b.TotalDeducted); err != nil {
			return nil, 0, err
		}
		balances = append(balances, b)
	}
	return balances, total, rows.Err()
}

// balanceFilterSQL is the HAVING clause for f over the ledger grouped by
// customer and currency, or "" for no filter. A filter lists the balances
// that need the operator, so it leaves out archived customers. The low
// threshold is one number, read in each currency's own minor unit; while it
// is unset the comparison is with NULL and no balance is low.
func balanceFilterSQL(f domain.CreditBalanceFilter) string {
	const activeCustomer = `EXISTS (
		SELECT 1 FROM customers c
		WHERE c.id = customer_credit_ledger.customer_id AND c.status = 'active')`
	switch f {
	case domain.CreditBalanceOut:
		return ` HAVING SUM(amount_cents) <= 0 AND ` + activeCustomer
	case domain.CreditBalanceLow:
		return ` HAVING SUM(amount_cents) > 0 AND SUM(amount_cents) < (
			SELECT credit_balance_low_threshold_cents FROM tenant_settings
			WHERE tenant_id = $1) AND ` + activeCustomer
	}
	return ""
}

// ListExpiredGrants lists the grants past their expiry, for the cron path.
//
// A grant that a period close, or a period close's or a cancel's invoice,
// still draws on is not listed
// (domain.CreditDrawOwedSQL, ADR-071 §2): a close that fails and waits on the
// retry ladder, a usage draft an earlier release left and the operator
// finalizes later, or a cancel's final invoice whose collect failed, still
// pays with the credit that was live when its usage ended.
func (s *PostgresStore) ListExpiredGrants(ctx context.Context) ([]domain.CreditLedgerEntry, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// This is candidate DISCOVERY only — ExpireGrantAtomic re-reads and
	// gates under the row lock, so a stale row here is harmless (it
	// no-ops). `consumed_cents < amount_cents` is the single exclusion:
	// retirement flips consumed_cents to amount_cents, which both
	// removes the grant from this list AND from drainPositiveBlocks
	// (migration 0127 retro-retired grants expired before the flip
	// existed). The pre-0127 description-LIKE NOT EXISTS dedup is gone —
	// it was operator-visible display copy doubling as an idempotency
	// key, and it was check-then-act across transactions anyway.
	rows, err := tx.QueryContext(ctx, `
		SELECT g.id, g.tenant_id, g.customer_id, g.amount_cents, g.consumed_cents, g.expires_at
		FROM customer_credit_ledger g
		WHERE g.entry_type = 'grant'
		  AND g.expires_at IS NOT NULL
		  AND g.expires_at < NOW()
		  AND g.livemode = $1
		  AND g.consumed_cents < g.amount_cents
		  AND NOT `+domain.CreditDrawOwedSQL("g")+`
	`, live)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var entries []domain.CreditLedgerEntry
	for rows.Next() {
		var e domain.CreditLedgerEntry
		if err := rows.Scan(&e.ID, &e.TenantID, &e.CustomerID, &e.AmountCents, &e.ConsumedCents, &e.ExpiresAt); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (s *PostgresStore) ListEntries(ctx context.Context, filter ListFilter) ([]domain.CreditLedgerEntry, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// Default 50, clamp to 100 — no-silent-fallbacks principle.
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}

	// Chronological running balance via SUM(amount_cents) OVER window.
	// The stored balance_after column reflects the SUM at INSERTION
	// time — which diverges from "balance as of this row's date" when
	// rows are inserted out of chronological order (an expiry row is
	// stamped at its grant's expires_at, so it can land AFTER newer
	// rows). Without this override, the UI's Balance column reads as
	// gibberish for any customer who has had such an expiry. Industry
	// parity (Stripe / Lago / Orb): credit timelines show the chronological
	// running balance, not insertion-order snapshots.
	//
	// Window is computed over the FULL customer ledger (no entry_type
	// or invoice_id filter inside the window) so the running balance
	// stays correct even when the operator filters the view to
	// "usage only" or one invoice — they still see "balance after
	// this row's chronological moment" rather than "balance after
	// this row's row-order moment." It is partitioned by currency: a
	// row's balance is the balance in its own currency (ADR-129).
	//
	// CTE pattern: compute running balance over all rows, THEN apply
	// filter + sort + pagination on the outer query.
	query := `WITH ledger AS (
		SELECT id, tenant_id, customer_id, entry_type, currency, amount_cents,
			SUM(amount_cents) OVER (
				PARTITION BY tenant_id, customer_id, currency
				ORDER BY created_at, id
				ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW
			) AS running_balance,
			description, invoice_id, expires_at, metadata, created_at,
			consumed_cents - ` + restoredCentsSQL + ` AS consumed_cents, grant_kind, source_invoice_id
		FROM customer_credit_ledger
		WHERE tenant_id = $1 AND customer_id = $2
	)
	SELECT id, tenant_id, customer_id, entry_type, currency, amount_cents,
		running_balance AS balance_after,
		description, COALESCE(invoice_id,''), expires_at, metadata, created_at,
		consumed_cents, COALESCE(grant_kind,''), COALESCE(source_invoice_id,'')
	FROM ledger WHERE 1=1`
	args := []any{filter.TenantID, filter.CustomerID}
	idx := 3

	if filter.InvoiceID != "" {
		query += fmt.Sprintf(" AND invoice_id = $%d", idx)
		args = append(args, filter.InvoiceID)
		idx++
	}
	if filter.EntryType != "" {
		query += fmt.Sprintf(" AND entry_type = $%d", idx)
		args = append(args, filter.EntryType)
		idx++
	}

	orderBy, err := creditEntryOrderBy(filter.Sort, filter.SortDir)
	if err != nil {
		return nil, err
	}
	query += fmt.Sprintf(" ORDER BY %s LIMIT $%d OFFSET $%d", orderBy, idx, idx+1)
	args = append(args, limit, filter.Offset)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var entries []domain.CreditLedgerEntry
	for rows.Next() {
		var e domain.CreditLedgerEntry
		var metaJSON []byte
		if err := rows.Scan(&e.ID, &e.TenantID, &e.CustomerID, &e.EntryType, &e.Currency,
			&e.AmountCents, &e.BalanceAfter, &e.Description, &e.InvoiceID,
			&e.ExpiresAt, &metaJSON, &e.CreatedAt,
			&e.ConsumedCents, (*string)(&e.GrantKind), &e.SourceInvoiceID); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(metaJSON, &e.Metadata)
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// InvoiceCreditsTx adds up the invoice's usage rows and credit-note grants
// per currency in one query on the caller's tx. No LIMIT: a sum over one page
// of the ledger hands back too little (#1404 fixed the same shape for credit
// notes). A sum past int64 fails the cast instead of wrapping.
func (s *PostgresStore) InvoiceCreditsTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, invoiceID string) ([]InvoiceCredits, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT currency,
		    COALESCE(-SUM(amount_cents) FILTER (WHERE entry_type = $4), 0)::bigint,
		    COALESCE(SUM(amount_cents) FILTER (WHERE entry_type = $5), 0)::bigint
		FROM customer_credit_ledger
		WHERE tenant_id = $1 AND customer_id = $2 AND invoice_id = $3
		  AND (entry_type = $4 OR (entry_type = $5 AND source_credit_note_id IS NOT NULL))
		GROUP BY currency
		ORDER BY currency
	`, tenantID, customerID, invoiceID, domain.CreditUsage, domain.CreditGrant)
	if err != nil {
		return nil, fmt.Errorf("sum the credits on invoice %s: %w", invoiceID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []InvoiceCredits
	for rows.Next() {
		var c InvoiceCredits
		if err := rows.Scan(&c.Currency, &c.UsedCents, &c.ReturnedCents); err != nil {
			return nil, fmt.Errorf("sum the credits on invoice %s: %w", invoiceID, err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sum the credits on invoice %s: %w", invoiceID, err)
	}
	return out, nil
}

// CountEntries is ListEntries' total-row twin: same filter arms, no
// limit/offset/sort. Powers honest pagination + the complete-CSV export
// on the credits page (pre-fix the UI paginated, filtered, and exported
// a silently-capped 50-row slice as if it were the whole ledger).
func (s *PostgresStore) CountEntries(ctx context.Context, filter ListFilter) (int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)

	query := `SELECT COUNT(*) FROM customer_credit_ledger WHERE tenant_id = $1 AND customer_id = $2`
	args := []any{filter.TenantID, filter.CustomerID}
	idx := 3
	if filter.InvoiceID != "" {
		query += fmt.Sprintf(" AND invoice_id = $%d", idx)
		args = append(args, filter.InvoiceID)
		idx++
	}
	if filter.EntryType != "" {
		query += fmt.Sprintf(" AND entry_type = $%d", idx)
		args = append(args, filter.EntryType)
	}
	var n int
	err = tx.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

// creditEntrySort is the credit ledger list's ?sort keys, created_at first
// (the default). The handler refuses any other key or dir with a 422
// (listorder).
var creditEntrySort = listorder.New(
	listorder.Key{Name: "created_at", Column: "created_at"},
	listorder.Key{Name: "amount_cents", Column: "amount_cents"},
	listorder.Key{Name: "amount", Column: "amount_cents"},
	listorder.Key{Name: "entry_type", Column: "entry_type"},
	listorder.Key{Name: "expires_at", Column: "expires_at"},
)

// creditEntryOrderBy returns the ORDER BY clause for the ledger list, with
// an id tie-break in the same direction.
func creditEntryOrderBy(sort, dir string) (string, error) {
	return creditEntrySort.OrderBy(sort, dir, "id")
}

// GrantSummary is one positive credit block with its live drawdown state —
// the per-grant burndown row finance asks for ("how much of the $50k
// commit is drawn, when does it expire?"). remaining = amount - consumed;
// consumed is bumped by every drain (drawdown, clawback, expiry, commit
// retire), so this is the same arithmetic the drain order runs on.
//
// consumed alone cannot tell "applied to invoices" from the two write-offs
// that also bump it, so each is reported on its own:
//   - ExpiredCents: what the expiry sweep (ExpireGrantAtomic) wrote off —
//     it sets consumed = amount.
//   - RetiredCents: what a commit unwind took back — the slices retired by
//     a credit note's relief (retireCommitSliceTx, ADR-080).
//   - DeductedCents: what an operator deduction (a negative adjustment,
//     AdjustAtomicAudited) drew from this block.
//
// Used credit — what invoices drew — is consumed - expired - retired -
// deducted. Credit an invoice drew and a void or credit note handed back
// (ADR-132) is no longer counted as used: it is back on the block it came
// from, which shows it as remaining again (or as expired, when the block
// was past its expiry).
type GrantSummary struct {
	ID              string     `json:"id"`
	EntryType       string     `json:"entry_type"`
	Currency        string     `json:"currency"`
	GrantKind       string     `json:"grant_kind,omitempty"`
	Description     string     `json:"description"`
	AmountCents     int64      `json:"amount_cents"`
	ConsumedCents   int64      `json:"consumed_cents"`
	RemainingCents  int64      `json:"remaining_cents"`
	ExpiredCents    int64      `json:"expired_cents"`
	RetiredCents    int64      `json:"retired_cents"`
	DeductedCents   int64      `json:"deducted_cents"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	SourceInvoiceID string     `json:"source_invoice_id,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

// ListGrantSummaries returns the customer's positive blocks (grants +
// positive adjustments + reversals) with per-block remaining, newest
// first. Exhausted blocks are included when includeExhausted (history
// view); live-only otherwise. Expired-but-unswept blocks report their
// remaining honestly — the expiry sweep will retire them. A return row
// (ADR-132) is reported for its unattributed rest only; what it restored
// shows on the blocks it went back to.
func (s *PostgresStore) ListGrantSummaries(ctx context.Context, tenantID, customerID string, includeExhausted bool) ([]GrantSummary, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	exhausted := ""
	if !includeExhausted {
		exhausted = " AND g.consumed_cents < g.amount_cents"
	}
	// A return row (a void or a credit note handing back drawn credit,
	// ADR-132) carries the part it restored to the blocks the invoice drew
	// from as consumed_cents, and as metadata restored_cents. That part is
	// spendable on those blocks and reported there, so it is taken off the
	// row's amount and consumed here: the row is a block only for its
	// unattributed rest, and a row with none is not a block at all. Without
	// this the restored part would read as used on the return row.
	// expired_cents, retired_cents and deducted_cents come from the entries
	// that bump a grant's consumed_cents without an invoice using the credit,
	// paired with their grant in one grouped pass over this customer's
	// ledger:
	//   - expiry entries by the exact description ExpireGrantAtomic writes
	//     ('Expired grant ' || grant id), the same pairing hardcount-doctor and
	//     migration 0127 use. ExpireGrantAtomic is the only writer of expiry
	//     entries, so the pairing is exact.
	//   - commit retire entries by metadata grant_id. retireCommitSliceTx is
	//     their only writer (the relief leg) and writes grant_id and reason on
	//     every one.
	//   - operator deductions (AdjustAtomicAudited's negative adjustments)
	//     by the drained_blocks metadata drainPositiveBlocks records, one
	//     {block_id, take_cents} per grant it drew from. Deductions written
	//     before that metadata existed (2026-07-05) carry '{}' and cannot be
	//     paired, so on such a grant their part still reads as used.
	// Usage entries also carry drained_blocks; the entry_type filter keeps
	// them out — they are what "used" means.
	rows, err := tx.QueryContext(ctx, `
		SELECT g.id, g.entry_type, g.currency, COALESCE(g.grant_kind,''), g.description,
			g.amount_cents - r.restored, g.consumed_cents - r.restored,
			COALESCE(w.expired_cents, 0), COALESCE(w.retired_cents, 0), COALESCE(w.deducted_cents, 0),
			g.expires_at, COALESCE(g.source_invoice_id,''), g.created_at
		FROM customer_credit_ledger g
		CROSS JOIN LATERAL (SELECT COALESCE((g.metadata->>'restored_cents')::bigint, 0) AS restored) r
		LEFT JOIN (
			SELECT o.grant_id,
				SUM(o.cents) FILTER (WHERE o.kind = 'expired') AS expired_cents,
				SUM(o.cents) FILTER (WHERE o.kind = 'retired') AS retired_cents,
				SUM(o.cents) FILTER (WHERE o.kind = 'deducted') AS deducted_cents
			FROM (
				SELECT substring(e.description FROM 15) AS grant_id, 'expired' AS kind, -e.amount_cents AS cents
				FROM customer_credit_ledger e
				WHERE e.tenant_id = $2 AND e.customer_id = $1
				  AND e.entry_type = 'expiry' AND e.description LIKE 'Expired grant %'
				UNION ALL
				SELECT e.metadata->>'grant_id', 'retired', -e.amount_cents
				FROM customer_credit_ledger e
				WHERE e.tenant_id = $2 AND e.customer_id = $1
				  AND e.entry_type = 'adjustment'
				  AND e.metadata->>'reason' = 'commit_refund_retire'
				UNION ALL
				SELECT d.value->>'block_id', 'deducted', (d.value->>'take_cents')::bigint
				FROM customer_credit_ledger e
				CROSS JOIN LATERAL jsonb_array_elements(
					CASE WHEN jsonb_typeof(e.metadata->'drained_blocks') = 'array'
					     THEN e.metadata->'drained_blocks' ELSE '[]'::jsonb END) AS d(value)
				WHERE e.tenant_id = $2 AND e.customer_id = $1
				  AND e.entry_type = 'adjustment' AND e.amount_cents < 0
				  AND COALESCE(e.metadata->>'reason', '') <> 'commit_refund_retire'
			) o
			GROUP BY o.grant_id
		) w ON w.grant_id = g.id
		WHERE g.tenant_id = $2 AND g.customer_id = $1 AND g.amount_cents > r.restored`+exhausted+`
		ORDER BY g.created_at DESC, g.id DESC`, customerID, tenantID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []GrantSummary
	for rows.Next() {
		var g GrantSummary
		if err := rows.Scan(&g.ID, &g.EntryType, &g.Currency, &g.GrantKind, &g.Description,
			&g.AmountCents, &g.ConsumedCents, &g.ExpiredCents, &g.RetiredCents, &g.DeductedCents, &g.ExpiresAt, &g.SourceInvoiceID, &g.CreatedAt); err != nil {
			return nil, err
		}
		g.RemainingCents = g.AmountCents - g.ConsumedCents
		out = append(out, g)
	}
	return out, rows.Err()
}

// checkSameSourceAmount looks for an existing entry with the same dedup key as
// entry — the keys of the ledger's partial unique indexes — and refuses
// with a mismatch error when its amount or its currency differs
// (ADR-129: the same source in another currency is a different computation,
// not a replay). A matching amount and currency, or no existing entry, returns
// nil: the INSERT then either succeeds or hits the index and reports the usual
// "already exists". entry.Currency is already uppercase here.
func checkSameSourceAmount(ctx context.Context, tx *sql.Tx, tenantID string, entry domain.CreditLedgerEntry) error {
	var (
		where string
		args  []any
	)
	switch {
	case entry.SourceCreditNoteID != "":
		where, args = "source_credit_note_id = $2", []any{tenantID, entry.SourceCreditNoteID}
	case entry.SourceInvoiceReversalID != "":
		where, args = "source_invoice_reversal_id = $2", []any{tenantID, entry.SourceInvoiceReversalID}
	case entry.SourceInvoiceID != "" && entry.GrantKind == domain.GrantKindCommit:
		where, args = "source_invoice_id = $2 AND grant_kind = 'commit'", []any{tenantID, entry.SourceInvoiceID}
	default:
		return nil
	}
	var (
		existing         int64
		existingCurrency string
	)
	err := tx.QueryRowContext(ctx, `SELECT amount_cents, currency FROM customer_credit_ledger WHERE tenant_id = $1 AND `+where+` LIMIT 1`, args...).Scan(&existing, &existingCurrency)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check existing credit entry for this source: %w", err)
	}
	if existing == entry.AmountCents && existingCurrency == entry.Currency {
		return nil
	}
	slog.ErrorContext(ctx, "credit ledger: a second entry for the same source with a DIFFERENT amount or currency — refusing; one of the two computations is wrong",
		"tenant_id", tenantID, "customer_id", entry.CustomerID,
		"existing_amount_cents", existing, "existing_currency", existingCurrency,
		"new_amount_cents", entry.AmountCents, "new_currency", entry.Currency,
		"source_credit_note_id", entry.SourceCreditNoteID, "source_invoice_reversal_id", entry.SourceInvoiceReversalID,
		"source_invoice_id", entry.SourceInvoiceID)
	return errs.InvalidState(fmt.Sprintf("a credit entry for this source already exists with a different amount or currency (%d %s, now %d %s)",
		existing, existingCurrency, entry.AmountCents, entry.Currency)).
		WithCode("credit_source_amount_mismatch")
}
