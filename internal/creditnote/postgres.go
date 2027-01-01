package creditnote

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
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/crypto"
	"github.com/gethardcount/hardcount/internal/platform/listorder"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

type PostgresStore struct {
	db  *postgres.DB
	enc *crypto.Encryptor
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db, enc: crypto.NewNoop()}
}

// SetEncryptor sets the key that encrypts personal data. It must be the
// customer store's key: issuing a note decrypts the customer with it, and
// encrypts the copy the note keeps (ADR-109). With another key, issuing fails.
func (s *PostgresStore) SetEncryptor(enc *crypto.Encryptor) {
	if enc == nil {
		enc = crypto.NewNoop()
	}
	s.enc = enc
}

// cnReadCols is the columns of every read of a credit note, in cnScanDest's
// order. The last one finds out whether a dispute names the note
// (ReturnedByBank). It refers to credit_notes by name, so a query must not
// give the table an alias.
const cnReadCols = `id, tenant_id, invoice_id, customer_id, credit_note_number,
	status, reason, subtotal_cents, tax_amount_cents, total_cents,
	refund_amount_cents, credit_amount_cents, out_of_band_amount_cents,
	currency, issued_at, voided_at, refund_status, COALESCE(stripe_refund_id,''),
	COALESCE(refund_unknown_key,''), refund_attempt_seq, recorded_from_stripe,
	COALESCE(tax_transaction_id,''),
	tax_reversal_pending, revoked_credit_cents, returned_another_way_at,
	metadata, created_at, updated_at, recorded_at,
	bill_to_snapshot, supplier_snapshot, tax_lines,
	COALESCE(tax_reversal_error,''), tax_reversal_next_try_at,
	EXISTS (SELECT 1 FROM invoice_disputes d WHERE d.credit_note_id = credit_notes.id)`

// cnScanDest returns the fields of cn to scan into, in the order of
// cnReadCols.
func (s *PostgresStore) cnScanDest(cn *domain.CreditNote) []any {
	return []any{
		&cn.ID, &cn.TenantID, &cn.InvoiceID, &cn.CustomerID, &cn.CreditNoteNumber,
		&cn.Status, &cn.Reason, &cn.SubtotalCents, &cn.TaxAmountCents, &cn.TotalCents,
		&cn.RefundAmountCents, &cn.CreditAmountCents, &cn.OutOfBandAmountCents,
		&cn.Currency, &cn.IssuedAt, &cn.VoidedAt, &cn.RefundStatus, &cn.StripeRefundID,
		&cn.RefundUnknownKey, &cn.RefundAttemptSeq, &cn.RecordedFromStripe,
		&cn.TaxTransactionID,
		&cn.TaxReversalPending, &cn.RevokedCreditCents, &cn.ReturnedAnotherWayAt,
		jsonScanner[map[string]any]{"metadata", &cn.Metadata}, &cn.CreatedAt, &cn.UpdatedAt, &cn.RecordedAt,
		domain.SnapshotScanner[domain.DocumentBillTo]{Dst: &cn.BillToSnapshot, Open: func(b domain.DocumentBillTo) (domain.DocumentBillTo, error) {
			return b.Open(s.enc)
		}},
		domain.SnapshotScanner[domain.DocumentSupplier]{Dst: &cn.SupplierSnapshot},
		jsonScanner[[]domain.CreditNoteTaxLine]{"tax_lines", &cn.TaxLines},
		&cn.TaxReversalError, &cn.TaxReversalNextTryAt,
		&cn.ReturnedByBank,
	}
}

// jsonScanner reads a JSONB column of credit_notes into dst: the metadata, or
// the tax split. NULL reads as nil.
type jsonScanner[T any] struct {
	column string
	dst    *T
}

func (s jsonScanner[T]) Scan(src any) error {
	var zero T
	*s.dst = zero
	if src == nil {
		return nil
	}
	switch v := src.(type) {
	case []byte:
		return json.Unmarshal(v, s.dst)
	case string:
		return json.Unmarshal([]byte(v), s.dst)
	}
	return fmt.Errorf("credit_notes.%s: unexpected type %T", s.column, src)
}

// scanNotes reads every row of a query that selects cnReadCols, and closes
// rows.
func (s *PostgresStore) scanNotes(rows *sql.Rows) ([]domain.CreditNote, error) {
	defer func() { _ = rows.Close() }()
	var notes []domain.CreditNote
	for rows.Next() {
		var cn domain.CreditNote
		if err := rows.Scan(s.cnScanDest(&cn)...); err != nil {
			return nil, err
		}
		notes = append(notes, cn)
	}
	return notes, rows.Err()
}

