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
	// beforeRestore is a test hook. ReturnCreditTx calls it, when set, after
	// it reads the blocks and before it changes the first one.
	beforeRestore func(ctx context.Context, tx *sql.Tx)
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

// OutboxEnqueuer queues a webhook event in the caller's tx, so the event is
// sent only if the balance change is saved (ADR-040).
type OutboxEnqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// SetOutboxEnqueuer sets where the credit.* events are queued. With none, as
// in unit tests, no event is queued; wired.Must stops the server from starting
// that way.
func (s *PostgresStore) SetOutboxEnqueuer(o OutboxEnqueuer) { s.outbox = o }

// emitBalanceCrossings queues a webhook event when a write takes the balance
// in its currency across zero: credit.balance_depleted going down,
// credit.balance_recovered going up (ADR-078). before and after are the
// balances around the write.
//
// The caller holds the customer's credit lock, so a customer's events are
// queued in the order the balance changed.
//
// An expired grant counts in the balance until the expiry sweep writes it off,
// so the depleted event waits for the sweep. credit.balance_low follows the
// live balance instead, and gate.Warner sends it.
//
// reason is why the balance fell, and goes in the depleted event. The caller
// gives it, because an adjustment entry can be an operator's deduction or a
// credit note taking credit back.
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

func (s *PostgresStore) AppendEntryTx(ctx context.Context, tx *sql.Tx, tenantID string, entry domain.CreditLedgerEntry) (domain.CreditLedgerEntry, error) {
	return s.appendEntryInTx(ctx, tx, tenantID, entry, domain.CreditBalanceAdjustment)
}

// LockCustomerCreditTx takes the customer's credit lock on tx: an advisory
// lock on the tenant and customer, held until tx ends. It is the one lock
// that orders the writes to customer_credit_ledger, so every write keeps
// this rule:
//   - it runs under this lock, taken within the exported function that
//     reaches the write, on the tx it writes on, for the customer of the
//     rows it writes;
//   - every ledger figure it uses is read after the lock;
//   - its other inputs are the caller's, or frozen by a lock of their own,
//     such as the invoice row a drain locks first;
//   - a row's columns that no write changes, such as its id, customer and
//     currency, may be read before the lock, to find the customer.
//
// Otherwise two writers could read the same balance or block and both write
// from it: two deductions could both pass the balance check, two drains
// could draw the same credit. The reads after the lock see every earlier
// holder's commit because each transaction runs at READ COMMITTED
// (postgres.DB.BeginTx). The lock is re-entrant: a second take in the same
// tx is free. TestLedgerWriters_TakeTheCreditLock (internal/arch) lists the
// functions whose SQL writes the ledger.
func (s *PostgresStore) LockCustomerCreditTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string) error {
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		tenantID+":"+customerID,
	); err != nil {
		return fmt.Errorf("acquire credit ledger lock: %w", err)
	}
	return nil
}

// appendEntryInTx inserts one ledger entry on tx and queues the balance events
// it causes. reason is why the balance fell, if it did. The exported appends
// write only grants, which raise it, so the reason they pass is never sent.
func (s *PostgresStore) appendEntryInTx(ctx context.Context, tx *sql.Tx, tenantID string, entry domain.CreditLedgerEntry, reason domain.CreditBalanceReason) (domain.CreditLedgerEntry, error) {
	out, before, err := s.insertEntryInTx(ctx, tx, tenantID, entry)
	if err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	if err := s.emitBalanceCrossings(ctx, tx, tenantID, out.CustomerID, out.Currency, before, out.BalanceAfter, reason); err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	return out, nil
}

