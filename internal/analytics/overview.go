package analytics

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"

	"github.com/gethardcount/hardcount/internal/domain"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/platform/logging"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// OverviewResponse holds the numbers of the dashboard's overview for one
// period, and some of them also for the period before.
type OverviewResponse struct {
	Period string `json:"period"`

	// Currency is the tenant's default currency. Revenue and PaidInvoices
	// cover only invoices in it, because amounts in two currencies cannot be
	// added. The lists by currency cover all.
	Currency string `json:"currency"`

	// Money (cents)
	Revenue     int64 `json:"revenue"`
	RevenuePrev int64 `json:"revenue_prev"`

	// OutstandingByCurrency is what customers still owe on the invoices that
	// OpenInvoices counts. The default currency is first, then the largest
	// amount.
	OutstandingByCurrency []CurrencyAmount `json:"outstanding_by_currency"`

	// CreditBalanceByCurrency is the credit that customers hold (ADR-129), in
	// the same order.
	CreditBalanceByCurrency []CurrencyAmount `json:"credit_balance_by_currency"`

	// CreditSoldByCurrency is the credit from top-ups that were paid in the
	// period. A top-up with a discount gives more credit than was paid, so
	// this is not part of Revenue. It has the same order.
	CreditSoldByCurrency []CurrencyAmount `json:"credit_sold_by_currency"`

	// UsageBilledByCurrency is the usage on invoices issued in the period, in
	// the same order.
	UsageBilledByCurrency []CurrencyAmount `json:"usage_billed_by_currency"`

	// Counts
	PaidInvoices     int   `json:"paid_invoices"`
	OpenInvoices     int   `json:"open_invoices"`
	RefundsAttention int   `json:"refunds_needing_attention"`
	UsageEvents      int64 `json:"usage_events"`
}

// CurrencyAmount is an amount in one currency's minor units.
type CurrencyAmount struct {
	Currency    string `json:"currency"`
	AmountCents int64  `json:"amount_cents"`
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenantID := auth.TenantID(ctx)
	period := parsePeriod(r.URL.Query().Get("period"))

	tx, err := h.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		slog.Log(ctx, logging.ErrorLevel(ctx, err), "analytics overview: begin tx", "error", err)
		respond.InternalError(w, r)
		return
	}
	defer func() { _ = tx.Rollback() }()

	resp := OverviewResponse{Period: period.Key}

	// Revenue is in the default currency, and each list starts with it.
	defaultCurrency, err := defaultCurrencyFor(ctx, tx)
	if err != nil {
		slog.Log(ctx, logging.ErrorLevel(ctx, err), "analytics overview: default currency", "error", err)
		respond.InternalError(w, r)
		return
	}
	resp.Currency = defaultCurrency

	var err1, err2 error
	// Revenue: paid invoices inside the period vs. the prior period.
	resp.Revenue, err1 = sumPaidRevenue(ctx, tx, period.Start, period.End, defaultCurrency)
	resp.RevenuePrev, err2 = sumPaidRevenue(ctx, tx, period.PrevStart, period.PrevEnd, defaultCurrency)
	if err := firstErr(err1, err2); err != nil {
		slog.Log(ctx, logging.ErrorLevel(ctx, err), "analytics overview: revenue", "error", err)
		respond.InternalError(w, r)
		return
	}

	// Snapshot counts
	queries := []struct {
		name string
		dst  any
		sql  string
		args []any
	}{
		{"paid_invoices", &resp.PaidInvoices,
			`SELECT COUNT(*) FROM invoices WHERE status = 'paid' AND currency = $1 AND paid_at >= $2 AND paid_at < $3`,
			[]any{defaultCurrency, period.Start, period.End}},
		{"open_invoices", &resp.OpenInvoices,
			`SELECT COUNT(*) FROM invoices WHERE status = 'finalized' AND payment_status != 'succeeded'`, nil},
		// Name the tenant although row-level security limits the rows to them
		// already. Without it, Postgres cannot use the index and reads the
		// events of all tenants.
		{"usage_events", &resp.UsageEvents,
			`SELECT COUNT(*) FROM usage_events WHERE tenant_id = $1 AND timestamp >= $2 AND timestamp < $3`,
			[]any{tenantID, period.Start, period.End}},
		// Refunds at Stripe that failed, are unclear or take too long. A
		// customer may still be owed this money, and nothing tries again by
		// itself, so the dashboard must say so. The list's filter uses the
		// same condition.
		{"refunds_needing_attention", &resp.RefundsAttention,
			`SELECT COUNT(*) FROM credit_notes WHERE ` + domain.CreditNoteRefundNeedsAttentionSQL, nil},
	}
	for _, q := range queries {
		if err := tx.QueryRowContext(ctx, q.sql, q.args...).Scan(q.dst); err != nil {
			slog.Log(ctx, logging.ErrorLevel(ctx, err), "analytics overview", "query", q.name, "error", err)
			respond.InternalError(w, r)
			return
		}
	}

	resp.OutstandingByCurrency, err = outstandingByCurrency(ctx, tx, defaultCurrency)
	if err != nil {
		slog.Log(ctx, logging.ErrorLevel(ctx, err), "analytics overview: outstanding by currency", "error", err)
		respond.InternalError(w, r)
		return
	}

	resp.CreditBalanceByCurrency, err = creditBalanceByCurrency(ctx, tx, defaultCurrency)
	if err != nil {
		slog.Log(ctx, logging.ErrorLevel(ctx, err), "analytics overview: credit balance", "error", err)
		respond.InternalError(w, r)
		return
	}

	resp.CreditSoldByCurrency, err = creditSoldByCurrency(ctx, tx, period.Start, period.End, defaultCurrency)
	if err != nil {
		slog.Log(ctx, logging.ErrorLevel(ctx, err), "analytics overview: credit sold", "error", err)
		respond.InternalError(w, r)
		return
	}

	resp.UsageBilledByCurrency, err = usageBilledByCurrency(ctx, tx, period.Start, period.End, defaultCurrency)
	if err != nil {
		slog.Log(ctx, logging.ErrorLevel(ctx, err), "analytics overview: usage billed", "error", err)
		respond.InternalError(w, r)
		return
	}

	_ = tx.Commit()
	respond.JSON(w, http.StatusOK, resp)
}