// taxLinesValue is the column value of a note's split: NULL when it has none.
func taxLinesValue(lines []domain.CreditNoteTaxLine) ([]byte, error) {
	if lines == nil {
		return nil, nil
	}
	return json.Marshal(lines)
}

// lockCreditNotesTx takes the invoice's credit-note lock on tx and keeps it to
// the commit. Taking it again on the same transaction does not wait.
func lockCreditNotesTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string) error {
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenantID+":"+invoiceID,
	); err != nil {
		return fmt.Errorf("acquire credit-note invoice lock: %w", err)
	}
	return nil
}

func (s *PostgresStore) InvoiceTaxRecordTx(ctx context.Context, tx *sql.Tx, invoiceID string) (domain.InvoiceTaxRecord, error) {
	var rec domain.InvoiceTaxRecord
	var lines []byte
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(tax_provider, ''), COALESCE(tax_calculation_id, ''), COALESCE(tax_transaction_id, ''), tax_transaction_lines
		FROM invoices WHERE id = $1`, invoiceID,
	).Scan(&rec.Provider, &rec.CalculationID, &rec.TransactionID, &lines)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, errs.ErrNotFound
	}
	if err != nil {
		return rec, err
	}
	if lines != nil {
		if err := json.Unmarshal(lines, &rec.Lines); err != nil {
			return rec, fmt.Errorf("invoices.tax_transaction_lines: %w", err)
		}
	}
	return rec, nil
}

// LockCreditNotesTx implements Store. Every writer of an invoice's notes takes
// this lock before it reads them.
func (s *PostgresStore) LockCreditNotesTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string) error {
	return lockCreditNotesTx(ctx, tx, tenantID, invoiceID)
}

// LockNotesTx implements Store. A second create on the same invoice waits here
// until the first commits, and then sees its note. So two creates cannot both
// take the last of what the invoice has left.
//
// The insert's foreign-key check would lock the invoice row anyway, but only
// after the tenant's number row. Locking it here keeps one order for all: the
// invoice row, then the number row. FOR KEY SHARE does not wait for the FOR NO
// KEY UPDATE that other writers of the invoice take (ADR-061). When the
// invoice is missing, the insert's foreign-key check refuses the note.
func (s *PostgresStore) LockNotesTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string) (LockedNotes, error) {
	if err := lockCreditNotesTx(ctx, tx, tenantID, invoiceID); err != nil {
		return LockedNotes{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT 1 FROM invoices WHERE id = $1 AND tenant_id = $2 FOR KEY SHARE`, invoiceID, tenantID,
	); err != nil {
		return LockedNotes{}, fmt.Errorf("lock invoice %s for its credit note: %w", invoiceID, err)
	}
	notes, err := s.listByInvoiceTx(ctx, tx, invoiceID)
	if err != nil {
		return LockedNotes{}, err
	}
	return LockedNotes{invoiceID: invoiceID, notes: notes}, nil
}

// InsertNoteTx implements Store. It takes the number here and not earlier, so
// the tenant's number row is always locked last: after the invoice row, and on
// a top-up after the customer's credit lock. A top-up's payment locks in the
// same order, so the two cannot deadlock.
func (s *PostgresStore) InsertNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, locked LockedNotes, numbers NumberGenerator, cn domain.CreditNote, lines []domain.CreditNoteLineItem) (domain.CreditNote, error) {
	if err := locked.mustBeFor(cn.InvoiceID); err != nil {
		return domain.CreditNote{}, err
	}
	var err error
	if cn.CreditNoteNumber, err = nextNumberTx(ctx, tx, tenantID, numbers); err != nil {
		return domain.CreditNote{}, err
	}
	created, err := s.insertCreditNoteTx(ctx, tx, tenantID, cn)
	if err != nil {
		return domain.CreditNote{}, err
	}
	for i, line := range lines {
		line.CreditNoteID = created.ID
		if _, err := s.insertLineItemTx(ctx, tx, tenantID, line); err != nil {
			return domain.CreditNote{}, fmt.Errorf("create line item %d: %w", i+1, err)
		}
	}
	return created, nil
}

