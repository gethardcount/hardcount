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

// Void implements Store. It also closes the invoice's open checkout claims and
// queues invoice.voided.
//
// check and effects get the row as it was when locked, because a payment can
// have changed it since the caller read it. check must run before the status
// changes, because the change closes the checkout claims that it may read.
// effects runs after it, and gives back the credit applied to the invoice.
//
// Only a draft, a finalized invoice, or one written off by an earlier release
// can be voided.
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
	// Nothing is left to collect, so clear the automatic charge's flag and the
	// charge hold. check refuses while a hold is live, so this one has ended.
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
	// A voided invoice cannot be paid, so close its open checkout claims
	// (ADR-068).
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
	// Read the invoice again, so that the event has what effects wrote. The
	// tax is reversed after the commit, so the event never shows that.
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

// FinalizeInput is the dates and the tax that Finalize writes. The dates
// replace the draft's.
type FinalizeInput struct {
	IssuedAt, DueAt time.Time
	Tax             domain.InvoiceTax
}

// Finalize implements Store. In the same transaction it copies the buyer and
// the seller onto the invoice, gives it its hosted-page token and queues
// invoice.finalized. It queues the invoice for collection when its payment is
// pending.
//
// It changes only a draft. The caller read it before the tax was worked out,
// so another finalize or a void may have come first, and this one is then
// refused.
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

// errNotADraft refuses to finalize an invoice that is not a draft.
func errNotADraft(status domain.InvoiceStatus) error {
	return errs.InvalidState(fmt.Sprintf("can only finalize draft invoices, current status: %s", status))
}

// writeTaxTx writes the tax of each line, and the invoice's tax and totals.
// The caller holds the row lock.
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

// errTopupFinalize refuses to finalize an unpaid top-up. Only its payment
// issues it, and gives it its number and the customer their credit
// (payInvoice). The database refuses a finalized top-up without a number too,
// but without saying why.
func errTopupFinalize() error {
	return errs.InvalidState("A top-up is issued when it is paid: collect it, send it, or record a payment.")
}

// matchArg returns a line's dimension_match for the database: NULL when it
// names no labels.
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

// nominalRateArg returns the rate for the database, or NULL when there is none
// (domain.InvoiceLineItem.NominalUnitAmountDecimal).
func nominalRateArg(p *decimal.Decimal) any {
	if p == nil {
		return nil
	}
	return *p
}

// CreateWithLineItems implements Store. number may be nil, which keeps inv's
// number, and so may afterInsert.
//
// number locks the tenant's number row until the commit, and every other
// invoice and credit note of the tenant waits for it. So do all reads and
// checks before this call.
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

// LinkTaxCalculationTx implements Store. A top-up must never be stored without
// the calculation that its tax came from.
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

// CreateWithLineItemsTx inserts an invoice and its lines in the caller's
// transaction. Every new invoice goes through it, so a rule about new invoices
// belongs here. For an invoice that is inserted finalized it also queues
// invoice.finalized.
func (s *PostgresStore) CreateWithLineItemsTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem) (domain.Invoice, error) {
	id := postgres.NewID("hc_inv")
	// Store currencies in capitals, because reports compare them as they are.
	inv.Currency = strings.ToUpper(inv.Currency)
	for i := range items {
		items[i].Currency = strings.ToUpper(items[i].Currency)
	}
	// The engine gives the period's time, so that created_at is the same as
	// issued_at. Zero means ctx's time.
	now := inv.CreatedAt
	if now.IsZero() {
		now = clock.Now(ctx)
	}

	// A finalized invoice needs a token for its hosted page, which the
	// customer's emails link to. An unpaid top-up needs one too, because the
	// customer pays it there. A draft gets its token when it is finalized
	// (finalizedTx).
	publicToken := inv.PublicToken
	if publicToken == "" && (inv.Status == domain.InvoiceFinalized || inv.UnpaidTopup()) {
		publicToken = GeneratePublicToken()
	}
	// Store the token encrypted, and its hash for finding the invoice. If it
	// cannot be encrypted, the invoice is still inserted, but its link cannot
	// be shown until the operator makes a new one (encodeToken).
	encToken, tokenHash := s.encodeToken(publicToken)
	// Nothing reads metadata.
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
	// An invoice that is inserted finalized is issued now, so copy the buyer
	// and the seller (ADR-109).
	if inv.Status != domain.InvoiceDraft {
		if err := s.stampIssuedPartiesTx(ctx, tx, &inv, nil); err != nil {
			return domain.Invoice{}, err
		}
	}

	// A line that buys credit must be alone, on a top-up, and a top-up must
	// have one. Its payment then grants credit exactly once (ADR-078).
	// buildLineItem checks the line itself.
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

	for i := range items {
		items[i].InvoiceID = inv.ID
		itemID := postgres.NewID("hc_ili")

		_, err = tx.ExecContext(ctx, `
			INSERT INTO invoice_line_items (id, invoice_id, tenant_id, line_type, meter_id,
				description, quantity, unit_amount_cents, amount_cents, tax_rate,
				tax_amount_cents, total_amount_cents, currency,
				price_id, billing_period_start, billing_period_end, created_at,
				tax_jurisdiction, tax_code, tax_reason, quantity_decimal,
				commit_granted_cents, nominal_unit_amount_decimal, meter_unit, dimension_match, credit_valid_days)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26)
		`, itemID, inv.ID, tenantID, items[i].LineType, postgres.NullableString(items[i].MeterID),
			items[i].Description, items[i].Quantity, items[i].UnitAmountCents, items[i].AmountCents,
			items[i].TaxRate, items[i].TaxAmountCents, items[i].TotalAmountCents,
			items[i].Currency,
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

// collectionQueuedAtFinalize says whether an invoice that is inserted
// finalized is queued for the automatic charge. It is queued in the same
// write, so that a crash cannot leave a finalized, unpaid invoice that nothing
// collects. Finalize has the same rule in its UPDATE.
//
// An invoice for $0 is queued too, and is then marked paid
// (CollectFromCredit).
func collectionQueuedAtFinalize(status domain.InvoiceStatus, paymentStatus domain.InvoicePaymentStatus) bool {
	return status == domain.InvoiceFinalized && paymentStatus == domain.PaymentPending
}

// invoiceNumberArg returns the invoice number for the database: NULL for an
// unpaid top-up, which gets one when it is paid.
func invoiceNumberArg(inv domain.Invoice) any {
	if inv.UnpaidTopup() {
		return nil
	}
	return inv.InvoiceNumber
}

// stampIssuedPartiesTx copies what the invoice prints about its buyer and
// seller onto the invoice, and the tenant's footer (ADR-109). A later change
// of those then does not change the invoice. Every write that issues an
// invoice must call it in its transaction. It fails when the customer is not
// found.
//
// taxed is the billing profile from which the tax was worked out at this
// finalize. The invoice prints that address and tax ID, even if the profile
// has been edited since. It is nil when the tax was worked out earlier, or
// there is none. Then the invoice prints its own tax_id, if it has one, and
// the profile as it is now.
//
// The buyer's names, email and tax ID are encrypted in the copy (openBillTo).
//
// inv gets the copy too.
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
