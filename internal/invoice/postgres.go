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

// OutboxEnqueuer queues a webhook event in the caller's transaction, so the
// event and the change it tells of commit together (ADR-040).
// *webhook.OutboxStore implements it.
type OutboxEnqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// SetOutboxEnqueuer sets where the store queues its webhook events. Each
// change has one writer here, which queues its event, so the event goes out
// once whoever made the change. Without it, as in unit tests, no event is
// queued. The server does not start without it (wired.Must).
func (s *PostgresStore) SetOutboxEnqueuer(o OutboxEnqueuer) { s.outbox = o }

// CommitFunder grants the credit that a top-up sells, in the top-up's currency
// (ADR-129). expiresAt is nil for credit that does not expire. payInvoice
// calls it in the payment's transaction, so the grant commits with the payment
// (ADR-078). *credit.Service implements it.
type CommitFunder interface {
	GrantCommitForInvoiceTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, invoiceID, invoiceNumber, currency string, amountCents int64, expiresAt *time.Time) (domain.CreditLedgerEntry, error)
	// LockCustomerCreditTx takes the customer's credit lock. The grant takes
	// it too, but later than the lock order of payInvoice allows.
	LockCustomerCreditTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string) error
}

// errCommitLineAlone refuses a line that buys credit beside any other line
// (ADR-078).
func errCommitLineAlone() error {
	return errs.Invalid("commit_granted_cents", "a commit line must be the only line on its invoice; put other charges on a separate invoice")
}

// SetCommitFunder sets what grants a top-up's credit (ADR-078).
func (s *PostgresStore) SetCommitFunder(f CommitFunder) { s.commitFunder = f }

// SetInvoiceNumberer sets what gives a top-up its number when its payment
// issues it.
func (s *PostgresStore) SetInvoiceNumberer(n InvoiceNumberer) { s.numberer = n }

// DisputeLossRecorder writes the credit note for a lost dispute on a top-up's
// own payment, in the transaction of RecordStripeDispute. The note says that
// the bank returned the money, and takes back the unused credit it paid for.
// *creditnote.Service implements it.
//
// UnbilledUsageCents reads the customer's usage that is not invoiced yet. Call
// it before the transaction. RevokeForLostDisputeTx returns the note's ID, or
// "" when the payment's credit notes already return all of it.
type DisputeLossRecorder interface {
	UnbilledUsageCents(ctx context.Context, tenantID string, inv domain.Invoice) (int64, error)
	RevokeForLostDisputeTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, d domain.InvoiceDispute, unbilledCents int64) (creditNoteID string, err error)
}

// SetDisputeLossRecorder sets what writes the credit note of a lost dispute.
// The credit-note service is built after this store, so it cannot be given to
// the constructor.
func (s *PostgresStore) SetDisputeLossRecorder(r DisputeLossRecorder) { s.disputeLoss = r }

// SetEncryptor sets the key that encrypts the hosted page's token, and the
// buyer's details on an issued invoice. The token is stored encrypted so that
// its link can be shown again. A token is looked up by its hash, which needs
// no key.
//
// Without a key both are stored as plain text, as in development.
func (s *PostgresStore) SetEncryptor(enc *crypto.Encryptor) {
	if enc == nil {
		enc = crypto.NewNoop()
	}
	s.enc = enc
}

// decryptScanner decrypts public_token_encrypted as it is read, so
// inv.PublicToken has the plain token.
type decryptScanner struct {
	enc *crypto.Encryptor
	dst *string
}

// encodeToken returns the two stored forms of a token: encrypted, and its
// hash. Both are empty for an empty token. When encrypting fails, the hash is
// still returned, so the link works, but Hardcount cannot show or email it
// until the operator makes a new one.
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

// The names of the unique indexes on invoices, for mapInvoiceUniqueViolation.
const (
	idxInvoicesBillingPeriodDedup  = "idx_invoices_billing_period_dedup"
	idxInvoicesInvoiceNumberUnique = "invoices_tenant_id_livemode_invoice_number_key"
	idxInvoicesPublicTokenUnique   = "idx_invoices_public_token_hash"
)