// insertEntryInTx inserts one ledger entry and returns it with the balance
// before it, in its currency. It queues no balance event: a writer that makes
// several entries as one change, such as a credit return, queues the events
// once, for the net change.
//
// entry.ConsumedCents is saved as given. Only a return's entry sets it, to its
// whole amount: that credit is back on other blocks, so the entry itself must
// have none left to spend.
func (s *PostgresStore) insertEntryInTx(ctx context.Context, tx *sql.Tx, tenantID string, entry domain.CreditLedgerEntry) (domain.CreditLedgerEntry, int64, error) {
	// Every entry has a currency, in capitals (ADR-129). A missing one is a
	// bug in the caller, so the error is plain, not a 4xx.
	entry.Currency = strings.ToUpper(strings.TrimSpace(entry.Currency))
	if entry.Currency == "" {
		return domain.CreditLedgerEntry{}, 0, fmt.Errorf("credit ledger entry for customer %s has no currency", entry.CustomerID)
	}
	if entry.ConsumedCents < 0 || (entry.ConsumedCents > 0 && entry.ConsumedCents > entry.AmountCents) {
		return domain.CreditLedgerEntry{}, 0, fmt.Errorf("credit ledger entry for customer %s: consumed %d is outside its amount %d", entry.CustomerID, entry.ConsumedCents, entry.AmountCents)
	}
	// Take the customer's credit lock before the balance read below, so two
	// appends cannot write the same balance_after. A row lock would not do:
	// on a customer's first entry there is no row to lock. A caller that
	// holds the lock already takes it again for free.
	if err := s.LockCustomerCreditTx(ctx, tx, tenantID, entry.CustomerID); err != nil {
		return domain.CreditLedgerEntry{}, 0, err
	}
	// Refuse a second entry for the same source (a credit note, a voided
	// invoice or a top-up) when its amount or currency differs: one of the two
	// was worked out wrongly. Check before the INSERT, because a unique
	// violation aborts the tx and nothing more can be read. When both are the
	// same, the unique index refuses the INSERT.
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

	// Date the entry at entry.CreatedAt, or at clock.Now(ctx) when that is
	// zero. An expiry keeps that date, which is when the credit stopped being
	// spendable. Any other entry is dated after the customer's latest entry
	// (entryDateTx).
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
			case "idx_credit_ledger_reversal_dedup":
				return domain.CreditLedgerEntry{}, 0, errs.AlreadyExists("invoice_reversal_source",
					"credit ledger reversal already exists for this invoice").WithCode("credit_reversal_source_taken")
			case "idx_credit_ledger_commit_fund_dedup":
				// A second grant for one top-up. The grant is made in the
				// transaction that marks the top-up paid, under the invoice's
				// row lock (invoice.payInvoice), so it is made once. If this
				// index fires, that broke. Return the error: the transaction
				// is already aborted.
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
// microsecond after the customer's latest entry when at is not after it. at
// was read when the request or run began, and another entry may have been
// written since. A draw dated before the credit it spent would list first, at
// a balance the customer never had.
//
// The caller holds the customer's credit lock, so nothing is written between
// this read and its insert. Every entry but an expiry is dated here.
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

// ExpireGrantAtomic takes the customer's credit lock and reads the grant
// again, because an invoice may have drawn on it since the caller listed it. A
// second run on the same grant waits for the lock, finds nothing left and
// writes nothing, so a grant expires once.
//
// The grant is marked used up and the expiry entry is added in one
// transaction. With only the entry, the grant could still be spent after it
// left the balance. With only the mark, the balance would count credit nobody
// can spend.
func (s *PostgresStore) ExpireGrantAtomic(ctx context.Context, tenantID, customerID, grantID string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)

	if err := s.LockCustomerCreditTx(ctx, tx, tenantID, customerID); err != nil {
		return 0, err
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
		// Used or expired since the caller listed it.
		return 0, nil
	}
	if !expiresAt.Valid {
		// ListExpiredGrants lists only grants with an expires_at, and nothing
		// clears one, so the caller passed the wrong grant. Fail rather than
		// make up a date.
		return 0, fmt.Errorf("expire grant %s: grant has no expires_at", grantID)
	}

	// Date the entry when the grant expired, not when the sweep ran.
	entry, before, err := s.expireGrantRemainderTx(ctx, tx, tenantID, customerID, grantID, currency, remaining, expiresAt.Time)
	if err != nil {
		return 0, err
	}
	if err := s.emitBalanceCrossings(ctx, tx, tenantID, customerID, currency, before, entry.BalanceAfter, domain.CreditBalanceExpiry); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit expiry of grant %s: %w", grantID, err)
	}
	return remaining, nil
}