// nextNumberTx takes the tenant's next credit note number. When that fails,
// the create fails: a made-up number could repeat another note's, while a
// failed create can be sent again.
func nextNumberTx(ctx context.Context, tx *sql.Tx, tenantID string, numbers NumberGenerator) (string, error) {
	n, err := numbers.NextCreditNoteNumberTx(ctx, tx, tenantID)
	if err != nil {
		return "", fmt.Errorf("allocate credit note number: %w", err)
	}
	if n == "" {
		return "", fmt.Errorf("credit-note number generator returned an empty number")
	}
	return n, nil
}

func (s *PostgresStore) insertCreditNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, cn domain.CreditNote) (domain.CreditNote, error) {
	id := postgres.NewID("hc_cn")
	now := clock.Now(ctx)
	metaJSON, err := json.Marshal(cn.Metadata)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("encode the credit note's metadata: %w", err)
	}
	if cn.Metadata == nil {
		metaJSON = []byte("{}")
	}
	taxLines, err := taxLinesValue(cn.TaxLines)
	if err != nil {
		return domain.CreditNote{}, fmt.Errorf("encode the credit note's tax lines: %w", err)
	}

	err = tx.QueryRowContext(ctx, `
		INSERT INTO credit_notes (id, tenant_id, invoice_id, customer_id, credit_note_number,
			status, reason, subtotal_cents, tax_amount_cents, total_cents,
			refund_amount_cents, credit_amount_cents, out_of_band_amount_cents,
			currency, refund_status, revoked_credit_cents, metadata, created_at, updated_at, recorded_at,
			stripe_refund_id, recorded_from_stripe, tax_lines)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$18,now(),NULLIF($19,''),$20,$21)
		RETURNING `+cnReadCols,
		id, tenantID, cn.InvoiceID, cn.CustomerID, cn.CreditNoteNumber,
		cn.Status, cn.Reason, cn.SubtotalCents, cn.TaxAmountCents, cn.TotalCents,
		cn.RefundAmountCents, cn.CreditAmountCents, cn.OutOfBandAmountCents,
		cn.Currency, cn.RefundStatus, cn.RevokedCreditCents, metaJSON, now,
		cn.StripeRefundID, cn.RecordedFromStripe, taxLines,
	).Scan(s.cnScanDest(&cn)...)
	if err != nil {
		return domain.CreditNote{}, err
	}
	return cn, nil
}

// listByInvoiceTx lists every credit note on the invoice, on the caller's tx.
func (s *PostgresStore) listByInvoiceTx(ctx context.Context, tx *sql.Tx, invoiceID string) ([]domain.CreditNote, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+cnReadCols+`
		FROM credit_notes WHERE invoice_id = $1`, invoiceID)
	if err != nil {
		return nil, err
	}
	return s.scanNotes(rows)
}

func (s *PostgresStore) Get(ctx context.Context, tenantID, id string) (domain.CreditNote, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.CreditNote{}, err
	}
	defer postgres.Rollback(tx)

	var cn domain.CreditNote
	err = tx.QueryRowContext(ctx, `SELECT `+cnReadCols+`
		FROM credit_notes WHERE id = $1
	`, id).Scan(s.cnScanDest(&cn)...)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CreditNote{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.CreditNote{}, err
	}
	return cn, nil
}

func (s *PostgresStore) List(ctx context.Context, filter ListFilter) ([]domain.CreditNote, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// A page is 50 rows unless asked, and never more than 100.
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}

	where, args := creditNoteWhere(filter)
	idx := len(args) + 1
	query := `SELECT ` + cnReadCols + ` FROM credit_notes` + where
	orderBy, err := creditNoteOrderBy(filter.Sort, filter.SortDir)
	if err != nil {
		return nil, err
	}
	query += fmt.Sprintf(" ORDER BY %s LIMIT $%d OFFSET $%d", orderBy, idx, idx+1)
	args = append(args, limit, filter.Offset)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return s.scanNotes(rows)
}

// ListIssuedByInvoice implements Store. It has no limit, because a note left
// out of the invoice's PDF would make its rows stop adding up to the amount
// due.
func (s *PostgresStore) ListIssuedByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `SELECT `+cnReadCols+` FROM credit_notes
		WHERE invoice_id = $1 AND status = $2
		ORDER BY `+creditNoteNewestFirst, invoiceID, domain.CreditNoteIssued)
	if err != nil {
		return nil, err
	}
	return s.scanNotes(rows)
}

