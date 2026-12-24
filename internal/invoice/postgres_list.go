package invoice

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/listorder"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// The invoice list's query, its filters and order, the export and a customer's outstanding balance.

func (s *PostgresStore) List(ctx context.Context, filter ListFilter) ([]domain.Invoice, int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, filter.TenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	// Limit: default to 50 when unset/invalid; clamp to 100 when caller
	// asks for more. Pre-2026-05-28 the over-cap branch silently fell
	// back to 50 — surprising for any caller asking for >100 (e.g. the
	// CSV export's exportPageSize=1000 only ever got 50 back, then the
	// pagination loop broke early on len(rows)<requested). Explicit
	// clamp preserves the runaway-query protection without lying about
	// what was returned. See ADR-030 / feedback_no_silent_fallbacks.
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}

	where, args := buildInvWhere(filter)

	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM invoices`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// Sort with deterministic tie-break on id. Without the tie-break,
	// invoices dated at one period boundary share created_at values and
	// Postgres returns ties in arbitrary order — looks "random" to
	// operators, and an offset page could repeat or skip a row. Tie-break direction matches the primary sort direction so
	// consecutive ties read as a single ordered group rather than
	// zig-zagging.
	orderBy, err := invoiceOrderBy(filter.Sort, filter.SortDir)
	if err != nil {
		return nil, 0, err
	}
	args = append(args, limit, filter.Offset)
	query := `SELECT ` + invCols + ` FROM invoices` + where +
		` ORDER BY ` + orderBy +
		fmt.Sprintf(` LIMIT $%d OFFSET $%d`, len(args)-1, len(args))

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var invoices []domain.Invoice
	for rows.Next() {
		var inv domain.Invoice
		if err := rows.Scan(s.scanInvDest(&inv)...); err != nil {
			return nil, 0, err
		}
		invoices = append(invoices, inv)
	}
	return invoices, total, rows.Err()
}

// GetOutstandingBalance computes the customer's AR exposure: amount_due_cents
// + count across all finalized invoices in payment_status
// pending/failed/unknown, excluding voided + uncollectible, grouped by
// currency (cents in different currencies cannot be added into one figure).
// Single tenant-scoped aggregate query; powers the "Outstanding" cell on
// customer detail.
func (s *PostgresStore) GetOutstandingBalance(ctx context.Context, tenantID, customerID string) (OutstandingBalance, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return OutstandingBalance{}, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT currency, SUM(amount_due_cents), COUNT(*)
		FROM invoices
		WHERE customer_id = $1
		  AND payment_status IN ('pending', 'failed', 'unknown')
		  AND status NOT IN ('voided', 'uncollectible', 'draft')
		GROUP BY currency
		ORDER BY SUM(amount_due_cents) DESC, currency
	`, customerID)
	if err != nil {
		return OutstandingBalance{}, err
	}
	defer func() { _ = rows.Close() }()

	out := OutstandingBalance{ByCurrency: []CurrencyAmount{}}
	for rows.Next() {
		var a CurrencyAmount
		var n int
		if err := rows.Scan(&a.Currency, &a.AmountCents, &n); err != nil {
			return OutstandingBalance{}, err
		}
		var serr error
		if out.TotalCents, serr = domain.SumCents(out.TotalCents, a.AmountCents); serr != nil {
			return OutstandingBalance{}, fmt.Errorf("outstanding balance: %w", serr)
		}
		out.UnpaidCount += n
		if a.AmountCents > 0 {
			out.ByCurrency = append(out.ByCurrency, a)
		}
	}
	if err := rows.Err(); err != nil {
		return OutstandingBalance{}, err
	}
	return out, nil
}

// invoiceAmountShown is the invoice's amount as the Invoices list's "Amount"
// column shows it (invoiceAmountCents in web-v2/src/lib/invoiceTerminal.ts):
// a paid invoice by what the payment and customer credit paid together, since
// the settle zeroed its amount_due; every other invoice by amount_due, which a
// void and a write-off keep. Sorting paid rows by the zeroed figure put a $29
// paid invoice below a $20 open one (sign-off of #1328).
const invoiceAmountShown = "(CASE WHEN status = 'paid' THEN amount_paid_cents + credits_applied_cents ELSE amount_due_cents END)"

// invoiceSort is the invoice list's ?sort keys, the default (created_at,
// as the Stripe Dashboard) first. The handler refuses any other key or dir
// with a 422 (listorder).
var invoiceSort = listorder.New(
	listorder.Key{Name: "created_at", Column: "created_at"},
	listorder.Key{Name: "invoice_number", Column: "invoice_number"},
	listorder.Key{Name: "amount_due_cents", Column: invoiceAmountShown},
	listorder.Key{Name: "amount_due", Column: invoiceAmountShown},
	listorder.Key{Name: "billing_period_start", Column: "billing_period_start"},
	listorder.Key{Name: "period", Column: "billing_period_start"},
	listorder.Key{Name: "due_at", Column: "due_at"},
	listorder.Key{Name: "issued_at", Column: "issued_at"},
	listorder.Key{Name: "status", Column: "status"},
	listorder.Key{Name: "payment_status", Column: "payment_status"},
)

// invoiceOrderBy returns the ORDER BY clause for the invoice list. The
// id tie-break follows the primary direction, so a run of ties reads as one
// ordered group; id is monotonic (ulid-prefixed), so the order is stable.
func invoiceOrderBy(sort, dir string) (string, error) {
	return invoiceSort.OrderBy(sort, dir, "id")
}