// expireGrantRemainderTx marks a grant used up and adds the expiry entry for
// its remaining cents, dated stampAt, on the caller's tx. The expiry sweep
// uses it (ExpireGrantAtomic), and so does a credit return to a grant past its
// expiry (ReturnCreditTx).
//
// The caller holds the customer's credit lock, and read or restored
// `remaining` under it. The caller also queues the balance events.
func (s *PostgresStore) expireGrantRemainderTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, grantID, currency string, remaining int64, stampAt time.Time) (entry domain.CreditLedgerEntry, before int64, err error) {
	if remaining <= 0 {
		return domain.CreditLedgerEntry{}, 0, fmt.Errorf("expire grant %s: remaining %d is not positive", grantID, remaining)
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE customer_credit_ledger
		SET consumed_cents = amount_cents
		WHERE tenant_id = $1 AND id = $2
	`, tenantID, grantID)
	if err != nil {
		return domain.CreditLedgerEntry{}, 0, fmt.Errorf("retire grant %s: %w", grantID, err)
	}
	if err := oneRowUpdated(res); err != nil {
		return domain.CreditLedgerEntry{}, 0, fmt.Errorf("retire grant %s: %w", grantID, err)
	}
	entry, before, err = s.insertEntryInTx(ctx, tx, tenantID, domain.CreditLedgerEntry{
		CustomerID:  customerID,
		EntryType:   domain.CreditExpiry,
		Currency:    currency, // the grant's own (ADR-129)
		AmountCents: -remaining,
		// Readers match an expiry entry to its grant by this exact text.
		// Change it and they find nothing, with no error, so change them
		// together:
		//   - hardcount doctor's expired_grant_headroom_reopened check
		//     (internal/doctor/checks.go);
		//   - ListGrantSummaries' expired_cents;
		//   - a credit return (blockStatesTx in return.go).
		Description: fmt.Sprintf("Expired grant %s", grantID),
		CreatedAt:   stampAt,
	})
	if err != nil {
		return domain.CreditLedgerEntry{}, 0, fmt.Errorf("append expiry entry for grant %s: %w", grantID, err)
	}
	return entry, before, nil
}

// oneRowUpdated fails unless res changed exactly one row. Use it after an
// update of a block's consumed_cents: the ledger entry written with it would
// change the balance even if the update matched no row.
func oneRowUpdated(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("updated %d rows, want 1", n)
	}
	return nil
}

// AdjustAtomicAudited also takes a deduction from the customer's blocks,
// raising their consumed_cents. With only the entry, the blocks would have
// more left to spend than the balance. Added credit is a block of its own,
// which later draws can use.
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

	// Take the customer's credit lock before the balance read: two
	// deductions would otherwise both pass the balance check below.
	if err := s.LockCustomerCreditTx(ctx, tx, tenantID, customerID); err != nil {
		return domain.CreditLedgerEntry{}, err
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
		// errs.Invalid makes this a 422: the operator asked for more than the
		// balance.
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

	// Take the deduction from the blocks, and refuse it when they cover only
	// part. The balance check above does not catch that: the balance still
	// counts a grant that expired and is not written off yet, and
	// drainPositiveBlocks skips it. Saving the whole deduction would leave the
	// blocks with more than the balance.
	var drainedFrom []drainedBlock
	if amountCents < 0 {
		drained, _, blocks, err := s.drainPositiveBlocks(ctx, tx, tenantID, customerID, currency, -amountCents, now)
		if err != nil {
			return domain.CreditLedgerEntry{}, fmt.Errorf("attribute clawback: %w", err)
		}
		if drained != -amountCents {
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

	metadata, err := drainMetadataJSON(drainedFrom)
	if err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO customer_credit_ledger (id, tenant_id, customer_id, entry_type,
			amount_cents, balance_after, description, metadata, created_at, currency)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
	`, entry.ID, entry.TenantID, entry.CustomerID, entry.EntryType,
		entry.AmountCents, entry.BalanceAfter, entry.Description, metadata, entry.CreatedAt, entry.Currency,
	); err != nil {
		if postgres.IsForeignKeyViolation(err) {
			return domain.CreditLedgerEntry{}, fmt.Errorf("customer %q not found", customerID)
		}
		return domain.CreditLedgerEntry{}, fmt.Errorf("insert adjustment: %w", err)
	}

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

// drainPositiveBlocks takes up to wantDrain cents from the customer's credit
// blocks in currency, raising each block's consumed_cents. It returns the
// cents it took, the cents those blocks had left before, and what it took from
// each. Credit is never converted to another currency (ADR-129).
//
// It takes from the blocks in this order (ADR-078):
//
//   - promotional credit first, so free credit goes before credit the customer
//     paid for. The ORDER BY needs IS NOT DISTINCT FROM: with a plain =, a
//     block with no grant_kind gives NULL, and DESC sorts NULL first, so it
//     would go before the free credit;
//   - then the block that expires soonest, so less credit expires unused. One
//     that never expires comes last;
//   - then the oldest.
//
// A block that expired before liveAt is skipped. One whose expires_at is
// liveAt still pays: a grant valid through Nov 30 is stored as the next
// midnight, the instant the November period ends, and pays that period's
// invoice (ADR-071 §2). The expiry sweep uses the same rule.
//
// The caller holds the customer's credit lock. The cents left can be below the
// balance, while an expired grant waits for the sweep. They are above it only
// when the ledger is wrong, which ApplyToInvoiceAtomic logs.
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
		res, err := tx.ExecContext(ctx, `
			UPDATE customer_credit_ledger
			SET consumed_cents = consumed_cents + $1
			WHERE id = $2 AND tenant_id = $3
		`, take, b.id, tenantID)
		if err != nil {
			return 0, 0, nil, fmt.Errorf("update block %s consumed_cents: %w", b.id, err)
		}
		if err := oneRowUpdated(res); err != nil {
			return 0, 0, nil, fmt.Errorf("update block %s consumed_cents: %w", b.id, err)
		}
		drainedFrom = append(drainedFrom, drainedBlock{BlockID: b.id, TakeCents: take})
		remaining -= take
	}
	return wantDrain - remaining, available, drainedFrom, nil
}

