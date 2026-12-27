package invoice

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/crypto"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/walk"
)

type PostgresStore struct {
	db           *postgres.DB
	enc          *crypto.Encryptor
	outbox       OutboxEnqueuer
	commitFunder CommitFunder
	numberer     InvoiceNumberer
	disputeLoss  DisputeLossRecorder
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db, enc: crypto.NewNoop()}
}

// OutboxEnqueuer enqueues an outbound webhook event inside the caller's tx, so
// the event is persisted atomically with the state change (ADR-040 transactional
// outbox). Satisfied by *webhook.OutboxStore; declared as a narrow consumer-side
// interface so the invoice store needs no webhook import.
type OutboxEnqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// SetOutboxEnqueuer wires the webhook events the store queues in the
// transaction of their change: every invoice.* event (postgres_events.go
// and the paid flip) and the payment.* events its writers own. Each
// transition queues its event in its one store writer, so the event goes
// out once whichever path made the change. With none, as in unit
// tests, no event is queued; wired.Must stops the server from starting that
// way.
func (s *PostgresStore) SetOutboxEnqueuer(o OutboxEnqueuer) { s.outbox = o }

// CommitFunder grants a prepaid-commit credit block, in the funding invoice's
// currency (ADR-129), on the caller's tx, expiring at expiresAt (nil: never).
// A top-up's payment calls it inside the settle transaction
// (payInvoice), so the grant commits or rolls back with the
// payment (ADR-078 D2). Satisfied by *credit.Service; declared consumer-side
// so the invoice store needs no credit import.
type CommitFunder interface {
	GrantCommitForInvoiceTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, invoiceID, invoiceNumber, currency string, amountCents int64, expiresAt *time.Time) (domain.CreditLedgerEntry, error)
	// LockCustomerCreditTx takes the customer's credit lock, which the grant
	// takes too, so a caller can take it in its place in the lock order.
	LockCustomerCreditTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string) error
}

// errCommitLineAlone refuses a commit line beside any other line: an invoice
// that buys prepaid credit buys nothing else (ADR-078).
func errCommitLineAlone() error {
	return errs.Invalid("commit_granted_cents", "a commit line must be the only line on its invoice; put other charges on a separate invoice")
}

// SetCommitFunder wires commit-grant funding (ADR-078).
func (s *PostgresStore) SetCommitFunder(f CommitFunder) { s.commitFunder = f }

// SetInvoiceNumberer wires the number a top-up takes when its payment
// issues it.
func (s *PostgresStore) SetInvoiceNumberer(n InvoiceNumberer) { s.numberer = n }

// DisputeLossRecorder writes the credit note that records a lost dispute on
// a top-up's own payment, on the dispute recorder's transaction
// (RecordStripeDispute): money returned by the customer's bank, revoking
// the unused credit it paid for. UnbilledUsageCents reads the customer's usage
// not invoiced yet, before the transaction.
// RevokeForLostDisputeTx returns the note's id, or "" when the payment's
// credit notes already return all of it. Satisfied by *creditnote.Service;
// declared consumer-side so the invoice store needs no creditnote import.
type DisputeLossRecorder interface {
	UnbilledUsageCents(ctx context.Context, tenantID string, inv domain.Invoice) (int64, error)
	RevokeForLostDisputeTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, d domain.InvoiceDispute, unbilledCents int64) (creditNoteID string, err error)
}

// SetDisputeLossRecorder wires the credit note of a lost dispute on a
// top-up. A setter, because the credit-note service is built after this
// store.
func (s *PostgresStore) SetDisputeLossRecorder(r DisputeLossRecorder) { s.disputeLoss = r }

// SetEncryptor wires AES-256-GCM encryption for the hosted-invoice public_token
// at rest. When set (non-noop), the raw token is encrypted before storage and
// decrypted on read so the hosted URL can be rebuilt on re-send; lookups go
// through the SHA-256 blind index (public_token_hash) which never needs the key.
// Without it, public_token_encrypted holds plaintext (dev/migration parity) —
// the blind index still hides the raw token from a snapshot of the hash column.
func (s *PostgresStore) SetEncryptor(enc *crypto.Encryptor) {
	if enc == nil {
		enc = crypto.NewNoop()
	}
	s.enc = enc
}

// decryptScanner is a sql.Scanner that decrypts the public_token_encrypted
// column into a plain string on read, so inv.PublicToken stays populated for
// the e-mail/checkout-URL paths without those callers knowing about encryption.
type decryptScanner struct {
	enc *crypto.Encryptor
	dst *string
}