func buildInvWhere(f ListFilter) (string, []any) {
	var clauses []string
	var args []any
	idx := 1

	if f.CustomerID != "" {
		clauses = append(clauses, fmt.Sprintf("customer_id = $%d", idx))
		args = append(args, f.CustomerID)
		idx++
	}
	if f.SubscriptionID != "" {
		clauses = append(clauses, fmt.Sprintf("subscription_id = $%d", idx))
		args = append(args, f.SubscriptionID)
		idx++
	}
	if f.Status != "" {
		clauses = append(clauses, fmt.Sprintf("status = $%d", idx))
		args = append(args, f.Status)
		idx++
	}
	if f.PaymentStatus != "" {
		clauses = append(clauses, fmt.Sprintf("payment_status = $%d", idx))
		args = append(args, f.PaymentStatus)
		idx++
	}
	if f.Search != "" {
		// The invoice number, or a customer whose name or email matched: an
		// operator looking for a customer's invoices types the customer, not
		// a number (C-15). The customers are matched before this query
		// (Service.List, SearchCustomerIDs): their name and email are
		// encrypted at rest, so an ILIKE here compared ciphertext. It found
		// no name or email, and "enc:" matched every encrypted customer.
		clauses = append(clauses, fmt.Sprintf(`(invoice_number ILIKE $%d OR customer_id = ANY($%d))`, idx, idx+1))
		ids := f.SearchCustomerIDs
		if ids == nil {
			ids = []string{}
		}
		args = append(args, "%"+postgres.EscapeLike(f.Search)+"%", ids)
		idx += 2
	}
	if !f.CreatedFrom.IsZero() {
		clauses = append(clauses, fmt.Sprintf("created_at >= $%d", idx))
		args = append(args, f.CreatedFrom)
		idx++
	}
	if !f.CreatedTo.IsZero() {
		clauses = append(clauses, fmt.Sprintf("created_at <= $%d", idx))
		args = append(args, f.CreatedTo)
		idx++
	}
	if f.Overdue {
		// "Past due" = open, past its due date, not settled, not
		// mid-payment. Mirrors classifyInvoiceAttention's
		// overdue semantics, but computed in SQL so the filter
		// paginates server-side. due_at compares against DB
		// wall-clock now().
		// 'unknown' is excluded: no charge path takes such an invoice, and its
		// money may already have been taken, so it is not one to chase.
		clauses = append(clauses, fmt.Sprintf(
			"(status = $%d AND due_at IS NOT NULL AND due_at < now() AND payment_status <> ALL($%d::text[]))",
			idx, idx+1))
		args = append(args,
			string(domain.InvoiceFinalized),
			[]string{string(domain.PaymentSucceeded), string(domain.PaymentUnknown)})
		idx += 2
	}
	switch f.Attention {
	case AttentionDisputeOpen:
		clauses = append(clauses, fmt.Sprintf(`(billing_reason = 'topup' AND status = 'paid' AND EXISTS (
			SELECT 1 FROM invoice_disputes d WHERE d.invoice_id = invoices.id
			  AND d.stripe_payment_intent_id = invoices.stripe_payment_intent_id AND d.status = ANY($%d)))`, idx))
		args = append(args, openChargebackStatuses())
		idx++
	case AttentionOutsideReturnUnrecorded:
		// A refund made in Stripe counts while it is flagged, whatever the
		// reason: no note records it.
		clauses = append(clauses, `(billing_reason = 'topup' AND status = 'paid' AND EXISTS (
			SELECT 1 FROM invoice_stripe_refunds r WHERE r.invoice_id = invoices.id
			  AND r.outcome = 'needs_review'))`)
	case AttentionPaymentToRefund:
		clauses = append(clauses, domain.PaymentToRefundSQL("invoices"))
	}
	if len(f.IDs) > 0 {
		// ids=... filter — same shape as customer.ListFilter.IDs.
		// Lets CreditNotes-and-similar pages fetch the exact invoices
		// their primary rows reference without depending on the
		// default-pagination of an unrelated invoice list. One array
		// parameter, so the list's length meets no parameter limit.
		clauses = append(clauses, fmt.Sprintf("id = ANY($%d::text[])", idx))
		args = append(args, f.IDs)
	}

	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// StreamForExport walks EVERY invoice in the date range in ONE snapshot
// transaction. See customer.PostgresStore.StreamForExport for why the export
// gets its own single-snapshot query instead of paging a list method: under
// LIMIT/OFFSET with a page-per-transaction, a row inserted mid-export shifts
// the newest-first window and the CSV duplicates the row on each page boundary
// (issue #475).
//
// invCols + scanInvDest are shared with Get/List on purpose — an invoice row in
// the CSV must be the same invoice the API returns, field for field.
func (s *PostgresStore) StreamForExport(ctx context.Context, tenantID string, from, to time.Time, fn func(domain.Invoice) error) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// Tenant + livemode isolation is RLS's (TxTenant), as in List.
	where := ""
	var args []any
	if !from.IsZero() {
		args = append(args, from)
		where += fmt.Sprintf(" AND created_at >= $%d", len(args))
	}
	if !to.IsZero() {
		args = append(args, to)
		where += fmt.Sprintf(" AND created_at <= $%d", len(args))
	}

	rows, err := tx.QueryContext(ctx, `SELECT `+invCols+`
		FROM invoices
		WHERE TRUE`+where+`
		ORDER BY created_at DESC, id DESC`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var inv domain.Invoice
		if err := rows.Scan(s.scanInvDest(&inv)...); err != nil {
			return err
		}
		if err := fn(inv); err != nil {
			return err
		}
	}
	return rows.Err()
}