// drainedBlock is a block and the cents taken from it. A draw or a deduction
// saves its list in the entry's metadata, as {"drained_blocks": [...]}. Saved
// entries are read back, so keep the key names: a void returns credit to these
// blocks, and ListGrantSummaries adds up each grant's deductions.
type drainedBlock struct {
	BlockID   string `json:"block_id"`
	TakeCents int64  `json:"take_cents"`
}

// drainMetadataJSON renders the drained-block attribution as the ledger
// entry's metadata document. An entry that drained nothing, a positive
// adjustment, gets '{}' (metadata column is NOT NULL).
func drainMetadataJSON(drainedFrom []drainedBlock) ([]byte, error) {
	if len(drainedFrom) == 0 {
		return []byte("{}"), nil
	}
	doc, err := json.Marshal(map[string]any{"drained_blocks": drainedFrom})
	if err != nil {
		// Written without its blocks, a draw could not be returned by a void.
		return nil, fmt.Errorf("record the drained blocks: %w", err)
	}
	return doc, nil
}

// ApplyToInvoiceAtomic writes the ledger and the invoice in one transaction.
// With only the ledger entry, the customer would pay the same amount twice:
// from credit, and again on the invoice.
//
// Only credit in the invoice's currency is used (ADR-129). The currency is
// read from the invoice row, and no write changes it there.
func (s *PostgresStore) ApplyToInvoiceAtomic(ctx context.Context, tenantID, customerID, invoiceID, invoiceDesc string, invoiceAmountCents int64, at time.Time) (int64, error) {
	if invoiceAmountCents <= 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)

	// Lock the invoice row first, then the customer's credit: a void and a
	// top-up's payment take them in that order too (ADR-078). Read the status
	// and the amount due here. The caller read invoiceAmountCents before this
	// lock, and the invoice may have been paid since.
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
	// the tenant's for an invoice that has none (displayZone).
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
	// Credit pays only a usage invoice (ADR-088). An invoice the operator
	// makes, and a top-up, are paid in money. The callers do not ask for one;
	// this stops a caller that would.
	if !(domain.Invoice{BillingReason: domain.InvoiceBillingReason(billingReason.String)}).PaidFromCreditOnly() {
		return 0, errs.InvalidState(fmt.Sprintf("credit pays only usage invoices; invoice %s is paid in money", invoiceID))
	}
	// Draw credit only on a finalized invoice; any other status draws nothing:
	//   - draft: its lines and tax can still change, so credit waits for
	//     finalize;
	//   - paid or voided: nothing is due; the caller read the invoice before
	//     it changed;
	//   - uncollectible: nothing charges a written-off invoice (ADR-113).
	if domain.InvoiceStatus(invStatus) != domain.InvoiceFinalized {
		slog.DebugContext(ctx, "credit apply skipped: invoice not finalized",
			"invoice_id", invoiceID, "status", invStatus)
		return 0, nil
	}
	if invAmountDue <= 0 {
		return 0, nil
	}

	// Take the customer's credit lock before the balance and block reads:
	// two billing runs on one customer would otherwise each see the full
	// balance and over-deduct.
	if err := s.LockCustomerCreditTx(ctx, tx, tenantID, customerID); err != nil {
		return 0, err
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
	// liveAt is the instant a grant must not have expired before, to pay this
	// invoice (ADR-071 §2). For the invoice of a period close or a cancel it
	// is issued_at, when the usage ended, however late the credit is drawn: a
	// failed close can run again days later. The expiry sweep keeps such a
	// grant until then (domain.CreditDrawOwedSQL). For any other invoice it is
	// appliedAt.
	liveAt := appliedAt
	if issuedAt.Valid && domain.DrawsCreditAsOfIssue(domain.InvoiceBillingReason(billingReason.String)) {
		liveAt = issuedAt.Time
	}

	// Take no more than is due and no more than the balance. What credit does
	// not cover stays due, for the customer's next credit purchase.
	//
	// The balance limit matters only when the ledger is wrong. Every negative
	// entry is also taken from a block, so the blocks never have more than the
	// balance. If one was not, a draw without this limit would save a negative
	// balance_after.
	drainTarget := min(invAmountDue, currentBalance)
	deduct, drainable, drainedFrom, err := s.drainPositiveBlocks(ctx, tx, tenantID, customerID, currency, drainTarget, liveAt)
	if err != nil {
		return 0, fmt.Errorf("drain credits for invoice: %w", err)
	}
	if drainable > currentBalance {
		// The blocks have more left than the balance, so some negative entry
		// was not taken from a block. The opposite gets no warning, because it
		// is normal while an expired grant waits for the sweep. hardcount
		// doctor compares every block, so it finds both.
		slog.WarnContext(ctx, "credit ledger drift: drainable block capacity > balance",
			"customer_id", customerID,
			"currency", currency,
			"balance_cents", currentBalance,
			"drainable_cents", drainable,
		)
	}
	if deduct <= 0 {
		// The whole balance is in grants that have expired.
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
	metadata, err := drainMetadataJSON(drainedFrom)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO customer_credit_ledger (id, tenant_id, customer_id, entry_type,
			amount_cents, balance_after, description, invoice_id, metadata, created_at, currency)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
	`, entryID, tenantID, customerID, domain.CreditUsage,
		-deduct, balanceAfter, desc, invoiceID, metadata, createdAt, currency,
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

	if err := s.emitBalanceCrossings(ctx, tx, tenantID, customerID, currency, currentBalance, balanceAfter, domain.CreditBalanceUsage); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit credit application: %w", err)
	}
	return deduct, nil
}

// commitGrantState is the grant a top-up paid for, as a credit note on the
// top-up needs it. G, C and K are its names in the refund formula of ADR-080.
type commitGrantState struct {
	GrantID       string
	CustomerID    string
	Currency      string // the grant's own; its revocation entries carry it (ADR-129)
	AmountCents   int64  // G
	ConsumedCents int64  // C
	// K: the credit that credit notes took back so far (revoked_cents).
	RevokedByNotesCents int64
	// Live is whether the grant could be spent at the instant the caller
	// passed. It still can at its expires_at, and no longer a moment later.
	Live bool
	// PendingDrawInvoice is domain.TopupGrant's: the number of the oldest
	// invoice still to draw on the grant, "" when there is none.
	PendingDrawInvoice string
}

func (g commitGrantState) Remaining() int64 { return g.AmountCents - g.ConsumedCents }

func (s *PostgresStore) LockCommitGrantTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (commitGrantState, bool, error) {
	// Find the grant first, to learn whose credit lock to take.
	g, found, err := findCommitGrantTx(ctx, tx, tenantID, invoiceID)
	if err != nil || !found {
		return commitGrantState{}, found, err
	}
	if err := s.LockCustomerCreditTx(ctx, tx, tenantID, g.CustomerID); err != nil {
		return commitGrantState{}, false, err
	}
	// Read the figures again after the lock: a drain may have changed
	// consumed_cents since the lookup.
	if err := readCommitGrantStateTx(ctx, tx, tenantID, at, &g); err != nil {
		return commitGrantState{}, false, err
	}
	return g, true, nil
}

// findCommitGrantTx locates the commit grant invoiceID funded, with no lock.
// At most one row: idx_credit_ledger_commit_fund_dedup.
func findCommitGrantTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string) (commitGrantState, bool, error) {
	var g commitGrantState
	err := tx.QueryRowContext(ctx, `
		SELECT id, customer_id, currency, amount_cents, consumed_cents, revoked_cents
		FROM customer_credit_ledger
		WHERE tenant_id = $1 AND source_invoice_id = $2 AND grant_kind = 'commit'
	`, tenantID, invoiceID).Scan(&g.GrantID, &g.CustomerID, &g.Currency, &g.AmountCents, &g.ConsumedCents, &g.RevokedByNotesCents)
	if err == sql.ErrNoRows {
		return commitGrantState{}, false, nil
	}
	if err != nil {
		return commitGrantState{}, false, fmt.Errorf("find commit grant for invoice %s: %w", invoiceID, err)
	}
	return g, true, nil
}

// commitGrantStateSQL reads a grant's figures, its liveness at $3 and the
// number of the oldest invoice still to draw on it.
var commitGrantStateSQL = `
		SELECT g.amount_cents, g.consumed_cents, g.revoked_cents, (g.expires_at IS NULL OR g.expires_at >= $3),
		       COALESCE(d.invoice_number, '')
		FROM customer_credit_ledger g
		LEFT JOIN LATERAL (` + domain.CreditDrawPendingInvoiceSQL("g") + `) d ON true
		WHERE g.tenant_id = $1 AND g.id = $2`

// readCommitGrantStateTx runs commitGrantStateSQL for grant g, filling its
// figures, Live and PendingDrawInvoice.
func readCommitGrantStateTx(ctx context.Context, tx *sql.Tx, tenantID string, at time.Time, g *commitGrantState) error {
	if err := tx.QueryRowContext(ctx, commitGrantStateSQL, tenantID, g.GrantID, at).Scan(&g.AmountCents, &g.ConsumedCents, &g.RevokedByNotesCents, &g.Live,
		&g.PendingDrawInvoice); err != nil {
		return fmt.Errorf("read commit grant %s: %w", g.GrantID, err)
	}
	return nil
}

func (s *PostgresStore) ReadTopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (commitGrantState, int64, bool, error) {
	g, found, err := findCommitGrantTx(ctx, tx, tenantID, invoiceID)
	if err != nil || !found {
		return commitGrantState{}, 0, found, err
	}
	if err := readCommitGrantStateTx(ctx, tx, tenantID, at, &g); err != nil {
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

// revokeCommitSliceTx takes slice cents back from grant g for a credit note
// (ADR-080). It raises the grant's consumed_cents and revoked_cents, and adds
// one negative adjustment entry. The caller holds the customer's credit lock
// and read g under it.
//
// meta must carry grant_id, and "credit_revoked" as reason. By them
// ListGrantSummaries finds the entry's grant, and balanceWriteOffColumns tells
// it from an operator's deduction.
func (s *PostgresStore) revokeCommitSliceTx(ctx context.Context, tx *sql.Tx, tenantID string, g commitGrantState, slice int64, description string, meta map[string]any) error {
	if slice <= 0 || slice > g.Remaining() {
		return fmt.Errorf("revoke slice %d out of range (remaining %d) on grant %s", slice, g.Remaining(), g.GrantID)
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE customer_credit_ledger
		SET consumed_cents = consumed_cents + $1,
		    revoked_cents = revoked_cents + $1
		WHERE tenant_id = $2 AND id = $3
	`, slice, tenantID, g.GrantID)
	if err != nil {
		return fmt.Errorf("revoke commit grant %s: %w", g.GrantID, err)
	}
	if err := oneRowUpdated(res); err != nil {
		return fmt.Errorf("revoke commit grant %s: %w", g.GrantID, err)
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
		return fmt.Errorf("append commit revocation entry for grant %s: %w", g.GrantID, err)
	}
	return nil
}