// encodeToken returns the (encrypted, hash) pair to persist for a raw hosted-
// invoice token. Empty token → empty pair. Encryption failure (real key
// misconfigured) is non-fatal: the hash is still stored so lookups work; only
// the re-send URL is degraded until the token is rotated.
func (s *PostgresStore) encodeToken(rawToken string) (encrypted, hash string) {
	if rawToken == "" {
		return "", ""
	}
	hash = HashPublicToken(rawToken)
	if ct, err := s.enc.Encrypt(rawToken); err == nil {
		encrypted = ct
	}
	return encrypted, hash
}

func (d decryptScanner) Scan(src any) error {
	var ct string
	switch v := src.(type) {
	case nil:
		*d.dst = ""
		return nil
	case []byte:
		ct = string(v)
	case string:
		ct = v
	default:
		return fmt.Errorf("decryptScanner: unexpected source type %T", src)
	}
	if ct == "" {
		*d.dst = ""
		return nil
	}
	pt, err := d.enc.Decrypt(ct)
	if err != nil {
		return fmt.Errorf("decrypt public_token: %w", err)
	}
	*d.dst = pt
	return nil
}

// Unique-index names on the invoices table. Constants instead of inline
// string literals so the constraint-name router in mapInvoiceUniqueViolation
// is type-checked against actual index names — a typo here surfaces in
// integration tests, not as a silent fall-through to the generic
// "unknown constraint" branch.
const (
	idxInvoicesBillingPeriodDedup  = "idx_invoices_billing_period_dedup"
	idxInvoicesInvoiceNumberUnique = "invoices_tenant_id_livemode_invoice_number_key"
	idxInvoicesPublicTokenUnique   = "idx_invoices_public_token_hash"
)

// mapInvoiceUniqueViolation routes a Postgres unique-violation error to
// a structured DomainError tagged with the constraint that fired, so a
// caller can tell which one it was (feedback_no_silent_fallbacks).
//
// Returns nil if err isn't a unique violation; caller passes the
// original err through unchanged in that case.
func mapInvoiceUniqueViolation(err error, inv domain.Invoice) error {
	if !postgres.IsUniqueViolation(err) {
		return nil
	}
	switch postgres.UniqueViolationConstraint(err) {
	case idxInvoicesBillingPeriodDedup:
		// Name the period the way every other surface shows it: inclusive
		// last day ("Nov 1, 2026 – Nov 30, 2026"), not the stored exclusive
		// end. The conflicting row has the same subscription and period, and
		// the org zone is stamped on both (ADR-077), so the zone of the row
		// being written stands in for it. Empty (legacy) falls back to UTC.
		btz := domain.LoadLocationOrUTC(inv.BillingTimezone)
		period := domain.FormatInclusivePeriod(inv.BillingPeriodStart, inv.BillingPeriodEnd, btz)
		if period == "" {
			period = inv.BillingPeriodStart.In(btz).Format("Jan 2, 2006")
		}
		return errs.AlreadyExists("billing_period",
			fmt.Sprintf("invoice already exists for subscription %q period %s",
				inv.SubscriptionID, period)).WithCode(errs.CodeInvoiceBillingPeriodTaken)
	case idxInvoicesInvoiceNumberUnique:
		return errs.AlreadyExists("invoice_number",
			fmt.Sprintf("invoice number %q already exists", inv.InvoiceNumber)).WithCode("invoice_number_taken")
	case idxInvoicesPublicTokenUnique:
		// 256-bit random token collision is astronomically unlikely; if
		// it ever fires, fail loudly rather than re-use the existing
		// row (would expose another invoice via the duplicate URL).
		return errs.AlreadyExists("public_token",
			"public token collision — regenerate").WithCode("invoice_public_token_collision")
	}
	// Unknown constraint — surface the constraint name in the message
	// so the operator + logs identify what fired, instead of squashing
	// into a generic "already exists" that the caller misroutes.
	return errs.AlreadyExists("",
		fmt.Sprintf("unique constraint %q violated on invoice insert",
			postgres.UniqueViolationConstraint(err))).WithCode("invoice_unique_violation")
}