// IssuedNotesCents implements Store. A sum too large for int64 is an error,
// never a wrong number.
func (s *PostgresStore) IssuedNotesCents(ctx context.Context, tenantID, invoiceID string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)

	var issuedCents int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(total_cents), 0)::bigint
		FROM credit_notes
		WHERE invoice_id = $1 AND status = 'issued'
	`, invoiceID).Scan(&issuedCents); err != nil {
		return 0, fmt.Errorf("sum the credit notes on invoice %s: %w", invoiceID, err)
	}
	return issuedCents, nil
}

// creditNoteWhere builds the WHERE clause that the list and its count share,
// and its arguments from $1 on.
func creditNoteWhere(filter ListFilter) (string, []any) {
	args := []any{}
	idx := 1
	clauses := []string{}

	if filter.InvoiceID != "" {
		clauses = append(clauses, fmt.Sprintf("invoice_id = $%d", idx))
		args = append(args, filter.InvoiceID)
		idx++
	}
	if filter.CustomerID != "" {
		clauses = append(clauses, fmt.Sprintf("customer_id = $%d", idx))
		args = append(args, filter.CustomerID)
		idx++
	}
	if filter.Status != "" {
		clauses = append(clauses, fmt.Sprintf("status = $%d", idx))
		args = append(args, filter.Status)
		idx++
	}
	if filter.RefundStatus == RefundNeedsAttention {
		clauses = append(clauses, domain.CreditNoteRefundNeedsAttentionSQL)
	} else if filter.RefundStatus != "" {
		clauses = append(clauses, fmt.Sprintf("refund_status = $%d", idx))
		args = append(args, filter.RefundStatus)
	}
	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

func (s *PostgresStore) Count(ctx context.Context, filter ListFilter) (int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)
	where, args := creditNoteWhere(filter)
	var n int
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM credit_notes`+where, args...).Scan(&n)
	return n, err
}

func (s *PostgresStore) Stats(ctx context.Context, tenantID string) (Stats, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return Stats{}, err
	}
	defer postgres.Rollback(tx)

	var st Stats
	if err := tx.QueryRowContext(ctx, `
		SELECT
		    COUNT(*) FILTER (WHERE status = 'issued'),
		    COUNT(*) FILTER (WHERE status = 'voided')
		FROM credit_notes
	`).Scan(&st.IssuedCount, &st.VoidedCount); err != nil {
		return Stats{}, err
	}

	// The refund columns are those of CurrencyStats. The default currency
	// comes first, then the largest total. A tenant with no settings row has
	// USD as its default (tenant.DefaultSettings).
	rows, err := tx.QueryContext(ctx, `
		SELECT currency,
		    SUM(total_cents),
		    COALESCE(SUM(refund_amount_cents) FILTER (WHERE refund_status = 'succeeded'), 0),
		    COALESCE(SUM(refund_amount_cents) FILTER (WHERE COALESCE(refund_status, 'none') NOT IN ('succeeded', 'failed')), 0),
		    COALESCE(SUM(refund_amount_cents) FILTER (WHERE refund_status = 'failed'), 0),
		    SUM(credit_amount_cents),
		    SUM(out_of_band_amount_cents)
		FROM credit_notes
		WHERE status = 'issued'
		GROUP BY currency
		ORDER BY currency = COALESCE((SELECT NULLIF(default_currency, '') FROM tenant_settings LIMIT 1), 'USD') DESC,
		    SUM(total_cents) DESC, currency
	`)
	if err != nil {
		return Stats{}, err
	}
	defer func() { _ = rows.Close() }()
	st.ByCurrency = []CurrencyStats{}
	for rows.Next() {
		var c CurrencyStats
		if err := rows.Scan(&c.Currency, &c.TotalCents, &c.RefundedCents, &c.RefundPendingCents,
			&c.RefundFailedCents, &c.CreditedCents, &c.OutOfBandCents); err != nil {
			return Stats{}, err
		}
		st.ByCurrency = append(st.ByCurrency, c)
	}
	if err := rows.Err(); err != nil {
		return Stats{}, err
	}
	return st, nil
}

func (s *PostgresStore) BeginTx(ctx context.Context, tenantID string) (*sql.Tx, error) {
	return s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
}