// RevokeForTopupNoteTx fails when the top-up has no grant: its payment makes
// the grant, so the ledger is wrong, and money is about to go back. The entry
// names the credit note, and says "Removed" instead of "Refunded" when the
// note records a lost dispute.
func (s *PostgresStore) RevokeForTopupNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, revocation domain.TopupRevocation) error {
	g, found, err := s.LockCommitGrantTx(ctx, tx, tenantID, revocation.InvoiceID, clock.Now(ctx))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("invoice %s has a commit line but no funded grant — its payment funds the grant in the same tx, so this is corrupted state; refusing to move cash", revocation.InvoiceID)
	}
	if revocation.CreditCents > g.Remaining() {
		return fmt.Errorf("%w: %d requested, %d remaining", ErrCommitInsufficientRemaining, revocation.CreditCents, g.Remaining())
	}
	description := fmt.Sprintf("Refunded by credit note %s — %s of bought credit", revocation.CreditNoteNumber, activity.FormatMoney(activity.Money{Cents: revocation.CreditCents, Currency: g.Currency}))
	if revocation.LostDispute {
		description = fmt.Sprintf("Removed by credit note %s after a lost dispute — %s of bought credit", revocation.CreditNoteNumber, activity.FormatMoney(activity.Money{Cents: revocation.CreditCents, Currency: g.Currency}))
	}
	if err := s.revokeCommitSliceTx(ctx, tx, tenantID, g, revocation.CreditCents, description,
		map[string]any{
			"reason":               "credit_revoked",
			"grant_id":             g.GrantID,
			"funding_invoice_id":   revocation.InvoiceID,
			"credit_note_id":       revocation.CreditNoteID,
			"refunded_gross_cents": revocation.RefundedGrossCents,
			"gross_paid_cents":     revocation.GrossPaidCents,
			"granted_cents":        g.AmountCents,
		},
	); err != nil {
		return err
	}
	g.ConsumedCents += revocation.CreditCents

	// Queue credit.revoked in the same tx, so it is sent only if the credit
	// was taken back (ADR-040).
	if s.outbox != nil {
		// The balance in the grant's currency after the revocation, and the
		// revocation's own figures beside it (ADR-131).
		data, err := balanceEventDataTx(ctx, tx, tenantID, g.CustomerID, g.Currency, map[string]any{
			"grant_id":              g.GrantID,
			"funding_invoice_id":    revocation.InvoiceID,
			"credit_note_id":        revocation.CreditNoteID,
			"revoked_cents":         revocation.CreditCents,
			"refunded_gross_cents":  revocation.RefundedGrossCents,
			"remaining_after_cents": g.Remaining(),
		})
		if err != nil {
			return err
		}
		if _, err := s.outbox.Enqueue(ctx, tx, tenantID, domain.EventCreditRevoked, data); err != nil {
			return fmt.Errorf("enqueue credit.revoked: %w", err)
		}
	}
	return nil
}

