package invoice

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// The writes that create, finalize and void an invoice.

// Void voids the invoice in one transaction. It locks the row, runs check,
// flips the invoice to voided, closes its open checkout claims, runs effects
// and queues invoice.voided. An error from check or effects, or a status that
// cannot be voided, rolls all of it back.
//
// check and effects get the row as locked, not the caller's earlier read, which a
// payment can have moved since (#975). check runs before the flip, because
// the flip closes the checkout claims a check may read
// (HostedPaymentUnsettledTx does). effects runs after the flip, on the same
// transaction, for writes that must commit with it, such as the credit
// reversal, so a void never leaves the customer's applied credit used up.
// Either may be nil.
//
// The write names the statuses a void may come from: a draft, a finalized
// invoice, or one written off before write-offs were removed. A paid
// invoice is never voided.
func (s *PostgresStore) Void(ctx context.Context, tenantID, id string, check, effects func(tx *sql.Tx, locked domain.Invoice) error) (domain.Invoice, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Invoice{}, err
	}
	defer postgres.Rollback(tx)

	var locked domain.Invoice
	if err := tx.QueryRowContext(ctx,
		`SELECT `+invCols+` FROM invoices WHERE id = $1 AND tenant_id = $2 FOR UPDATE`,
		id, tenantID).Scan(s.scanInvDest(&locked)...); err != nil {
		if err == sql.ErrNoRows {
			return domain.Invoice{}, errs.ErrNotFound
		}
		return domain.Invoice{}, fmt.Errorf("lock invoice to void it: %w", err)
	}
	if check != nil {
		if err := check(tx, locked); err != nil {
			return domain.Invoice{}, err
		}
	}
	// Clear the auto-charge flag and the charge hold in the same write:
	// nothing is left to collect. Callers refuse in check while a hold is
	// live, so the hold cleared here has ended.
	now := clock.Now(ctx)
	res, err := tx.ExecContext(ctx, `
		UPDATE invoices SET status = 'voided', voided_at = $1, updated_at = $1, auto_charge_pending = FALSE,
			auto_charge_claimed_until = NULL
		WHERE id = $2 AND status IN ('draft', 'finalized', 'uncollectible')`, now, id)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("void invoice: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return domain.Invoice{}, fmt.Errorf("void invoice: %w", err)
	} else if n == 0 {
		return domain.Invoice{}, errs.InvalidState(fmt.Sprintf(
			"cannot transition invoice to %s from %s", domain.InvoiceVoided, locked.Status))
	}
	// Close the invoice's open checkout claims in the same transaction: a
	// voided invoice cannot be paid (ADR-068; markPaidTx does the same).
	if _, err := tx.ExecContext(ctx, `
		UPDATE checkout_sessions SET status = 'invoice_settled', updated_at = now()
		WHERE invoice_id = $1 AND status = 'open'`, id); err != nil {
		return domain.Invoice{}, fmt.Errorf("close checkout claims on void: %w", err)
	}
	if effects != nil {
		if err := effects(tx, locked); err != nil {
			return domain.Invoice{}, err
		}
	}
	// The row is read again so the event shows what effects wrote. A void's tax
	// reversal stamps the row after the commit, so the event never carries
	// that stamp.
	var inv domain.Invoice
	if err := tx.QueryRowContext(ctx, `SELECT `+invCols+` FROM invoices WHERE id = $1`, id).Scan(s.scanInvDest(&inv)...); err != nil {
		return domain.Invoice{}, fmt.Errorf("read the invoice after its void: %w", err)
	}
	if err := s.enqueueInvoiceEventTx(ctx, tx, tenantID, domain.EventInvoiceVoided, inv, nil); err != nil {
		return domain.Invoice{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Invoice{}, err
	}
	return inv, nil
}

// FinalizeInput is the dates and the tax that Finalize writes on the draft it
// issues. The dates replace the ones the draft got when it was created.
type FinalizeInput struct {
	IssuedAt, DueAt time.Time
	Tax             domain.InvoiceTax
}