// IssueDraftTx implements Store.
func (s *PostgresStore) IssueDraftTx(ctx context.Context, tx *sql.Tx, tenantID, id string, reverseTax bool) (bool, error) {
	// tax_reversal_pending says that the note owes Stripe a tax reversal. It
	// is set in the statement that issues the note, so after a crash before
	// the Stripe call the retry job still finds it.
	//
	// A reversal is owed when Stripe Tax calculated or recorded the invoice,
	// even at zero tax, because Stripe reports the sale either way. The
	// tenant's provider alone does not show that: Stripe is not asked about an
	// exempt customer, and the mark would then never clear. The invoice's tax
	// may not be recorded at Stripe yet; the job waits for it.
	var customerID string
	err := tx.QueryRowContext(ctx, `
		UPDATE credit_notes SET status = 'issued', issued_at = $2, updated_at = $2,
			tax_reversal_pending = $3 AND total_cents > 0 AND EXISTS (
				SELECT 1 FROM invoices i
				WHERE i.id = credit_notes.invoice_id
				  AND i.tenant_id = credit_notes.tenant_id
				  AND i.tax_provider = 'stripe_tax'
				  AND (COALESCE(i.tax_calculation_id, '') <> ''
				       OR COALESCE(i.tax_transaction_id, '') <> ''))
		WHERE id = $1 AND status = 'draft'
		RETURNING customer_id`,
		id, clock.Now(ctx), reverseTax).Scan(&customerID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := s.stampIssuedPartiesTx(ctx, tx, id, customerID); err != nil {
		return false, err
	}
	return true, nil
}

// stampIssuedPartiesTx saves on the note what it prints about its buyer and
// seller, in the transaction that issues it (ADR-109). It copies the current
// customer and company, not the invoice's copies. When it cannot read the
// customer, the issue fails, so a note never keeps an empty copy.
func (s *PostgresStore) stampIssuedPartiesTx(ctx context.Context, tx *sql.Tx, id, customerID string) error {
	var billTo domain.DocumentBillTo
	var supplier domain.DocumentSupplier
	err := tx.QueryRowContext(ctx, domain.DocumentPartiesSQL, customerID).
		Scan(domain.DocumentPartiesScanDest(&billTo, &supplier)...)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("issue credit note %s: customer %s not found for the issued-document copy", id, customerID)
	}
	if err != nil {
		return fmt.Errorf("issue credit note %s: read parties for the issued-document copy: %w", id, err)
	}
	// Decrypt the customer's fields, then encrypt the buyer's personal data
	// again, so the copy is no more readable than its source.
	if billTo, err = billTo.Open(s.enc); err != nil {
		return fmt.Errorf("issue credit note %s: decrypt parties for the issued-document copy: %w", id, err)
	}
	if billTo, err = billTo.Seal(s.enc); err != nil {
		return fmt.Errorf("issue credit note %s: encrypt bill-to copy: %w", id, err)
	}
	billJSON, err := json.Marshal(billTo)
	if err != nil {
		return fmt.Errorf("issue credit note %s: encode bill-to copy: %w", id, err)
	}
	supJSON, err := json.Marshal(supplier)
	if err != nil {
		return fmt.Errorf("issue credit note %s: encode supplier copy: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE credit_notes SET bill_to_snapshot = $1::jsonb, supplier_snapshot = $2::jsonb
		WHERE id = $3`, billJSON, supJSON, id); err != nil {
		return fmt.Errorf("issue credit note %s: write issued-document copy: %w", id, err)
	}
	return nil
}

// SetTaxTransaction implements Store. One write saves the ID and clears the
// mark, the last failure's message and the next try.
//
// It leaves updated_at alone. The list of refunds that need attention takes
// that as the age of the note's refund, so a reversal saved late would make a
// stuck refund look new.
func (s *PostgresStore) SetTaxTransaction(ctx context.Context, tenantID, id string, taxTransactionID string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	_, err = tx.ExecContext(ctx, `
		UPDATE credit_notes SET tax_transaction_id = $1, tax_reversal_pending = false,
			tax_reversal_error = NULL, tax_reversal_next_try_at = NULL
		WHERE id = $2`,
		taxTransactionID, id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// RecordTaxReversalFailure implements Store. The first try and the retry job
// can run on one note at once. So it writes only while the reversal is owed: a
// failure that arrives after the other saved the reversal changes nothing.
//
// It leaves updated_at alone, for the reason on SetTaxTransaction. The wait
// before the next try also grows with that age (tax.NextTry).
func (s *PostgresStore) RecordTaxReversalFailure(ctx context.Context, tenantID, id, message string, next time.Time) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	_, err = tx.ExecContext(ctx, `
		UPDATE credit_notes SET tax_reversal_error = $1, tax_reversal_next_try_at = $2
		WHERE id = $3 AND tax_reversal_pending AND COALESCE(tax_transaction_id, '') = ''`,
		message, next, id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// RefundStatusWrite is one change of a credit note's refund status. It carries
// what the writer read. The store skips the write when the row has changed
// since, so an old read never overwrites a newer refund.
type RefundStatusWrite struct {
	Status domain.RefundStatus
	// StripeRefundID is the refund's ID at Stripe; "" keeps the saved one.
	StripeRefundID string
	// ExpectedPriorRefundID is the refund ID the writer read, "" for none. The
	// write is skipped when the row now holds another.
	ExpectedPriorRefundID string
	// By is who writes: the first request after the issue (domain.MoveByIssue,
	// the zero value), or Retry refund (domain.MoveByRetry). It decides which
	// status moves are allowed while the refund ID stays the same
	// (domain.RefundMove).
	//
	// Retry refund has just read the status from Stripe, so it may correct
	// failed to succeeded. The first request may not: its answer can be older
	// than what an event or a retry has saved.
	By domain.RefundMover
	// ExpectedSeq is the refund_attempt_seq the writer read. The write is
	// skipped when it has moved, because a newer answer was saved.
	ExpectedSeq int64
	// ExpectedStatus, when set, is the refund status the writer read, and the
	// write is skipped when it has changed. Retry refund sets it when it reads
	// its saved refund at Stripe. A claim made after that read keeps the
	// refund ID and the counter, so only the status shows it.
	ExpectedStatus domain.RefundStatus
	// Answer says that the write saves Stripe's answer to a refund request: a
	// refund, a refusal, or a refund the search found. It adds one to
	// refund_attempt_seq, so the next request gets a new key, and every write
	// from before this one is skipped.
	Answer bool
	// UnknownKey is the idempotency key of a request that got no clear answer.
	// Retry refund must send the same key again. It is required with
	// domain.RefundUnknown and refused with any other status, which clears the
	// saved key.
	UnknownKey string
}

// UpdateRefundStatusAudited implements Store. An error from emit undoes the
// write.
//
// Only Retry refund and the first request come here. Refund webhooks call
// ApplyRefundWebhookStatusTx.
func (s *PostgresStore) UpdateRefundStatusAudited(ctx context.Context, tenantID, id string, w RefundStatusWrite, emit func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error) error {
	if err := w.validate(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	var cur domain.CreditNote
	err = tx.QueryRowContext(ctx, `
		SELECT id, credit_note_number, customer_id, invoice_id, refund_status, COALESCE(stripe_refund_id,''), refund_attempt_seq
		FROM credit_notes WHERE id=$1 FOR UPDATE`, id).
		Scan(&cur.ID, &cur.CreditNoteNumber, &cur.CustomerID, &cur.InvoiceID, &cur.RefundStatus, &cur.StripeRefundID, &cur.RefundAttemptSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return errs.ErrNotFound
	}
	if err != nil {
		return err
	}

	// The write rules, in the order the code applies them:
	//
	//   1. Skip a write whose ExpectedPriorRefundID, ExpectedSeq or
	//      ExpectedStatus is not what the row holds.
	//   2. Skip a write that changes nothing, so updated_at stays. Stripe
	//      saying "still pending" again must not restart the 72 hours after
	//      which a pending refund needs attention. An Answer always writes,
	//      because it moves the counter.
	//   3. Refuse a move that domain.RefundMove does not give w.By while the
	//      refund ID stays the same. The first request never moves a failed
	//      refund, and moves a succeeded one only to failed.
	//   4. Allow any status with a new refund ID: a new refund starts over.
	if cur.StripeRefundID != w.ExpectedPriorRefundID || cur.RefundAttemptSeq != w.ExpectedSeq ||
		(w.ExpectedStatus != "" && cur.RefundStatus != w.ExpectedStatus) {
		slog.WarnContext(ctx, "refused stale refund-status write (identity, counter or status moved)",
			"credit_note_id", id, "row_refund_id", cur.StripeRefundID,
			"writer_expected", w.ExpectedPriorRefundID, "row_seq", cur.RefundAttemptSeq,
			"writer_seq", w.ExpectedSeq, "row_status", string(cur.RefundStatus),
			"writer_status", string(w.ExpectedStatus), "attempted", string(w.Status))
		if emit != nil {
			if err := emit(tx, cur, cur.RefundStatus, false); err != nil {
				return fmt.Errorf("audit emission: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		return refundNotRecorded(ctx, id, w, cur.StripeRefundID)
	}
	newID := cur.StripeRefundID
	if w.StripeRefundID != "" {
		newID = w.StripeRefundID
	}
	sameIdentity := newID == cur.StripeRefundID
	if sameIdentity && w.Status == cur.RefundStatus && !w.Answer {
		if emit != nil {
			if err := emit(tx, cur, cur.RefundStatus, false); err != nil {
				return fmt.Errorf("audit emission: %w", err)
			}
		}
		return tx.Commit()
	}
	if sameIdentity && w.Status != cur.RefundStatus && !domain.RefundMove(cur.RefundStatus, w.Status, w.By) {
		slog.WarnContext(ctx, "refused same-refund status regression",
			"credit_note_id", id, "stripe_refund_id", cur.StripeRefundID,
			"current", string(cur.RefundStatus), "attempted", string(w.Status))
		if emit != nil {
			if err := emit(tx, cur, cur.RefundStatus, false); err != nil {
				return fmt.Errorf("audit emission: %w", err)
			}
		}
		return tx.Commit()
	}

	var seqStep int64
	if w.Answer {
		seqStep = 1
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE credit_notes SET refund_status=$1, stripe_refund_id=COALESCE(NULLIF($2,''), stripe_refund_id),
			refund_unknown_key=NULLIF($3,''), refund_attempt_seq=refund_attempt_seq+$4, updated_at=$5
		WHERE id=$6`,
		w.Status, w.StripeRefundID, w.UnknownKey, seqStep, clock.Now(ctx), id); err != nil {
		return err
	}

	updated := cur
	updated.RefundAttemptSeq += seqStep
	updated.RefundStatus = w.Status
	updated.StripeRefundID = newID
	updated.RefundUnknownKey = w.UnknownKey
	changed := updated.RefundStatus != cur.RefundStatus || updated.StripeRefundID != cur.StripeRefundID
	if emit != nil {
		if err := emit(tx, updated, cur.RefundStatus, changed); err != nil {
			return fmt.Errorf("audit emission: %w", err)
		}
	}
	return tx.Commit()
}

// RefundNotRecordedError reports a refund that Stripe made and no credit note
// holds. Its write was skipped, because the note saved another refund or
// answer while the request ran.
type RefundNotRecordedError struct {
	CreditNoteID string
	RefundID     string // the refund Stripe returned
	HeldRefundID string // the refund the note holds instead, if any
}

// Error is the message the operator reads.
func (e *RefundNotRecordedError) Error() string {
	held := "no refund"
	if e.HeldRefundID != "" {
		held = "refund " + e.HeldRefundID
	}
	return fmt.Sprintf("Stripe made refund %s for this credit note, but the note recorded another answer while the request ran and holds %s, so no credit note records %s. Look %s up in Stripe before you refund this payment again.",
		e.RefundID, held, e.RefundID, e.RefundID)
}

// Is makes the API answer 409 invalid_state with this message. Only Retry
// refund returns it. A 409 is not saved under an Idempotency-Key, so the
// operator can press again, and that press finds the refund at Stripe.
func (e *RefundNotRecordedError) Is(target error) bool { return target == errs.ErrInvalidState }

// refundNotRecorded checks a skipped write. When it carried a refund from
// Stripe that the note does not hold, no note holds that refund: it logs an
// error and returns *RefundNotRecordedError. Otherwise it returns nil.
//
// This is rare, because Retry refund first claims the note as unknown, and two
// presses of it that read the same counter send the same key. It can still
// happen when:
//
//   - a press read the note before another press's answer was saved, and sends
//     a key whose answer Stripe no longer has. Stripe then runs the request
//     again and can make a refund;
//   - an old and a new version of Hardcount run at once during an upgrade, and
//     the old one, which sends other keys, saves its refund first;
//   - it is a false alarm: another press saved this same refund, it failed,
//     and a newer one was saved, all before this press read the refund's
//     status.
func refundNotRecorded(ctx context.Context, id string, w RefundStatusWrite, held string) error {
	if !w.Answer || w.StripeRefundID == "" || w.StripeRefundID == w.ExpectedPriorRefundID || w.StripeRefundID == held {
		return nil
	}
	err := &RefundNotRecordedError{CreditNoteID: id, RefundID: w.StripeRefundID, HeldRefundID: held}
	slog.ErrorContext(ctx, "a refund Stripe made is on no credit note", "credit_note_id", id,
		"stripe_refund_id", w.StripeRefundID, "held_refund_id", held, "error", err)
	return err
}

// validate checks that UnknownKey is there exactly when the status is unknown.
// Without a key Retry refund has nothing to send again. With a key on another
// status, it would repeat a request whose result is known.
func (w RefundStatusWrite) validate() error {
	if (w.Status == domain.RefundUnknown) != (w.UnknownKey != "") {
		return fmt.Errorf("refund status write: status %q with unknown key %q: the key goes with status unknown and only with it", w.Status, w.UnknownKey)
	}
	return nil
}

// SetTaxReversalPending implements Store. It leaves updated_at alone, for the
// reason on SetTaxTransaction.
func (s *PostgresStore) SetTaxReversalPending(ctx context.Context, tenantID, id string, pending bool) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	_, err = tx.ExecContext(ctx, `
		UPDATE credit_notes SET tax_reversal_pending=$1 WHERE id=$2`,
		pending, id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ListPendingCreditNoteTaxReversal implements Store. It needs no age limit:
// the note is marked in the statement that issues it, and the mark clears only
// when the reversal is saved.
//
// Notes that never failed come first, then those whose next try has waited
// longest. The list is cut at batch across all tenants, so notes that keep
// failing must let the others through.
func (s *PostgresStore) ListPendingCreditNoteTaxReversal(ctx context.Context, batch int, livemode bool) ([]domain.CreditNote, error) {
	if batch <= 0 {
		batch = 50
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `SELECT `+cnReadCols+`
		FROM credit_notes
		WHERE livemode = $1
		  AND status = 'issued'
		  AND tax_reversal_pending
		  AND (tax_reversal_next_try_at IS NULL OR tax_reversal_next_try_at <= now())
		  AND EXISTS (
		        SELECT 1 FROM invoices i
		        WHERE i.id = credit_notes.invoice_id
		          AND i.tenant_id = credit_notes.tenant_id
		          AND COALESCE(i.tax_transaction_id, '') <> ''
		      )
		ORDER BY tax_reversal_next_try_at ASC NULLS FIRST, updated_at ASC
		LIMIT $2`, livemode, batch)
	if err != nil {
		return nil, err
	}
	return s.scanNotes(rows)
}

// insertLineItemTx inserts one line of a note, on the transaction that inserts
// the note.
func (s *PostgresStore) insertLineItemTx(ctx context.Context, tx *sql.Tx, tenantID string, item domain.CreditNoteLineItem) (domain.CreditNoteLineItem, error) {
	id := postgres.NewID("hc_cnli")
	now := clock.Now(ctx)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO credit_note_line_items (id, credit_note_id, tenant_id,
			description, quantity, unit_amount_cents, amount_cents, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
	`, id, item.CreditNoteID, tenantID, item.Description, item.Quantity, item.UnitAmountCents, item.AmountCents, now)
	if err != nil {
		return domain.CreditNoteLineItem{}, err
	}
	item.ID = id
	item.TenantID = tenantID
	item.CreatedAt = now
	return item, nil
}

func (s *PostgresStore) ListLineItems(ctx context.Context, tenantID, creditNoteID string) ([]domain.CreditNoteLineItem, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT id, credit_note_id, tenant_id, COALESCE(invoice_line_item_id,''),
			description, quantity, unit_amount_cents, amount_cents, created_at
		FROM credit_note_line_items WHERE credit_note_id = $1
		ORDER BY created_at ASC, id ASC
	`, creditNoteID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var items []domain.CreditNoteLineItem
	for rows.Next() {
		var item domain.CreditNoteLineItem
		if err := rows.Scan(&item.ID, &item.CreditNoteID, &item.TenantID, &item.InvoiceLineItemID,
			&item.Description, &item.Quantity, &item.UnitAmountCents, &item.AmountCents, &item.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// creditNoteSort is the ?sort keys of the list, with the default, created_at,
// first. The handler refuses any other with a 422.
var creditNoteSort = listorder.New(
	listorder.Key{Name: "created_at", Column: "created_at"},
	listorder.Key{Name: "credit_note_number", Column: "credit_note_number"},
	listorder.Key{Name: "total_cents", Column: "total_cents"},
	listorder.Key{Name: "amount", Column: "total_cents"},
	listorder.Key{Name: "status", Column: "status"},
	listorder.Key{Name: "issued_at", Column: "issued_at"},
)

// creditNoteNewestFirst is the list's default order, for reads that take no
// ?sort.
const creditNoteNewestFirst = "created_at DESC, id DESC"

// creditNoteOrderBy returns the list's ORDER BY clause. Rows that tie are
// ordered by ID, in the same direction.
func creditNoteOrderBy(sort, dir string) (string, error) {
	return creditNoteSort.OrderBy(sort, dir, "id")
}