// ErrCommitInsufficientRemaining means a credit note takes back more than its
// top-up's grant has left. It is refused, not lowered to fit. A note works its
// amount out under the same credit lock, so this should not happen.
var ErrCommitInsufficientRemaining = errors.New("commit grant has insufficient remaining credits")

// balanceWriteOffColumns are three totals of credit that went without an
// invoice using it: expired, revoked by credit notes, and deducted by an
// operator. With total_used they cover every negative entry, so total_granted
// is the sum of total_used, the three and the balance.
//
// A revocation and a deduction are both negative adjustments. Only a
// revocation has the reason credit_revoked (revokeCommitSliceTx).
const balanceWriteOffColumns = `COALESCE(SUM(CASE WHEN entry_type = 'expiry' THEN ABS(amount_cents) ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN entry_type = 'adjustment' AND amount_cents < 0
			                   AND metadata->>'reason' = 'credit_revoked'
			              THEN ABS(amount_cents) ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN entry_type = 'adjustment' AND amount_cents < 0
			                   AND COALESCE(metadata->>'reason', '') <> 'credit_revoked'
			              THEN ABS(amount_cents) ELSE 0 END), 0)`

// restoredCentsSQL is what a return row (ADR-132) restored to the blocks the
// invoice drew from: metadata restored_cents, 0 on every other row.
const restoredCentsSQL = `CASE WHEN entry_type = 'grant' THEN COALESCE((metadata->>'restored_cents')::bigint, 0) ELSE 0 END`