const invCols = `id, tenant_id, customer_id, COALESCE(subscription_id,''), COALESCE(invoice_number,''), status,
	payment_status, currency, subtotal_cents, discount_cents, tax_amount_cents, tax_rate,
	COALESCE(tax_name,''), COALESCE(tax_country,''), COALESCE(tax_id,''),
	total_amount_cents, amount_due_cents, amount_paid_cents, credits_applied_cents,
	billing_period_start, billing_period_end, issued_at, due_at, paid_at, voided_at, uncollectible_at,
	COALESCE(stripe_payment_intent_id,''), COALESCE(last_payment_error,''),
	auto_charge_pending, net_payment_term_days, COALESCE(memo,''), COALESCE(footer,''),
	created_at, updated_at,
	tax_provider, tax_calculation_id, COALESCE(tax_transaction_id,''),
	tax_reverse_charge, tax_exempt_reason,
	tax_next_retry_at,
	COALESCE(payment_card_brand,''), COALESCE(payment_card_last4,''),
	COALESCE(public_token_encrypted,''), COALESCE(billing_reason,''),
	tax_reversed_at,
	COALESCE(payment_anomaly_kind,''), COALESCE(payment_anomaly_payment_intent_id,''), COALESCE(payment_anomaly_captured_cents,0),
	COALESCE(billing_timezone,''), charge_attempt_seq,
	COALESCE(provider_payment_status,''), provider_synced_at,
	bill_to_snapshot, supplier_snapshot, paid_out_of_band, invoice_emailed_at,
	tax_inclusive, customer_started`

// qualifiedInvCols returns invCols with every column reference prefixed
// by the given table alias, for a query that names invoices by an alias.
// In a JOIN, an unqualified column such as `id` or `tenant_id` is
// ambiguous and Postgres rejects the query with SQLSTATE 42702.
//
// Mirrors qualifiedSubCols in internal/subscription/postgres.go;
// kept package-local to keep invCols a single source of truth.
func qualifiedInvCols(alias string) string {
	var b strings.Builder
	for i, col := range splitTopLevelCommas(invCols) {
		if i > 0 {
			b.WriteString(", ")
		}
		col = strings.TrimSpace(col)
		if strings.HasPrefix(col, "COALESCE(") {
			closing := strings.IndexByte(col, ')')
			inner := col[len("COALESCE("):closing]
			parts := strings.SplitN(inner, ",", 2)
			b.WriteString("COALESCE(")
			b.WriteString(alias)
			b.WriteByte('.')
			b.WriteString(strings.TrimSpace(parts[0]))
			if len(parts) == 2 {
				b.WriteString(",")
				b.WriteString(parts[1])
			}
			b.WriteString(col[closing:])
			continue
		}
		b.WriteString(alias)
		b.WriteByte('.')
		b.WriteString(col)
	}
	return b.String()
}

// splitTopLevelCommas splits a column list on commas that are NOT
// inside parentheses (so COALESCE(a, ”) stays as one column).
func splitTopLevelCommas(s string) []string {
	var out []string
	depth := 0
	start := 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

// InvoiceTerminalState reports the terminal state a queued email's invoice
// has reached — "" when it is still live, otherwise "paid", "voided",
// "uncollectible", or "gone" (row deleted). The email dispatcher skips an
// email that the state has made obsolete.
func (s *PostgresStore) InvoiceTerminalState(ctx context.Context, tenantID, invoiceNumber string) (string, error) {
	return s.invoiceTerminalState(ctx, tenantID, `invoice_number = $1`, invoiceNumber)
}

// InvoiceTerminalStateByID is InvoiceTerminalState by the invoice's id, for
// an email naming an invoice with no number: a top-up's offer, which is stale
// once the top-up is paid ("paid") or withdrawn ("voided").
func (s *PostgresStore) InvoiceTerminalStateByID(ctx context.Context, tenantID, invoiceID string) (string, error) {
	return s.invoiceTerminalState(ctx, tenantID, `id = $1`, invoiceID)
}

func (s *PostgresStore) invoiceTerminalState(ctx context.Context, tenantID, where, key string) (string, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return "", err
	}
	defer postgres.Rollback(tx)
	var status, paymentStatus string
	err = tx.QueryRowContext(ctx,
		`SELECT status, payment_status FROM invoices WHERE `+where, key,
	).Scan(&status, &paymentStatus)
	if err == sql.ErrNoRows {
		return "gone", nil
	}
	if err != nil {
		return "", err
	}
	switch {
	case paymentStatus == string(domain.PaymentSucceeded) || status == string(domain.InvoicePaid):
		return string(domain.InvoicePaid), nil
	case status == string(domain.InvoiceVoided):
		return string(domain.InvoiceVoided), nil
	case status == string(domain.InvoiceUncollectible):
		return string(domain.InvoiceUncollectible), nil
	}
	return "", nil
}