// Finalize issues an operator's draft in one transaction: the status and
// dates, the tax with its lines and totals, the copy of the buyer and seller
// (stampIssuedPartiesTx), onFinalized (the finalize audit row), the hosted-page
// token and invoice.finalized. It queues the invoice for collection when its
// payment is pending. An error leaves the draft as it was.
//
// The UPDATE changes only a draft. The caller read the draft before the tax was
// worked out, so another finalize or a void may have run since. The first to
// get the row lock wins, and the other is refused.
func (s *PostgresStore) Finalize(ctx context.Context, tenantID, id string, in FinalizeInput, onFinalized func(tx *sql.Tx, inv domain.Invoice) error) (domain.Invoice, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Invoice{}, err
	}
	defer postgres.Rollback(tx)

	var inv domain.Invoice
	err = tx.QueryRowContext(ctx, `
		UPDATE invoices SET status = 'finalized', issued_at = $1, due_at = $2, updated_at = $3,
			auto_charge_pending = (payment_status = 'pending' OR auto_charge_pending)
		WHERE id = $4 AND status = 'draft'
		RETURNING `+invCols,
		in.IssuedAt, in.DueAt, clock.Now(ctx), id,
	).Scan(s.scanInvDest(&inv)...)
	if errors.Is(err, sql.ErrNoRows) {
		var status domain.InvoiceStatus
		err = tx.QueryRowContext(ctx, `SELECT status FROM invoices WHERE id = $1`, id).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Invoice{}, errs.ErrNotFound
		}
		if err != nil {
			return domain.Invoice{}, err
		}
		return domain.Invoice{}, errNotADraft(status)
	}
	if err != nil {
		return domain.Invoice{}, err
	}
	if err := writeTaxTx(ctx, tx, id, in.Tax); err != nil {
		return domain.Invoice{}, err
	}
	if err := s.stampIssuedPartiesTx(ctx, tx, &inv, &in.Tax.Buyer); err != nil {
		return domain.Invoice{}, err
	}
	if onFinalized != nil {
		if err := onFinalized(tx, inv); err != nil {
			return domain.Invoice{}, err
		}
	}
	if inv, err = s.finalizedTx(ctx, tx, tenantID, inv); err != nil {
		return domain.Invoice{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Invoice{}, err
	}
	return inv, nil
}

// errNotADraft is the error Finalize gives for an invoice that is not a draft.
func errNotADraft(status domain.InvoiceStatus) error {
	return errs.InvalidState(fmt.Sprintf("can only finalize draft invoices, current status: %s", status))
}