// balanceGrantedUsedColumns are total_granted and total_used. A return row's
// restored part is not new credit and the draw it undoes is not use, so it
// comes off both (ADR-132): the totals then match ListGrantSummaries, and
// total_granted = total_used + total_expired + total_revoked +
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
		if err := rows.Scan(&b.Currency, &b.BalanceCents, &b.TotalGranted, &b.TotalUsed, &b.TotalExpired, &b.TotalRevoked, &b.TotalDeducted); err != nil {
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

// BalanceLowDataTx is the data of a credit.balance_low event, which
// gate.Warner sends when the live balance falls low: the balance in currency,
// extra, and why the live balance fell after `since`. The reason is the first
// of these that happened:
//
//   - refund: a credit note took credit back. A receiver that buys credit on
//     this event skips it, so it does not buy back what was refunded;
//   - usage: the customer sent some, so they still need credit;
//   - expiry;
//   - adjustment.
//
// When none did, it is usage.
func (s *PostgresStore) BalanceLowDataTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, currency string, since time.Time, extra map[string]any) (map[string]any, error) {
	// rank is the reason's place in reasons, 0 when there is none.
	// credit_revoked marks a credit note's revocation
	// (revokeCommitSliceTx). A grant past its expires_at with credit left is
	// an expiry the sweep has not written yet, which the figure already
	// leaves out (spendableSQL).
	reasons := []domain.CreditBalanceReason{domain.CreditBalanceUsage, domain.CreditBalanceRefund, domain.CreditBalanceUsage, domain.CreditBalanceExpiry, domain.CreditBalanceAdjustment}
	var rank int
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MIN(rank), 0) FROM (
			SELECT CASE
				WHEN metadata->>'reason' = 'credit_revoked' THEN 1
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

// GetSpendableBalanceTx leaves out what is left of expired blocks: it stays in
// the balance until the expiry sweep writes it off, but drainPositiveBlocks
// skips it. The expiry test here is the opposite of the drain's, so keep the
// two in step. One statement reads both sums, so they are of the same moment.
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
		if err := rows.Scan(&b.CustomerID, &b.Currency, &b.BalanceCents, &b.TotalGranted, &b.TotalUsed, &b.TotalExpired, &b.TotalRevoked, &b.TotalDeducted); err != nil {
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

func (s *PostgresStore) ListExpiredGrants(ctx context.Context) ([]domain.CreditLedgerEntry, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// ExpireGrantAtomic reads what is left of each grant again under the lock,
	// but does not check again whether a draw is owed. Two conditions leave a
	// grant out:
	//   - consumed_cents < amount_cents: it is used up or already expired;
	//   - domain.CreditDrawOwedSQL: a draw is still owed. A subscription due
	//     by the grant's expiry, or a period's or a cancel's invoice issued by
	//     then and still to be collected, may use it.
	rows, err := tx.QueryContext(ctx, `
		SELECT g.id, g.tenant_id, g.customer_id, g.amount_cents, g.consumed_cents, g.expires_at
		FROM customer_credit_ledger g
		WHERE g.entry_type = 'grant'
		  AND g.expires_at IS NOT NULL
		  AND g.expires_at < NOW()
		  AND g.livemode = $1
		  AND g.consumed_cents < g.amount_cents
		  AND NOT `+domain.CreditDrawOwedSQL("g")+`
	`, livemode)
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

	// 50 entries when the caller gives no limit, and never more than 100.
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}

	// Work out each row's balance in date order, instead of returning the
	// stored balance_after. That is the balance when the row was inserted, and
	// an expiry is dated at its grant's expires_at, so it can be inserted
	// after rows with a later date.
	//
	// The window covers the customer's whole ledger in the row's currency. The
	// filters apply after it, so a filtered list shows the same balances.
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

// InvoiceCreditsTx has no LIMIT: a sum over one page would give back too
// little. A sum past int64 fails the cast instead of wrapping.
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

// CountEntries must apply the same filters as ListEntries.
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

// GrantSummary is one credit block and where its credit went. ConsumedCents is
// all that is gone from it. Three parts of that no invoice used:
//
//   - ExpiredCents: the expiry sweep wrote it off;
//   - RevokedCents: credit notes on the top-up took it back;
//   - DeductedCents: an operator deducted it.
//
// Invoices used the rest. Credit that a void gave back counts as remaining
// again on the block it came from, or as expired when that block was past its
// expiry.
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
	RevokedCents    int64      `json:"revoked_cents"`
	DeductedCents   int64      `json:"deducted_cents"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	SourceInvoiceID string     `json:"source_invoice_id,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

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
	// A return row's restored_cents is the credit it put back on the blocks an
	// invoice had drawn from (return.go). Those blocks show it, so it comes
	// off this row's amount and consumed_cents; otherwise it would read as
	// used here. A row with nothing else is not listed.
	//
	// expired_cents, revoked_cents and deducted_cents are added up from the
	// entries that took the credit, matched to their grant by:
	//   - an expiry: its text, 'Expired grant ' and the grant's id
	//     (expireGrantRemainderTx writes it);
	//   - a revocation: grant_id in its metadata (revokeCommitSliceTx);
	//   - a deduction: drained_blocks in its metadata, one amount per block.
	//     Old deductions have none, so their part reads as used.
	//
	// Usage entries have drained_blocks too. The entry_type filter leaves them
	// out, because they are what "used" means.
	rows, err := tx.QueryContext(ctx, `
		SELECT g.id, g.entry_type, g.currency, COALESCE(g.grant_kind,''), g.description,
			g.amount_cents - r.restored, g.consumed_cents - r.restored,
			COALESCE(w.expired_cents, 0), COALESCE(w.revoked_cents, 0), COALESCE(w.deducted_cents, 0),
			g.expires_at, COALESCE(g.source_invoice_id,''), g.created_at
		FROM customer_credit_ledger g
		CROSS JOIN LATERAL (SELECT COALESCE((g.metadata->>'restored_cents')::bigint, 0) AS restored) r
		LEFT JOIN (
			SELECT o.grant_id,
				SUM(o.cents) FILTER (WHERE o.kind = 'expired') AS expired_cents,
				SUM(o.cents) FILTER (WHERE o.kind = 'revoked') AS revoked_cents,
				SUM(o.cents) FILTER (WHERE o.kind = 'deducted') AS deducted_cents
			FROM (
				SELECT substring(e.description FROM 15) AS grant_id, 'expired' AS kind, -e.amount_cents AS cents
				FROM customer_credit_ledger e
				WHERE e.tenant_id = $2 AND e.customer_id = $1
				  AND e.entry_type = 'expiry' AND e.description LIKE 'Expired grant %'
				UNION ALL
				SELECT e.metadata->>'grant_id', 'revoked', -e.amount_cents
				FROM customer_credit_ledger e
				WHERE e.tenant_id = $2 AND e.customer_id = $1
				  AND e.entry_type = 'adjustment'
				  AND e.metadata->>'reason' = 'credit_revoked'
				UNION ALL
				SELECT d.value->>'block_id', 'deducted', (d.value->>'take_cents')::bigint
				FROM customer_credit_ledger e
				CROSS JOIN LATERAL jsonb_array_elements(
					CASE WHEN jsonb_typeof(e.metadata->'drained_blocks') = 'array'
					     THEN e.metadata->'drained_blocks' ELSE '[]'::jsonb END) AS d(value)
				WHERE e.tenant_id = $2 AND e.customer_id = $1
				  AND e.entry_type = 'adjustment' AND e.amount_cents < 0
				  AND COALESCE(e.metadata->>'reason', '') <> 'credit_revoked'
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
			&g.AmountCents, &g.ConsumedCents, &g.ExpiredCents, &g.RevokedCents, &g.DeductedCents, &g.ExpiresAt, &g.SourceInvoiceID, &g.CreatedAt); err != nil {
			return nil, err
		}
		g.RemainingCents = g.AmountCents - g.ConsumedCents
		out = append(out, g)
	}
	return out, rows.Err()
}

// checkSameSourceAmount refuses entry when the ledger has one from the same
// source with another amount or currency. The sources are the ones the
// ledger's unique indexes cover. It returns nil when there is no earlier
// entry, and when the earlier one is the same: the index then refuses the
// INSERT. entry.Currency is already in capitals.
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