func (s *PostgresStore) Get(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Invoice{}, err
	}
	defer postgres.Rollback(tx)
	return s.GetTx(ctx, tx, tenantID, id)
}

// GetTx is Get on the caller's tenant transaction, with no lock. A credit
// note written on a cancel's or an item change's transaction reads its
// invoice here, so that transaction asks for no second connection while it
// holds its locks (ADR-139). tenantID is the transaction's own; RLS scopes
// the read.
func (s *PostgresStore) GetTx(ctx context.Context, tx *sql.Tx, _ string, id string) (domain.Invoice, error) {
	var inv domain.Invoice
	err := tx.QueryRowContext(ctx, `SELECT `+invCols+` FROM invoices WHERE id = $1`, id).
		Scan(s.scanInvDest(&inv)...)
	if err == sql.ErrNoRows {
		return domain.Invoice{}, errs.ErrNotFound
	}
	return inv, err
}

// updateOrReread runs one invoice UPDATE on a new tenant transaction and
// reports whether it applied. updateSQL must change invoice id and no other
// row, and end in RETURNING invCols; args fill its placeholders.
// If the UPDATE returns the row, updateOrReread returns it and true.
// If its WHERE matches no row, updateOrReread reads invoice id in the same
// transaction and returns it as it stands, and false.
// A missing invoice returns errs.ErrNotFound.
func (s *PostgresStore) updateOrReread(ctx context.Context, tenantID, id, updateSQL string, args ...any) (domain.Invoice, bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Invoice{}, false, err
	}
	defer postgres.Rollback(tx)

	var inv domain.Invoice
	applied := true
	err = tx.QueryRowContext(ctx, updateSQL, args...).Scan(s.scanInvDest(&inv)...)
	if err == sql.ErrNoRows {
		applied = false
		inv, err = s.GetTx(ctx, tx, tenantID, id)
	}
	if err != nil {
		return domain.Invoice{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Invoice{}, false, err
	}
	return inv, applied, nil
}