// writeTaxTx writes an invoice's tax on tx: each line's tax, and the invoice's
// tax columns and totals. The caller holds the row lock.
func writeTaxTx(ctx context.Context, tx *sql.Tx, invoiceID string, t domain.InvoiceTax) error {
	for _, li := range t.Lines {
		if _, err := tx.ExecContext(ctx, `
			UPDATE invoice_line_items
			SET amount_cents = $3, tax_rate = $4, tax_amount_cents = $5, total_amount_cents = $6,
			    tax_jurisdiction = $7, tax_code = $8, tax_reason = $9
			WHERE invoice_id = $1 AND id = $2`,
			invoiceID, li.ID, li.AmountCents, li.TaxRate, li.TaxAmountCents, li.TotalAmountCents,
			li.TaxJurisdiction, li.TaxCode, li.TaxabilityReason); err != nil {
			return fmt.Errorf("write line tax: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE invoices SET
			subtotal_cents = $2, discount_cents = $3, total_amount_cents = $4,
			amount_due_cents = GREATEST($4 - amount_paid_cents - credits_applied_cents, 0),
			tax_amount_cents = $5, tax_rate = $6, tax_name = $7, tax_country = $8, tax_id = $9,
			tax_provider = $10, tax_calculation_id = $11, tax_reverse_charge = $12, tax_exempt_reason = $13
		WHERE id = $1`,
		invoiceID, t.SubtotalCents, t.DiscountCents, t.TotalAmountCents,
		t.TaxAmountCents, t.TaxRate, t.TaxName, t.TaxCountry, t.TaxID,
		t.TaxProvider, t.TaxCalculationID, t.TaxReverseCharge, t.TaxExemptReason); err != nil {
		return fmt.Errorf("write invoice tax: %w", err)
	}
	return nil
}

// errTopupFinalize is the error Finalize gives for an unpaid top-up.
// Only its payment issues it (payInvoice), in the transaction that
// numbers it and grants its credit. invoices_invoice_number_check refuses an
// unnumbered finalized top-up too; this error names the reason.
func errTopupFinalize() error {
	return errs.InvalidState("A top-up is issued when it is paid: collect it, send it, or record a payment.")
}

// nominalRateArg returns the driver value for the nullable
// nominal_unit_amount_decimal column: the decimal (via its Valuer) when set,
// else nil → SQL NULL. See domain.InvoiceLineItem.NominalUnitAmountDecimal.
// matchArg is a line's dimension_match as a column value: NULL for a line
// that names no labels.
func matchArg(m map[string]string) any {
	if len(m) == 0 {
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return raw
}

func nominalRateArg(p *decimal.Decimal) any {
	if p == nil {
		return nil
	}
	return *p
}

// CreateWithLineItems numbers an invoice and inserts it with its lines, on
// one transaction it opens and commits. number runs first and returns the
// invoice number; nil keeps the number inv carries. afterInsert runs last,
// before the commit, and writes what must commit with the invoice, such as its
// audit row (ADR-090); nil writes nothing more. A failure anywhere rolls the
// number back with the invoice, so the tenant's numbers keep no gap.
//
// number locks the tenant's number row until the commit, and every writer
// that numbers an invoice or a credit note for the tenant waits for that
// row. So the caller does its reads and checks before this call, and the
// transaction runs only the writes.
func (s *PostgresStore) CreateWithLineItems(
	ctx context.Context, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem,
	number func(tx *sql.Tx) (string, error),
	afterInsert func(tx *sql.Tx, inv domain.Invoice) error,
) (domain.Invoice, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Invoice{}, err
	}
	defer postgres.Rollback(tx)
	if number != nil {
		num, err := number(tx)
		if err != nil {
			return domain.Invoice{}, fmt.Errorf("allocate invoice number: %w", err)
		}
		inv.InvoiceNumber = num
	}
	out, err := s.CreateWithLineItemsTx(ctx, tx, tenantID, inv, items)
	if err != nil {
		return domain.Invoice{}, err
	}
	if afterInsert != nil {
		if err := afterInsert(tx, out); err != nil {
			return domain.Invoice{}, fmt.Errorf("after the insert: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return domain.Invoice{}, err
	}
	return out, nil
}

// LinkTaxCalculationTx links the tax_calculations row recordID to invoiceID
// on tx: the row is written when the tax is worked out, before the invoice
// exists, and its invoice_id references the invoice. It fails unless exactly
// that one unlinked row changed, so a top-up never stands without the
// calculation its tax came from.
func (s *PostgresStore) LinkTaxCalculationTx(ctx context.Context, tx *sql.Tx, invoiceID, recordID string) error {
	res, err := tx.ExecContext(ctx, `UPDATE tax_calculations SET invoice_id = $1 WHERE id = $2 AND invoice_id IS NULL`, invoiceID, recordID)
	if err != nil {
		return fmt.Errorf("link tax calculation %s to invoice: %w", recordID, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("link tax calculation %s to invoice: %d unlinked rows changed (%v), want 1", recordID, n, err)
	}
	return nil
}

// CreateWithLineItemsTx inserts an invoice and its lines on the caller's
// transaction. Every new invoice goes through it: the operator's
// (CreateWithLineItems), and the engine's at a period close or a cancel, whose
// other writes then commit or roll back with the invoice. For an invoice
// inserted finalized it also queues invoice.finalized (bornFinalizedTx).
func (s *PostgresStore) CreateWithLineItemsTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem) (domain.Invoice, error) {
	id := postgres.NewID("hc_inv")
	// Canonical UPPERCASE ISO-4217 — normalize the header and every line so
	// origin (manual vs cycle) can't change the casing and the stored value
	// matches the tenant default ("USD") the analytics revenue
	// queries filter on case-sensitively.
	inv.Currency = strings.ToUpper(inv.Currency)
	for i := range items {
		items[i].Currency = strings.ToUpper(items[i].Currency)
	}
	// Honor caller-provided CreatedAt: an engine invoice passes its
	// period's instant, so created_at matches its issued_at. Zero means
	// clock.Now(ctx).
	now := inv.CreatedAt
	if now.IsZero() {
		now = clock.Now(ctx)
	}

	// A finalized invoice has a public token: its hosted page, which every
	// customer-facing email links to. The store mints it in every write that
	// makes an invoice finalized: here, for an invoice inserted finalized,
	// and in finalizedTx, for a draft that is finalized. A generation
	// failure here is non-fatal: the row still inserts, and an operator can
	// repair it with the rotate endpoint.
	// An unpaid top-up gets its token at create too: its hosted page is how
	// the customer pays it.
	publicToken := inv.PublicToken
	if publicToken == "" && (inv.Status == domain.InvoiceFinalized || inv.UnpaidTopup()) {
		publicToken = GeneratePublicToken()
	}
	// Store the token as an encrypted blob (reversible, for re-send URLs) + a
	// SHA-256 blind index (for lookup). Never store the raw token.
	encToken, tokenHash := s.encodeToken(publicToken)
	// metadata is written as '{}'; nothing reads the column.
	err := tx.QueryRowContext(ctx, `
		INSERT INTO invoices (id, tenant_id, customer_id, subscription_id, invoice_number,
			status, payment_status, currency, subtotal_cents, discount_cents, tax_amount_cents,
			tax_rate, tax_name, tax_country, tax_id,
			total_amount_cents, amount_due_cents, amount_paid_cents, credits_applied_cents,
			billing_period_start, billing_period_end, issued_at, due_at,
			net_payment_term_days, memo, footer, metadata, created_at, updated_at,
			tax_provider, tax_calculation_id, tax_reverse_charge, tax_exempt_reason,
			billing_reason,
			public_token_encrypted, public_token_hash, paid_at, voided_at,
			billing_timezone, auto_charge_pending, tax_inclusive, customer_started)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,'{}',$27,$27,$28,$29,$30,$31,$32,$33,$34,$35,$36,$37,$38,$39,$40)
		RETURNING `+invCols,
		id, tenantID, inv.CustomerID, postgres.NullableString(inv.SubscriptionID), invoiceNumberArg(inv),
		inv.Status, inv.PaymentStatus, inv.Currency,
		inv.SubtotalCents, inv.DiscountCents, inv.TaxAmountCents, inv.TaxRate,
		inv.TaxName,
		inv.TaxCountry, inv.TaxID,
		inv.TotalAmountCents, inv.AmountDueCents, inv.AmountPaidCents, inv.CreditsAppliedCents,
		inv.BillingPeriodStart, inv.BillingPeriodEnd,
		postgres.NullableTime(inv.IssuedAt), postgres.NullableTime(inv.DueAt),
		inv.NetPaymentTermDays, postgres.NullableString(inv.Memo),
		postgres.NullableString(inv.Footer), now,
		inv.TaxProvider, inv.TaxCalculationID, inv.TaxReverseCharge, inv.TaxExemptReason,
		postgres.NullableString(string(inv.BillingReason)),
		postgres.NullableString(encToken), postgres.NullableString(tokenHash),
		postgres.NullableTime(inv.PaidAt), postgres.NullableTime(inv.VoidedAt),
		postgres.NullableString(inv.BillingTimezone),
		collectionQueuedAtFinalize(inv.Status, inv.PaymentStatus),
		inv.TaxInclusive, inv.CustomerStarted,
	).Scan(s.scanInvDest(&inv)...)

	if err != nil {
		if mapped := mapInvoiceUniqueViolation(err, inv); mapped != nil {
			return domain.Invoice{}, mapped
		}
		return domain.Invoice{}, err
	}
	// Born issued (cycle close, cancel final):
	// copy the parties in this same transaction (ADR-109).
	if inv.Status != domain.InvoiceDraft {
		if err := s.stampIssuedPartiesTx(ctx, tx, &inv, nil); err != nil {
			return domain.Invoice{}, err
		}
	}

	// Invoice-level commit rules (ADR-078): a commit line lives only on a
	// top-up, alone on it, and a top-up has exactly that line, so its payment
	// grants exactly one block. Enforced here for every create
	// (buildLineItem validates only line-local rules).
	commitLines := 0
	for i := range items {
		if items[i].IsCommitLine() {
			commitLines++
		}
	}
	if commitLines > 0 && inv.BillingReason != domain.BillingReasonTopup {
		return domain.Invoice{}, errs.Invalid("commit_granted_cents", "commit purchase lines are only supported on top-up invoices")
	}
	if commitLines > 0 && len(items) > 1 {
		return domain.Invoice{}, errCommitLineAlone()
	}
	if inv.BillingReason == domain.BillingReasonTopup && commitLines != 1 {
		return domain.Invoice{}, errs.Invalid("line_items", "a top-up has exactly one line, its commit line")
	}

	// Create all line items within the same transaction
	for i := range items {
		items[i].InvoiceID = inv.ID
		itemID := postgres.NewID("hc_ili")

		_, err = tx.ExecContext(ctx, `
			INSERT INTO invoice_line_items (id, invoice_id, tenant_id, line_type, meter_id,
				description, quantity, unit_amount_cents, amount_cents, tax_rate,
				tax_amount_cents, total_amount_cents, currency, pricing_mode,
				price_id, billing_period_start, billing_period_end, created_at,
				tax_jurisdiction, tax_code, tax_reason, quantity_decimal,
				commit_granted_cents, nominal_unit_amount_decimal, meter_unit, dimension_match, credit_valid_days)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27)
		`, itemID, inv.ID, tenantID, items[i].LineType, postgres.NullableString(items[i].MeterID),
			items[i].Description, items[i].Quantity, items[i].UnitAmountCents, items[i].AmountCents,
			items[i].TaxRate, items[i].TaxAmountCents, items[i].TotalAmountCents,
			items[i].Currency, postgres.NullableString(items[i].PricingMode),
			postgres.NullableString(items[i].PriceID),
			postgres.NullableTime(items[i].BillingPeriodStart), postgres.NullableTime(items[i].BillingPeriodEnd),
			now, items[i].TaxJurisdiction, items[i].TaxCode, items[i].TaxabilityReason, items[i].QuantityDecimal,
			items[i].CommitGrantedCents,
			nominalRateArg(items[i].NominalUnitAmountDecimal), postgres.NullableString(items[i].MeterUnit), matchArg(items[i].DimensionMatch),
			items[i].CreditValidDays,
		)
		if err != nil {
			return domain.Invoice{}, fmt.Errorf("create line item %d: %w", i, err)
		}
	}

	if err := s.bornFinalizedTx(ctx, tx, tenantID, inv); err != nil {
		return domain.Invoice{}, err
	}
	return inv, nil
}

// collectionQueuedAtFinalize is the auto_charge_pending value of an invoice
// inserted finalized with its payment pending (CreateWithLineItemsTx).
// PostgresStore.Finalize's UPDATE sets the flag by the same rule, and keeps
// one already set. Setting the flag in the write that finalizes the invoice,
// not after the commit, is what makes collection crash-safe: an invoice
// can't be finalized and unpaid without the auto-charge sweep seeing it.
//
// The amount is deliberately not part of the rule. A usage invoice for $0 is
// queued too, and the collector settles it as paid (CollectFromCredit).
func collectionQueuedAtFinalize(status domain.InvoiceStatus, paymentStatus domain.InvoicePaymentStatus) bool {
	return status == domain.InvoiceFinalized && paymentStatus == domain.PaymentPending
}

// invoiceNumberArg is the invoice_number an INSERT writes: NULL for an unpaid
// top-up, which takes its number when it is paid (payInvoice).
func invoiceNumberArg(inv domain.Invoice) any {
	if inv.UnpaidTopup() {
		return nil
	}
	return inv.InvoiceNumber
}

// stampIssuedPartiesTx copies what the invoice prints about its buyer and
// its seller onto the row, on the transaction that takes it out of draft
// (ADR-109). Every write that issues an invoice calls it on its transaction,
// so the copy and the status change commit together or not at all.
//
// taxed is the billing profile the invoice's tax was worked out from at this
// finalize. The invoice prints its address and tax ID, so an edit to the
// profile during the finalize cannot put one address on an invoice taxed for
// another. nil for an invoice whose tax was worked out earlier or that has
// none: it prints its own tax_id when set, and the profile as it is now.
//
// The buyer's display name, email, legal name and tax ID are encrypted in the
// copy, as they are on the customer and billing-profile rows; the scan
// decrypts them (openBillTo).
//
// The same UPDATE copies the tenant's invoice footer into invoices.footer.
// The footer carries payment details and legal text, so an issued invoice
// keeps the one it was issued with, and the PDF and the hosted page print
// that copy.
//
// The UPDATE returns the row, so inv (and every caller that renders from the
// returned value instead of re-reading) carries the copy. A customer the
// transaction cannot see fails the issue instead of writing an empty copy.
func (s *PostgresStore) stampIssuedPartiesTx(ctx context.Context, tx *sql.Tx, inv *domain.Invoice, taxed *domain.CustomerBillingProfile) error {
	var billTo domain.DocumentBillTo
	var supplier domain.DocumentSupplier
	err := tx.QueryRowContext(ctx, domain.DocumentPartiesSQL, inv.CustomerID).
		Scan(domain.DocumentPartiesScanDest(&billTo, &supplier)...)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("issue invoice %s: customer %s not found for the issued-document copy", inv.ID, inv.CustomerID)
	}
	if err != nil {
		return fmt.Errorf("issue invoice %s: read parties for the issued-document copy: %w", inv.ID, err)
	}
	if billTo, err = billTo.Open(s.enc); err != nil {
		return fmt.Errorf("issue invoice %s: decrypt parties for the issued-document copy: %w", inv.ID, err)
	}
	if taxed != nil {
		billTo.AddressLine1, billTo.AddressLine2 = taxed.AddressLine1, taxed.AddressLine2
		billTo.City, billTo.State, billTo.PostalCode, billTo.Country = taxed.City, taxed.State, taxed.PostalCode, taxed.Country
		billTo.TaxID, billTo.TaxIDType = taxed.TaxID, taxed.TaxIDType
	} else if id := strings.TrimSpace(inv.TaxID); id != "" {
		billTo.TaxID = id
	}
	if billTo, err = billTo.Seal(s.enc); err != nil {
		return fmt.Errorf("issue invoice %s: encrypt bill-to copy: %w", inv.ID, err)
	}
	billJSON, err := json.Marshal(billTo)
	if err != nil {
		return fmt.Errorf("issue invoice %s: encode bill-to copy: %w", inv.ID, err)
	}
	supJSON, err := json.Marshal(supplier)
	if err != nil {
		return fmt.Errorf("issue invoice %s: encode supplier copy: %w", inv.ID, err)
	}
	if err := tx.QueryRowContext(ctx, `
		UPDATE invoices SET bill_to_snapshot = $1::jsonb, supplier_snapshot = $2::jsonb,
			footer = (SELECT NULLIF(ts.invoice_footer, '') FROM tenant_settings ts WHERE ts.tenant_id = invoices.tenant_id)
		WHERE id = $3
		RETURNING `+invCols,
		billJSON, supJSON, inv.ID,
	).Scan(s.scanInvDest(inv)...); err != nil {
		return fmt.Errorf("issue invoice %s: write issued-document copy: %w", inv.ID, err)
	}
	return nil
}