// outstandingByCurrency returns what is still due on open invoices, by
// currency.
func outstandingByCurrency(ctx context.Context, tx *sql.Tx, defaultCurrency string) ([]CurrencyAmount, error) {
	return currencyAmounts(ctx, tx, `
		SELECT currency, SUM(amount_due_cents)
		FROM invoices
		WHERE status = 'finalized' AND payment_status != 'succeeded' AND amount_due_cents > 0
		GROUP BY currency
		ORDER BY (currency = $1) DESC, SUM(amount_due_cents) DESC, currency
	`, defaultCurrency)
}

// creditBalanceByCurrency adds up the credit ledger by currency, as
// credit.GetBalance does (ADR-129). Do not use the last row's balance_after:
// an expiry can be written later than its date, so the last row may not hold
// the balance. A balance of zero is left out.
func creditBalanceByCurrency(ctx context.Context, tx *sql.Tx, defaultCurrency string) ([]CurrencyAmount, error) {
	return currencyAmounts(ctx, tx, `
		SELECT currency, COALESCE(SUM(amount_cents), 0)
		FROM customer_credit_ledger
		GROUP BY currency
		HAVING SUM(amount_cents) <> 0
		ORDER BY (currency = $1) DESC, SUM(amount_cents) DESC, currency
	`, defaultCurrency)
}

// defaultCurrencyFor returns the tenant's default currency, or USD when none
// is set.
func defaultCurrencyFor(ctx context.Context, tx *sql.Tx) (string, error) {
	cur := "USD"
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(NULLIF(default_currency, ''), 'USD') FROM tenant_settings LIMIT 1`,
	).Scan(&cur); err != nil && err != sql.ErrNoRows {
		return "USD", err
	}
	return cur, nil
}

// sumPaidRevenue returns what customers paid, by card or offline, for the
// invoices paid from start until end. Credit used on an invoice is not added:
// a top-up was counted when it was paid, and promotional credit was never paid
// for. Refunds are not taken off. A credit note on an unpaid invoice lowers
// what is paid, so it does count (ADR-061).
func sumPaidRevenue(ctx context.Context, tx *sql.Tx, start, end any, currency string) (int64, error) {
	var v int64
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(i.amount_paid_cents), 0)
		FROM invoices i
		WHERE `+paidInPeriodSQL+` AND i.currency = $3
	`, start, end, currency).Scan(&v)
	return v, err
}

// paidInPeriodSQL is true for an invoice i paid from $1 until $2, without $2
// itself.
const paidInPeriodSQL = `i.status = 'paid' AND i.paid_at >= $1 AND i.paid_at < $2`

// issuedInPeriodSQL is true for an invoice i issued from $1 until $2, without
// $2 itself. A draft is not issued yet, and a void invoice no longer counts.
const issuedInPeriodSQL = `i.status IN ('finalized', 'paid', 'uncollectible') AND i.issued_at >= $1 AND i.issued_at < $2`

// creditSoldByCurrency returns the credit from top-ups paid from start until
// end, by currency. That can be more than was paid. An unpaid top-up is a
// draft and has given no credit.
func creditSoldByCurrency(ctx context.Context, tx *sql.Tx, start, end any, defaultCurrency string) ([]CurrencyAmount, error) {
	return currencyAmounts(ctx, tx, `
		SELECT i.currency, SUM(li.commit_granted_cents)
		FROM invoices i
		JOIN invoice_line_items li ON li.invoice_id = i.id AND li.commit_granted_cents > 0
		WHERE i.billing_reason = 'topup' AND `+paidInPeriodSQL+`
		GROUP BY i.currency
		ORDER BY (i.currency = $3) DESC, SUM(li.commit_granted_cents) DESC, i.currency
	`, start, end, defaultCurrency)
}

// usageBilledByCurrency returns the usage on invoices issued from start until
// end, by currency. A sum of zero is left out.
func usageBilledByCurrency(ctx context.Context, tx *sql.Tx, start, end any, defaultCurrency string) ([]CurrencyAmount, error) {
	return currencyAmounts(ctx, tx, `
		SELECT i.currency, SUM(li.amount_cents)
		FROM invoices i
		JOIN invoice_line_items li ON li.invoice_id = i.id AND li.line_type = 'usage'
		WHERE `+issuedInPeriodSQL+`
		GROUP BY i.currency
		HAVING SUM(li.amount_cents) <> 0
		ORDER BY (i.currency = $3) DESC, SUM(li.amount_cents) DESC, i.currency
	`, start, end, defaultCurrency)
}

// currencyAmounts returns the rows (currency, amount) of a query. The result
// is never nil, so that the JSON has [] and not null.
func currencyAmounts(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]CurrencyAmount, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []CurrencyAmount{}
	for rows.Next() {
		var a CurrencyAmount
		if err := rows.Scan(&a.Currency, &a.AmountCents); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}
