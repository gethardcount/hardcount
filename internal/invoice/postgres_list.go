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

	// A page holds 50 rows when the caller names no limit, and 100 at most.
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

	// Break ties by id. Invoices made at a period's end share their
	// created_at, and without this a page could repeat or skip one.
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

// GetOutstandingBalance returns what the customer owes on issued invoices that
// are not paid, voided or written off. It gives one amount per currency,
// because amounts in different currencies cannot be added up.
func (s *PostgresStore) GetOutstandingBalance(ctx context.Context, tenantID, customerID string) (OutstandingBalance, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return OutstandingBalance{}, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT currency, SUM(amount_due_cents), COUNT(*), bool_or(credits_applied_cents > 0)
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
		var credit bool
		if err := rows.Scan(&a.Currency, &a.AmountCents, &n, &credit); err != nil {
			return OutstandingBalance{}, err
		}
		var serr error
		if out.TotalCents, serr = domain.SumCents(out.TotalCents, a.AmountCents); serr != nil {
			return OutstandingBalance{}, fmt.Errorf("outstanding balance: %w", serr)
		}
		out.UnpaidCount += n
		out.CreditApplied = out.CreditApplied || credit
		if a.AmountCents > 0 {
			out.ByCurrency = append(out.ByCurrency, a)
		}
	}
	if err := rows.Err(); err != nil {
		return OutstandingBalance{}, err
	}
	return out, nil
}

// invoiceAmountShown is the amount that the Invoices list shows and sorts by
// (invoiceAmountCents in web-v2/src/lib/invoiceTerminal.ts). Paying an invoice
// sets its amount due to 0, so a paid one is shown by what the payment and
// credit paid. Every other one is shown by its amount due.
const invoiceAmountShown = "(CASE WHEN status = 'paid' THEN amount_paid_cents + credits_applied_cents ELSE amount_due_cents END)"

// invoiceSort has the keys that the list's ?sort accepts, the default first.
// The handler answers 422 to any other key or direction (listorder).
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

// invoiceOrderBy returns the ORDER BY clause of the list. Ties follow the id,
// in the same direction. IDs grow with time, so the order is always the same.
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
		// Match the invoice number, or a customer whose name or email matched.
		// The customers are found before this query (Service.List), because
		// their names and emails are encrypted and SQL cannot search them.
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
		// "Past due": finalized, past its due date, not paid, and with no
		// payment in progress. It is done in SQL so that pages and totals are
		// right. An invoice whose payment result is unknown is left out,
		// because its money may already have been taken.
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
		// reason, because no credit note records it.
		clauses = append(clauses, `(billing_reason = 'topup' AND status = 'paid' AND EXISTS (
			SELECT 1 FROM invoice_stripe_refunds r WHERE r.invoice_id = invoices.id
			  AND r.outcome = 'needs_review'))`)
	case AttentionPaymentToRefund:
		clauses = append(clauses, domain.PaymentToRefundSQL("invoices"))
	}
	if len(f.IDs) > 0 {
		// Only the invoices named in ?ids=, for a page such as Credit notes
		// that shows the invoices of its own rows. They are one array
		// parameter, so their number meets no limit on parameters.
		clauses = append(clauses, fmt.Sprintf("id = ANY($%d::text[])", idx))
		args = append(args, f.IDs)
	}

	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// StreamForExport calls fn for every invoice in the date range, in one
// transaction. Paging through List would show a row twice in the CSV when an
// invoice is made during the export (customer.PostgresStore.StreamForExport).
// It reads the same columns as Get and List, so the CSV has the same invoice
// as the API.
func (s *PostgresStore) StreamForExport(ctx context.Context, tenantID string, from, to time.Time, fn func(domain.Invoice) error) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// Row-level security limits this to the tenant and mode, as in List.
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