// mapInvoiceUniqueViolation turns a unique violation into an error that says
// which index refused the invoice. It returns nil for any other error, and the
// caller then returns the original.
func mapInvoiceUniqueViolation(err error, inv domain.Invoice) error {
	if !postgres.IsUniqueViolation(err) {
		return nil
	}
	switch postgres.UniqueViolationConstraint(err) {
	case idxInvoicesBillingPeriodDedup:
		// Name the period by its last day, as everywhere else, because the
		// stored end is the day after. The existing invoice has the same
		// subscription and period, so the zone of the one being written is
		// right for both. An empty zone means UTC.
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
		// Two random tokens are never equal in practice. Refuse if it happens,
		// because the link would open another invoice.
		return errs.AlreadyExists("public_token",
			"public token collision — regenerate").WithCode("invoice_public_token_collision")
	}
	// An index with no case above: name it, so the operator and the logs can
	// tell what refused the invoice.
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

// qualifiedInvCols returns invCols with each column prefixed by a table alias.
// In a JOIN, Postgres refuses a bare column such as id because it is
// ambiguous. qualifiedSubCols in internal/subscription does the same.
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

// splitTopLevelCommas splits a column list on the commas outside parentheses,
// so that COALESCE(a, ”) stays one column.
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

// InvoiceTerminalState says how a queued email's invoice ended: "paid",
// "voided", "uncollectible", or "gone" when there is no such invoice. It is ""
// while the invoice is open. The email dispatcher skips an email that this
// makes pointless.
func (s *PostgresStore) InvoiceTerminalState(ctx context.Context, tenantID, invoiceNumber string) (string, error) {
	return s.invoiceTerminalState(ctx, tenantID, `invoice_number = $1`, invoiceNumber)
}

// InvoiceTerminalStateByID is InvoiceTerminalState by the invoice's ID, for
// the email that offers a top-up, which has no number yet.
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

// GetTx is Get in the caller's transaction, without a lock. A credit note that
// is written as part of a cancel or an item change reads its invoice here, so
// it needs no second connection while the locks are held (ADR-139). The tenant
// is the transaction's own, so the argument is not used.
func (s *PostgresStore) GetTx(ctx context.Context, tx *sql.Tx, _ string, id string) (domain.Invoice, error) {
	var inv domain.Invoice
	err := tx.QueryRowContext(ctx, `SELECT `+invCols+` FROM invoices WHERE id = $1`, id).
		Scan(s.scanInvDest(&inv)...)
	if err == sql.ErrNoRows {
		return domain.Invoice{}, errs.ErrNotFound
	}
	return inv, err
}

// updateOrReread runs one UPDATE of an invoice in a new transaction. It
// returns the changed row and true. When the WHERE matches nothing, it returns
// the invoice as it is and false, or errs.ErrNotFound when there is none.
//
// updateSQL must change only the invoice id, and end in RETURNING invCols.
// args fill its placeholders.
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

// LockInvoiceRowTx locks the invoice in the caller's transaction and returns
// it as it is under the lock. A writer that decides by the payment state takes
// it first, because a payment or a void can change that state after an earlier
// read.
//
// The lock is FOR NO KEY UPDATE. It waits for every other writer of the
// invoice, and does not block the foreign-key checks of rows that reference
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

// scanNominalRate returns the rate, or nil when the column is NULL.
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
			total_amount_cents, currency,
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
			&item.Currency, &item.PriceID,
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

// invoicesMatching returns those of invoiceIDs whose invoice matches the
// predicate, which is a constant from package domain.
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

// ListAbandonedCustomerTopups implements Store. It is across tenants, so it
// filters by mode itself.
func (s *PostgresStore) ListAbandonedCustomerTopups(ctx context.Context, madeBy time.Time, after walk.Key, limit int) ([]domain.Invoice, error) {
	livemode, err := postgres.Livemode(ctx)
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
	`, livemode, madeBy, after.At, after.ID, limit)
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

// openBillTo decrypts the personal details in an issued invoice's copy of its
// buyer. stampIssuedPartiesTx encrypts them.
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

// SetInvoiceEmailedAt records that the automatic charge emailed the customer
// an invoice that no card can pay. It is set after the email is queued. The
// next charge runs check it under the invoice's charge hold, so the customer
// gets one email and not one per run.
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

// SetPublicToken implements Store.
func (s *PostgresStore) SetPublicToken(ctx context.Context, tenantID, invoiceID, token string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	encToken, tokenHash := s.encodeToken(token)
	// Use the database's time and not ctx's, because a new link is not a
	// billing event. SetPaymentCard does the same.
	res, err := tx.ExecContext(ctx, `
		UPDATE invoices SET public_token_encrypted = $1, public_token_hash = $2, updated_at = now()
		WHERE id = $3 AND (status <> 'draft' OR billing_reason = 'topup')
	`, postgres.NullableString(encToken), postgres.NullableString(tokenHash), invoiceID)
	if err != nil {
		if postgres.IsUniqueViolation(err) {
			// As in mapInvoiceUniqueViolation: two equal tokens would open the
			// wrong invoice.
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

// GetByPublicToken implements Store. It reads across tenants (TxBypass),
// because the tenant is not known before the invoice is found.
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