// LockInvoiceRowTx locks the invoice row on the caller's tx and returns it as it
// is under the lock. A writer that decides from the payment state takes it
// first, since a settle or a void can move that state after an earlier read:
// a payment (payInvoice), the zero-due settle, and creditnote's three writers
// of a refund made in Stripe. FOR NO KEY UPDATE waits for every other writer
// of the row, and does not block the foreign-key checks of rows that reference
// it.
func (s *PostgresStore) LockInvoiceRowTx(ctx context.Context, tx *sql.Tx, tenantID, id string) (domain.Invoice, error) {
	var inv domain.Invoice
	err := tx.QueryRowContext(ctx,
		`SELECT `+invCols+` FROM invoices WHERE id = $1 AND tenant_id = $2 FOR NO KEY UPDATE`,
		id, tenantID).Scan(s.scanInvDest(&inv)...)
	if err == sql.ErrNoRows {
		return domain.Invoice{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("lock invoice: %w", err)
	}
	return inv, nil
}

// scanNominalRate converts a scanned nullable NUMERIC into the optional
// nominal per-unit rate pointer (nil when the column is NULL).
func scanNominalRate(n decimal.NullDecimal) *decimal.Decimal {
	if !n.Valid {
		return nil
	}
	d := n.Decimal
	return &d
}

func (s *PostgresStore) ListLineItems(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceLineItem, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT id, invoice_id, tenant_id, line_type, COALESCE(meter_id,''), description,
			quantity, unit_amount_cents, amount_cents, tax_rate, tax_amount_cents,
			total_amount_cents, currency, COALESCE(pricing_mode,''),
			COALESCE(price_id,''), billing_period_start, billing_period_end,
			created_at, tax_jurisdiction, tax_code, tax_reason, quantity_decimal,
			commit_granted_cents, nominal_unit_amount_decimal, COALESCE(meter_unit,''), dimension_match,
			credit_valid_days
		FROM invoice_line_items WHERE invoice_id = $1
		ORDER BY created_at ASC, id ASC
	`, invoiceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var items []domain.InvoiceLineItem
	for rows.Next() {
		var item domain.InvoiceLineItem
		var match []byte
		var nominal decimal.NullDecimal
		if err := rows.Scan(&item.ID, &item.InvoiceID, &item.TenantID, &item.LineType,
			&item.MeterID, &item.Description, &item.Quantity, &item.UnitAmountCents,
			&item.AmountCents, &item.TaxRate, &item.TaxAmountCents, &item.TotalAmountCents,
			&item.Currency, &item.PricingMode, &item.PriceID,
			&item.BillingPeriodStart, &item.BillingPeriodEnd, &item.CreatedAt,
			&item.TaxJurisdiction, &item.TaxCode, &item.TaxabilityReason, &item.QuantityDecimal,
			&item.CommitGrantedCents, &nominal, &item.MeterUnit, &match, &item.CreditValidDays); err != nil {
			return nil, err
		}
		item.NominalUnitAmountDecimal = scanNominalRate(nominal)
		if len(match) > 0 {
			if err := json.Unmarshal(match, &item.DimensionMatch); err != nil {
				return nil, fmt.Errorf("decode dimension_match of line %s: %w", item.ID, err)
			}
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// invoicesMatching returns the ids, of invoiceIDs, whose invoice matches the
// SQL predicate, a constant from package domain.
func (s *PostgresStore) invoicesMatching(ctx context.Context, tenantID string, invoiceIDs []string, predicate string) (map[string]bool, error) {
	out := make(map[string]bool, len(invoiceIDs))
	if len(invoiceIDs) == 0 {
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `SELECT id FROM invoices WHERE id = ANY($1::text[]) AND `+predicate, invoiceIDs)
	if err != nil {
		return nil, err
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

// ListAbandonedCustomerTopups is the scheduler's list of unpaid top-ups
// customers started (Service.WithdrawAbandonedTopups). TxBypass crosses
// tenants, so the mode is filtered here. It leaves out a top-up whose payment
// may be under way: a charge whose result is not known yet, a charge hold,
// or a hosted payment page the sweep has not settled.
func (s *PostgresStore) ListAbandonedCustomerTopups(ctx context.Context, madeBy time.Time, after walk.Key, limit int) ([]domain.Invoice, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT `+invCols+` FROM invoices i
		WHERE i.customer_started AND i.status = 'draft' AND i.billing_reason = 'topup'
		  AND i.livemode = $1
		  AND i.created_at <= $2
		  AND `+domain.PaymentNotInFlightSQL("i")+`
		  AND `+domain.ChargeHoldFreeSQL("i")+`
		  AND NOT `+domain.HostedPaymentUnsettledSQL("i.id")+`
		  AND (i.created_at, i.id) > ($3, $4)
		ORDER BY i.created_at, i.id
		LIMIT $5
	`, live, madeBy, after.At, after.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("list abandoned customer top-ups: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []domain.Invoice
	for rows.Next() {
		var inv domain.Invoice
		if err := rows.Scan(s.scanInvDest(&inv)...); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// openBillTo decrypts the PII fields of a scanned bill-to copy, so readers
// and the API get plaintext (stampIssuedPartiesTx seals them).
func (s *PostgresStore) openBillTo(b domain.DocumentBillTo) (domain.DocumentBillTo, error) {
	return b.Open(s.enc)
}

func (s *PostgresStore) scanInvDest(inv *domain.Invoice) []any {
	return []any{
		&inv.ID, &inv.TenantID, &inv.CustomerID, &inv.SubscriptionID, &inv.InvoiceNumber,
		&inv.Status, &inv.PaymentStatus, &inv.Currency,
		&inv.SubtotalCents, &inv.DiscountCents, &inv.TaxAmountCents, &inv.TaxRate,
		&inv.TaxName, &inv.TaxCountry, &inv.TaxID,
		&inv.TotalAmountCents, &inv.AmountDueCents, &inv.AmountPaidCents, &inv.CreditsAppliedCents,
		&inv.BillingPeriodStart, &inv.BillingPeriodEnd,
		&inv.IssuedAt, &inv.DueAt, &inv.PaidAt, &inv.VoidedAt, &inv.UncollectibleAt,
		&inv.StripePaymentIntentID, &inv.LastPaymentError,
		&inv.AutoChargePending, &inv.NetPaymentTermDays, &inv.Memo, &inv.Footer,
		&inv.CreatedAt, &inv.UpdatedAt,
		&inv.TaxProvider, &inv.TaxCalculationID, &inv.TaxTransactionID,
		&inv.TaxReverseCharge, &inv.TaxExemptReason,
		&inv.TaxNextRetryAt,
		&inv.PaymentCardBrand, &inv.PaymentCardLast4,
		decryptScanner{enc: s.enc, dst: &inv.PublicToken}, (*string)(&inv.BillingReason),
		&inv.TaxReversedAt,
		&inv.PaymentAnomalyKind, &inv.PaymentAnomalyPaymentIntentID, &inv.PaymentAnomalyCapturedCents,
		&inv.BillingTimezone, &inv.ChargeAttemptSeq,
		&inv.ProviderPaymentStatus, &inv.ProviderSyncedAt,
		domain.SnapshotScanner[domain.DocumentBillTo]{Dst: &inv.BillToSnapshot, Open: s.openBillTo},
		domain.SnapshotScanner[domain.DocumentSupplier]{Dst: &inv.SupplierSnapshot},
		&inv.PaidOutOfBand, &inv.InvoiceEmailedAt,
		&inv.TaxInclusive, &inv.CustomerStarted,
	}
}

// SetInvoiceEmailedAt stamps the send-once marker for the invoice email the
// auto-charge collector sends when no card can pay the invoice. The collector
// stamps it after the email is queued and checks it, under the invoice's
// charge hold, so the invoice is emailed once, not once per visit.
func (s *PostgresStore) SetInvoiceEmailedAt(ctx context.Context, tenantID, invoiceID string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)
	res, err := tx.ExecContext(ctx, `
		UPDATE invoices SET invoice_emailed_at = $1 WHERE id = $2
	`, at, invoiceID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errs.ErrNotFound
	}
	return tx.Commit()
}

// SetPublicToken writes (or overwrites) the hosted-invoice-URL token of an
// invoice that is not a draft, or of a top-up. The token is the URL,
// non-guessable by design, so a rotation just swaps the column value. Other
// drafts carry no token: the status guard matches no row for one, and the
// caller gets ErrNotFound.
func (s *PostgresStore) SetPublicToken(ctx context.Context, tenantID, invoiceID, token string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	encToken, tokenHash := s.encodeToken(token)
	// Public-token rotation is an operational metadata write (re-issue a
	// hosted-invoice URL), not a billing-domain transition — stamp updated_at
	// wall-clock via SQL now(), matching SetPaymentCard.
	res, err := tx.ExecContext(ctx, `
		UPDATE invoices SET public_token_encrypted = $1, public_token_hash = $2, updated_at = now()
		WHERE id = $3 AND (status <> 'draft' OR billing_reason = 'topup')
	`, postgres.NullableString(encToken), postgres.NullableString(tokenHash), invoiceID)
	if err != nil {
		if postgres.IsUniqueViolation(err) {
			// 256 bits of entropy means collisions are astronomically unlikely,
			// but if one ever surfaces we want loud failure, not silent reuse
			// of another invoice's URL.
			return fmt.Errorf("set public token: collision: %w", err)
		}
		return fmt.Errorf("set public token: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return errs.ErrNotFound
	}
	return tx.Commit()
}

// GetByPublicToken resolves a hosted-invoice-URL token to its invoice row.
// The caller is unauthenticated (a public /invoice/{token} route), so we
// have to look up the tenant FROM the token before any tenant context can
// exist. Runs under TxBypass for exactly that reason; the token's 256 bits
// of entropy plus the UNIQUE index make cross-tenant probing infeasible.
// Empty token returns ErrNotFound rather than querying a null match.
func (s *PostgresStore) GetByPublicToken(ctx context.Context, token string) (domain.Invoice, bool, error) {
	if token == "" {
		return domain.Invoice{}, false, errs.ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return domain.Invoice{}, false, err
	}
	defer postgres.Rollback(tx)

	var (
		inv      domain.Invoice
		livemode bool
	)
	dest := append(s.scanInvDest(&inv), &livemode)
	err = tx.QueryRowContext(ctx, `SELECT `+invCols+`, livemode FROM invoices WHERE public_token_hash = $1`, HashPublicToken(token)).
		Scan(dest...)
	if err == sql.ErrNoRows {
		return domain.Invoice{}, false, errs.ErrNotFound
	}
	if err != nil {
		return domain.Invoice{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Invoice{}, false, err
	}
	return inv, livemode, nil
}
