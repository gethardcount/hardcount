// Provider cost rates + per-customer margin (ADR-079). COST — what the
// OPERATOR pays their LLM providers — is a separate ledger from PRICE (what
// the customer is billed); nothing here touches invoices or rating. The
// per-event COGS stamp itself lives in store.Ingest (single funnel); this
// file is the operator surface: rate CRUD + the margin report.
package usage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// AuditEmitter is the narrow in-tx audit seam (ADR-090). Provider-cost rate
// CRUD has no service layer — the handler is the layer that knows intent, so
// it builds the audit.Entry and the store threads the closure onto its own
// transaction: rate write and audit row commit or roll back together.
type AuditEmitter interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// --- store ---

// ListProviderCostRates returns the tenant's current rates (mode-scoped via
// RLS), ordered for the dashboard table.
func (s *PostgresStore) ListProviderCostRates(ctx context.Context, tenantID string) ([]domain.ProviderCostRate, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT id, tenant_id, provider, model, token_type, unit_cost_cents, currency, created_at, updated_at
		FROM provider_cost_rates
		WHERE tenant_id = $1
		ORDER BY provider, model, token_type
	`, tenantID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []domain.ProviderCostRate
	for rows.Next() {
		var r domain.ProviderCostRate
		if err := rows.Scan(&r.ID, &r.TenantID, &r.Provider, &r.Model, &r.TokenType,
			&r.UnitCostCents, &r.Currency, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// HasProviderCostRates reports whether the tenant has any provider cost rate
// in the current mode (RLS-scoped). The margin report uses it to tell "no
// rates set up" apart from "rates exist but none matched".
func (s *PostgresStore) HasProviderCostRates(ctx context.Context, tenantID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	var has bool
	err = tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM provider_cost_rates WHERE tenant_id = $1)`, tenantID).Scan(&has)
	return has, err
}

// UpsertProviderCostRate creates or edits-in-place the rate for a key
// (current-rate semantics, ADR-079 D1: the per-event stamp is the history;
// editing a rate only affects FUTURE events).
func (s *PostgresStore) UpsertProviderCostRate(ctx context.Context, tenantID string, r domain.ProviderCostRate) (domain.ProviderCostRate, error) {
	return s.UpsertProviderCostRateAudited(ctx, tenantID, r, nil)
}

// UpsertProviderCostRateAudited is UpsertProviderCostRate with an in-tx audit
// emission hook: the rate write and its audit row commit or roll back together
// (ADR-090 shared fate). The store owns the transaction and exposes it to the
// closure; the caller (the handler — this surface has no service) owns row
// content. emit sees the PERSISTED rate, so the audit row carries the
// store-assigned id and the values as they actually landed. nil emit =
// unaudited upsert (unit-test / non-request callers).
//
// The emission is unconditional on success by construction: an
// INSERT … ON CONFLICT DO UPDATE … RETURNING that scans a row always wrote
// one (a same-values re-PUT still bumps updated_at — a real mutation), so
// there is no zero-row arm to fabricate evidence for.
func (s *PostgresStore) UpsertProviderCostRateAudited(
	ctx context.Context, tenantID string, r domain.ProviderCostRate,
	emit func(tx *sql.Tx, out domain.ProviderCostRate) error,
) (domain.ProviderCostRate, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.ProviderCostRate{}, err
	}
	defer postgres.Rollback(tx)

	err = tx.QueryRowContext(ctx, `
		INSERT INTO provider_cost_rates (tenant_id, provider, model, token_type, unit_cost_cents, currency)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, livemode, provider, model, token_type)
		DO UPDATE SET unit_cost_cents = EXCLUDED.unit_cost_cents,
		              currency = EXCLUDED.currency,
		              updated_at = now()
		RETURNING id, tenant_id, provider, model, token_type, unit_cost_cents, currency, created_at, updated_at
	`, tenantID, r.Provider, r.Model, r.TokenType, r.UnitCostCents, r.Currency,
	).Scan(&r.ID, &r.TenantID, &r.Provider, &r.Model, &r.TokenType,
		&r.UnitCostCents, &r.Currency, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return domain.ProviderCostRate{}, err
	}
	if emit != nil {
		if err := emit(tx, r); err != nil {
			return domain.ProviderCostRate{}, fmt.Errorf("audit emission: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return domain.ProviderCostRate{}, err
	}
	return r, nil
}

// ProviderCostRatesTx returns the costs the caller's transaction sees (its
// account's, in its mode), each with the rate a price list last wrote for
// it.
func (s *PostgresStore) ProviderCostRatesTx(ctx context.Context, tx *sql.Tx) ([]domain.ProviderCostRate, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, tenant_id, provider, model, token_type, unit_cost_cents, currency, created_at, updated_at, list_unit_cost_cents
		FROM provider_cost_rates
		ORDER BY provider, model, token_type
	`)
	if err != nil {
		return nil, fmt.Errorf("read provider costs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []domain.ProviderCostRate
	for rows.Next() {
		var r domain.ProviderCostRate
		if err := rows.Scan(&r.ID, &r.TenantID, &r.Provider, &r.Model, &r.TokenType,
			&r.UnitCostCents, &r.Currency, &r.CreatedAt, &r.UpdatedAt, &r.ListUnitCostCents); err != nil {
			return nil, fmt.Errorf("read provider costs: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveListCostTx saves the rate a price list gives a cost, in USD, on the
// caller's transaction, and records it as the rate the list last wrote. It
// writes a cost that is missing, or one that is still the list's: its rate
// equals the rate the list last wrote. It leaves a person's cost alone,
// even one saved by a request that committed after the caller read the
// costs, and then returns false.
func (s *PostgresStore) SaveListCostTx(ctx context.Context, tx *sql.Tx, tenantID string, c domain.ProviderCostRate) (domain.ProviderCostRate, bool, error) {
	err := tx.QueryRowContext(ctx, `
		INSERT INTO provider_cost_rates (tenant_id, provider, model, token_type, unit_cost_cents, currency, list_unit_cost_cents)
		VALUES ($1, $2, $3, $4, $5, 'USD', $5)
		ON CONFLICT (tenant_id, livemode, provider, model, token_type)
		DO UPDATE SET unit_cost_cents = EXCLUDED.unit_cost_cents,
		              list_unit_cost_cents = EXCLUDED.unit_cost_cents,
		              updated_at = now()
		WHERE provider_cost_rates.unit_cost_cents = provider_cost_rates.list_unit_cost_cents
		RETURNING id, tenant_id, provider, model, token_type, unit_cost_cents, currency, created_at, updated_at, list_unit_cost_cents
	`, tenantID, c.Provider, c.Model, c.TokenType, c.UnitCostCents,
	).Scan(&c.ID, &c.TenantID, &c.Provider, &c.Model, &c.TokenType,
		&c.UnitCostCents, &c.Currency, &c.CreatedAt, &c.UpdatedAt, &c.ListUnitCostCents)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ProviderCostRate{}, false, nil
	}
	if err != nil {
		return domain.ProviderCostRate{}, false, fmt.Errorf("save provider cost %s / %s (%s): %w", c.Provider, c.Model, c.TokenType, err)
	}
	return c, true, nil
}

// SaveListCostExactTx saves the rate a price list gives a cost, as
// SaveListCostTx does, but only while the cost is exactly as the caller
// read it: missing when before is nil, otherwise at before, with before
// also the rate the list last wrote. Any other state, such as a cost
// deleted, saved by hand or saved by another update after the read, is
// left alone, and it returns false.
func (s *PostgresStore) SaveListCostExactTx(ctx context.Context, tx *sql.Tx, tenantID string, c domain.ProviderCostRate, before *decimal.Decimal) (domain.ProviderCostRate, bool, error) {
	var row *sql.Row
	if before == nil {
		row = tx.QueryRowContext(ctx, `
			INSERT INTO provider_cost_rates (tenant_id, provider, model, token_type, unit_cost_cents, currency, list_unit_cost_cents)
			VALUES ($1, $2, $3, $4, $5, 'USD', $5)
			ON CONFLICT (tenant_id, livemode, provider, model, token_type) DO NOTHING
			RETURNING id, tenant_id, provider, model, token_type, unit_cost_cents, currency, created_at, updated_at, list_unit_cost_cents
		`, tenantID, c.Provider, c.Model, c.TokenType, c.UnitCostCents)
	} else {
		row = tx.QueryRowContext(ctx, `
			UPDATE provider_cost_rates SET unit_cost_cents = $4, list_unit_cost_cents = $4, updated_at = now()
			WHERE provider = $1 AND model = $2 AND token_type = $3 AND unit_cost_cents = $5 AND list_unit_cost_cents = $5
			RETURNING id, tenant_id, provider, model, token_type, unit_cost_cents, currency, created_at, updated_at, list_unit_cost_cents
		`, c.Provider, c.Model, c.TokenType, c.UnitCostCents, *before)
	}
	err := row.Scan(&c.ID, &c.TenantID, &c.Provider, &c.Model, &c.TokenType,
		&c.UnitCostCents, &c.Currency, &c.CreatedAt, &c.UpdatedAt, &c.ListUnitCostCents)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ProviderCostRate{}, false, nil
	}
	if err != nil {
		return domain.ProviderCostRate{}, false, fmt.Errorf("save provider cost %s / %s (%s): %w", c.Provider, c.Model, c.TokenType, err)
	}
	return c, true, nil
}

// MarkListCostTx records a cost's rate as the rate the list last wrote, on
// the caller's transaction, while the rate is still the one in c and not
// yet recorded, and returns the cost. Otherwise it leaves the cost alone
// and returns false. The rate itself is not changed.
func (s *PostgresStore) MarkListCostTx(ctx context.Context, tx *sql.Tx, c domain.ProviderCostRate) (domain.ProviderCostRate, bool, error) {
	err := tx.QueryRowContext(ctx, `
		UPDATE provider_cost_rates SET list_unit_cost_cents = unit_cost_cents
		WHERE provider = $1 AND model = $2 AND token_type = $3 AND unit_cost_cents = $4
		  AND list_unit_cost_cents IS DISTINCT FROM unit_cost_cents
		RETURNING id, tenant_id, provider, model, token_type, unit_cost_cents, currency, created_at, updated_at, list_unit_cost_cents
	`, c.Provider, c.Model, c.TokenType, c.UnitCostCents,
	).Scan(&c.ID, &c.TenantID, &c.Provider, &c.Model, &c.TokenType,
		&c.UnitCostCents, &c.Currency, &c.CreatedAt, &c.UpdatedAt, &c.ListUnitCostCents)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ProviderCostRate{}, false, nil
	}
	if err != nil {
		return domain.ProviderCostRate{}, false, fmt.Errorf("mark provider cost %s / %s (%s) as the list's: %w", c.Provider, c.Model, c.TokenType, err)
	}
	return c, true, nil
}

// DeleteProviderCostRate removes a rate row. Stamped events keep their
// snapshot (documented — deletion never rewrites history).
func (s *PostgresStore) DeleteProviderCostRate(ctx context.Context, tenantID, id string) error {
	return s.DeleteProviderCostRateAudited(ctx, tenantID, id, nil)
}

// DeleteProviderCostRateAudited is DeleteProviderCostRate with an in-tx audit
// emission hook (ADR-090 shared fate). Two properties matter here:
//
//   - emit runs ONLY on a row that actually vanished. DELETE … RETURNING
//     yields a row iff exactly one was removed; a miss is sql.ErrNoRows →
//     errs.ErrNotFound with no emission, so deleting a nonexistent rate can
//     never fabricate a "deleted" record.
//   - emit receives the DELETED row, read inside the tx. The row is gone
//     afterwards, so the audit entry is the only surviving description of what
//     the operator removed — an id alone would be unresolvable forever.
func (s *PostgresStore) DeleteProviderCostRateAudited(
	ctx context.Context, tenantID, id string,
	emit func(tx *sql.Tx, deleted domain.ProviderCostRate) error,
) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	var deleted domain.ProviderCostRate
	err = tx.QueryRowContext(ctx, `
		DELETE FROM provider_cost_rates
		WHERE tenant_id = $1 AND id = $2
		RETURNING id, tenant_id, provider, model, token_type, unit_cost_cents, currency, created_at, updated_at
	`, tenantID, id).Scan(&deleted.ID, &deleted.TenantID, &deleted.Provider, &deleted.Model,
		&deleted.TokenType, &deleted.UnitCostCents, &deleted.Currency, &deleted.CreatedAt, &deleted.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return errs.ErrNotFound
	}
	if err != nil {
		return err
	}
	if emit != nil {
		if err := emit(tx, deleted); err != nil {
			return fmt.Errorf("audit emission: %w", err)
		}
	}
	return tx.Commit()
}

// CustomerCostByModel aggregates the stamped COGS for one customer's window:
// per-model cost plus the honesty counters (ADR-079 D7 — 'unresolved' =
// token events that carried costable dims but matched no rate: the
// actionable signal; 'not_applicable' events are excluded so they can't
// drown it).
type CustomerCostByModel struct {
	Model      string
	CostMicros int64
	Events     int64
}

// The int64 range of a provider-cost sum, which Postgres adds as numeric.
var (
	maxInt64Micros = decimal.NewFromInt(math.MaxInt64)
	minInt64Micros = decimal.NewFromInt(math.MinInt64)
)

func (s *PostgresStore) CustomerProviderCost(ctx context.Context, tenantID, customerID string, from, to time.Time) (byModel []CustomerCostByModel, unresolvedEvents int64, err error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	// The sum is read as numeric (SUM of bigint) and range-checked here, so
	// a total past int64 is a named error rather than a cast failure.
	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(properties->>'model', properties->>'model_raw', '(unknown)') AS model,
			COALESCE(SUM(provider_cost_micros), 0),
			COUNT(*)
		FROM usage_events
		WHERE tenant_id = $1 AND customer_id = $2
		  AND timestamp >= $3 AND timestamp < $4
		  AND provider_cost_micros IS NOT NULL
		GROUP BY 1
		ORDER BY 2 DESC
	`, tenantID, customerID, from, to)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var m CustomerCostByModel
		var sum decimal.Decimal
		if err := rows.Scan(&m.Model, &sum, &m.Events); err != nil {
			return nil, 0, err
		}
		if sum.GreaterThan(maxInt64Micros) || sum.LessThan(minInt64Micros) {
			return nil, 0, fmt.Errorf("provider cost of model %q: %w", m.Model, domain.ErrAmountOverflow)
		}
		m.CostMicros = sum.IntPart()
		byModel = append(byModel, m)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	// Unresolved = costable-but-unmatched: source is NULL AND no stamp.
	// ('not_applicable' rows are excluded by the source IS NULL predicate.)
	// A row of 0 costs 0 at any rate, so it needs none: a LiteLLM call whose
	// whole prompt was cached has an input row of 0.
	err = tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM usage_events
		WHERE tenant_id = $1 AND customer_id = $2
		  AND timestamp >= $3 AND timestamp < $4
		  AND provider_cost_micros IS NULL AND provider_cost_source IS NULL
		  AND quantity <> 0
	`, tenantID, customerID, from, to).Scan(&unresolvedEvents)
	if err != nil {
		return nil, 0, err
	}
	return byModel, unresolvedEvents, nil
}

// --- margin assembly ---

// MarginModelRow is one per-model line of the margin report. RevenueCents
// and MarginBps are set ONLY when the model's revenue is honestly
// attributable (the winning price names `model` in its dimension_match);
// otherwise
// Attributed=false and only cost renders — never a heuristic allocation
// (ADR-079 D6).
type MarginModelRow struct {
	Model string `json:"model"`
	// CostCents is the stamped provider cost in cents, exactly the stored
	// micro-dollars ÷ 10^4 (ADR-130 §3).
	CostCents    decimal.Decimal `json:"cost_cents"`
	RevenueCents int64           `json:"revenue_cents,omitempty"`
	Attributed   bool            `json:"attributed"`
	// MarginBps is this model's margin, by the same formula as the
	// report's headline (marginBps). Omitted whenever the headline is
	// (currency, unresolved cost) and also when the row has no attributed
	// revenue or no stamped cost of its own: either way it is a margin
	// nobody measured.
	MarginBps *int64 `json:"margin_bps,omitempty"`

	costMicros int64
}

// marginBps is (revenue − cost) / revenue in basis points, rounded half
// away from zero. Cost is micro-dollars, revenue cents. Nil when there is
// no revenue to divide by. The headline and every per-model row use it, so
// a row and the total can never disagree on the arithmetic.
func marginBps(revenueCents, costMicros int64) *int64 {
	if revenueCents <= 0 {
		return nil
	}
	costCents := decimal.NewFromInt(costMicros).Div(decimal.NewFromInt(10000)) // micros → cents (1e4)
	revCents := decimal.NewFromInt(revenueCents)
	bps := revCents.Sub(costCents).Div(revCents).Mul(decimal.NewFromInt(10000)).Round(0).IntPart()
	return &bps
}

type MarginReport struct {
	CustomerID string    `json:"customer_id"`
	From       time.Time `json:"from"`
	To         time.Time `json:"to"`
	// Headline (always correct): total rated usage revenue vs total
	// stamped provider cost for the window. Rated USAGE revenue — base
	// fees, credits, and taxes are not in this number (it is a usage
	// unit-economics view, not GAAP margin; the UI copy says so).
	RevenueCents int64 `json:"revenue_cents"`
	// RevenueCurrency is the currency of RevenueCents: the currency of the
	// price rules that rated it (ADR-100 keeps a customer's prices in one
	// currency). Empty when the window's revenue spans more than one
	// currency, or when the customer has no priced meter.
	RevenueCurrency string `json:"revenue_currency,omitempty"`
	// RevenueCurrencies are the currencies the window's revenue is in. With
	// more than one (a customer with no billing profile currency can move to
	// a plan in another), every revenue figure is 0: amounts of two
	// currencies are never added.
	RevenueCurrencies []string `json:"revenue_currencies"`
	// CostCents is the window's stamped provider cost in cents, exactly the
	// stored micro-dollars ÷ 10^4 (ADR-130 §3).
	CostCents decimal.Decimal `json:"cost_cents"`
	// CostCurrency is the currency of CostCents. Always USD: provider cost
	// rates are USD only, and LiteLLM reports its cost in dollars.
	CostCurrency string `json:"cost_currency"`
	// MarginBps = (revenue − cost) / revenue in basis points; omitted
	// when revenue is 0, when revenue is not in CostCurrency (a margin
	// across two currencies would be a made-up number), when no event
	// in the window carries a provider cost (CostedEvents == 0), and when
	// some event's cost is unknown (UnresolvedEvents > 0). Without a cost
	// the formula reads 100%; with part of the cost missing it reads too
	// high. Either way it is a margin nobody measured.
	MarginBps *int64 `json:"margin_bps,omitempty"`
	// CostedEvents counts the window's events that carry a stamped provider
	// cost (zero cost included). Zero means the cost side is unknown, not
	// free.
	CostedEvents int64 `json:"costed_events"`
	// CostRatesConfigured is whether the tenant has any provider cost rate
	// at all. False with CostedEvents == 0 means "set up Provider costs";
	// true means the rates exist but none matched this usage.
	CostRatesConfigured      bool             `json:"cost_rates_configured"`
	ByModel                  []MarginModelRow `json:"by_model"`
	UnattributedRevenueCents int64            `json:"unattributed_revenue_cents"`
	UnresolvedEvents         int64            `json:"unresolved_events"`

	costMicros int64
}

// MarginAssembler joins stamped COGS with rated usage revenue.
type MarginAssembler struct {
	store    *PostgresStore
	usageSvc *CustomerUsageService
}

// NewMarginAssembler requires the customer usage service: the report rates
// its usage through it.
func NewMarginAssembler(store *PostgresStore, usageSvc *CustomerUsageService) *MarginAssembler {
	if usageSvc == nil {
		panic("usage.NewMarginAssembler: the customer usage service is required")
	}
	return &MarginAssembler{store: store, usageSvc: usageSvc}
}

func (a *MarginAssembler) Get(ctx context.Context, tenantID, customerID string, from, to time.Time) (MarginReport, error) {
	rep := MarginReport{CustomerID: customerID, From: from, To: to, CostCurrency: "USD", ByModel: []MarginModelRow{}}

	byModel, unresolved, err := a.store.CustomerProviderCost(ctx, tenantID, customerID, from, to)
	if err != nil {
		return MarginReport{}, fmt.Errorf("aggregate provider cost: %w", err)
	}
	rep.UnresolvedEvents = unresolved
	rep.CostRatesConfigured, err = a.store.HasProviderCostRates(ctx, tenantID)
	if err != nil {
		return MarginReport{}, fmt.Errorf("provider cost rates: %w", err)
	}

	// Revenue: rated usage for the same window (an estimate at each
	// subscription's current-period prices, ADR-130 §10), attributed per
	// model ONLY where the winning price's dimension_match names a model.
	usage, err := a.usageSvc.Get(ctx, tenantID, customerID, CustomerUsagePeriod{From: from, To: to})
	if err != nil {
		return MarginReport{}, fmt.Errorf("rate usage window: %w", err)
	}
	revenueByModel := map[string]int64{}
	// Currencies of the meters that earned revenue; with no revenue, of
	// every priced meter, so an empty window still names the currency.
	earned, priced := map[string]bool{}, map[string]bool{}
	for _, m := range usage.Meters {
		if m.Currency != "" {
			priced[m.Currency] = true
			if m.TotalAmountCents != 0 {
				earned[m.Currency] = true
			}
		}
		for _, r := range m.Prices {
			if r.NoPrice {
				continue
			}
			var err error
			if model := r.DimensionMatch["model"]; model != "" {
				revenueByModel[model], err = domain.SumCents(revenueByModel[model], r.AmountCents)
			} else {
				rep.UnattributedRevenueCents, err = domain.SumCents(rep.UnattributedRevenueCents, r.AmountCents)
			}
			if err == nil {
				rep.RevenueCents, err = domain.SumCents(rep.RevenueCents, r.AmountCents)
			}
			if err != nil {
				return MarginReport{}, fmt.Errorf("margin revenue: %w", err)
			}
		}
	}

	// Revenue in two currencies has no total, nor has a model's.
	rep.RevenueCurrencies = slices.Sorted(maps.Keys(earned))
	if len(earned) > 1 {
		rep.RevenueCents, rep.UnattributedRevenueCents = 0, 0
		for model := range revenueByModel {
			revenueByModel[model] = 0
		}
	}
	if rep.RevenueCurrencies == nil {
		rep.RevenueCurrencies = []string{}
	}

	currencies := earned
	if len(currencies) == 0 {
		currencies = priced
	}
	if len(currencies) == 1 {
		for c := range currencies {
			rep.RevenueCurrency = c
		}
	}

	// A margin needs revenue and cost in one currency and every event's
	// cost known. A row also needs its own revenue and its own stamped cost
	// (every byModel entry has one: the query keeps only costed events).
	measurable := rep.RevenueCurrency == rep.CostCurrency && rep.UnresolvedEvents == 0

	seen := map[string]bool{}
	for _, c := range byModel {
		if rep.costMicros, err = domain.SumCents(rep.costMicros, c.CostMicros); err != nil {
			return MarginReport{}, fmt.Errorf("margin cost: %w", err)
		}
		rep.CostedEvents += c.Events
		row := MarginModelRow{Model: c.Model, CostCents: domain.MicrosToCents(c.CostMicros), costMicros: c.CostMicros}
		if rev, ok := revenueByModel[c.Model]; ok {
			row.RevenueCents, row.Attributed = rev, true
			if measurable {
				row.MarginBps = marginBps(rev, c.CostMicros)
			}
		}
		rep.ByModel = append(rep.ByModel, row)
		seen[c.Model] = true
	}
	// Models with attributed revenue but no stamped cost still render.
	for model, rev := range revenueByModel {
		if !seen[model] {
			rep.ByModel = append(rep.ByModel, MarginModelRow{Model: model, CostCents: decimal.Zero, RevenueCents: rev, Attributed: true})
		}
	}

	// Largest bill first; the map walk above has no order of its own.
	sort.SliceStable(rep.ByModel, func(i, j int) bool {
		a, b := rep.ByModel[i], rep.ByModel[j]
		if a.RevenueCents != b.RevenueCents {
			return a.RevenueCents > b.RevenueCents
		}
		if a.costMicros != b.costMicros {
			return a.costMicros > b.costMicros
		}
		return a.Model < b.Model
	})

	if measurable && rep.CostedEvents > 0 {
		rep.MarginBps = marginBps(rep.RevenueCents, rep.costMicros)
	}
	rep.CostCents = domain.MicrosToCents(rep.costMicros)
	return rep, nil
}

// --- handler ---

// ProviderCostHandler is the operator surface: rate CRUD + margin report.
// Operator-auth only — COGS never renders on customer-facing pages.
type ProviderCostHandler struct {
	store       *PostgresStore
	margin      *MarginAssembler
	auditLogger AuditEmitter
}

// NewProviderCostHandler requires the margin assembler, which serves the
// margin report.
func NewProviderCostHandler(store *PostgresStore, margin *MarginAssembler) *ProviderCostHandler {
	if margin == nil {
		panic("usage.NewProviderCostHandler: the margin assembler is required")
	}
	return &ProviderCostHandler{store: store, margin: margin}
}

// SetAuditLogger wires in-tx audit emission for the rate mutations (ADR-090).
// There is no provider-cost service, so the handler builds the entry — it is
// the layer that knows the operator's intent — and hands it to the store's
// …Audited variants, which run it on the write's own transaction. A nil
// emitter skips emission (keeps handler unit tests fake-friendly); the
// composition root's audit.MustWired check is what makes a forgotten wiring
// line fail loudly at boot instead of silently un-auditing the routes.
func (h *ProviderCostHandler) SetAuditLogger(a AuditEmitter) { h.auditLogger = a }

func (h *ProviderCostHandler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.list)
	r.Put("/", h.upsert)
	r.Delete("/{id}", h.delete)
	return r
}

func (h *ProviderCostHandler) list(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	// The rate table is read whole (ingest reads it too) and paged here.
	rates, err := h.store.ListProviderCostRates(r.Context(), tenantID)
	if err != nil {
		respond.FromError(w, r, err, "provider_cost_rate")
		return
	}
	respond.List(w, r, respond.Window(rates, page), len(rates))
}

// ProviderCostRequest is the PUT /v1/provider-costs body, decoded strictly:
// an unknown field is a 422 naming it. unit_cost_cents is kept raw so every
// bad value is a 422 naming it (domain.ParseDecimal), not a 400 for the
// whole body.
type ProviderCostRequest struct {
	Provider      string          `json:"provider"`
	Model         string          `json:"model"`
	TokenType     string          `json:"token_type"`
	UnitCostCents json.RawMessage `json:"unit_cost_cents"`
	Currency      string          `json:"currency"`
}

// parseUnitCostCents reads unit_cost_cents, cents per token: required, 0 or
// more, inside domain.ProviderCostLimits (the column is NUMERIC(22,12), which
// would round a 13th decimal place away and refuses 10^10 or more).
func parseUnitCostCents(raw json.RawMessage) (decimal.Decimal, error) {
	cost, ok, err := domain.ParseDecimal("unit_cost_cents", raw)
	if err != nil {
		return decimal.Decimal{}, err
	}
	if !ok {
		return decimal.Decimal{}, errs.Required("unit_cost_cents")
	}
	if cost, err = domain.CheckDecimal("unit_cost_cents", cost, domain.ProviderCostLimits); err != nil {
		return decimal.Decimal{}, err
	}
	if cost.IsNegative() {
		return decimal.Decimal{}, errs.Invalid("unit_cost_cents", "must be zero or positive")
	}
	return cost, nil
}

func (h *ProviderCostHandler) upsert(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	var req ProviderCostRequest
	// Strict, so an old field such as cost_per_token is a 422 naming it,
	// even beside unit_cost_cents.
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	in := domain.ProviderCostRate{
		Provider:  strings.TrimSpace(strings.ToLower(req.Provider)),
		Model:     strings.TrimSpace(req.Model),
		TokenType: strings.TrimSpace(strings.ToLower(req.TokenType)),
		Currency:  req.Currency,
	}
	if in.Provider == "" || in.Model == "" || in.TokenType == "" {
		respond.FromError(w, r, errs.Required("provider, model, token_type"), "provider_cost_rate")
		return
	}
	cost, err := parseUnitCostCents(req.UnitCostCents)
	if err != nil {
		respond.FromError(w, r, err, "provider_cost_rate")
		return
	}
	in.UnitCostCents = cost
	// Rates are US cents only. The cost stamp, the margin report and
	// LiteLLM's own cost all count in USD, so a rate in another currency was
	// stored and then read as USD, putting margin off by the exchange rate.
	in.Currency = strings.ToUpper(strings.TrimSpace(in.Currency))
	if in.Currency == "" {
		in.Currency = "USD"
	}
	if in.Currency != "USD" {
		respond.FromError(w, r, errs.Invalid("currency", "provider cost rates are in USD only"), "provider_cost_rate")
		return
	}
	out, err := h.store.UpsertProviderCostRateAudited(r.Context(), tenantID, in, h.upsertEmission(r.Context()))
	if err != nil {
		respond.FromError(w, r, err, "provider_cost_rate")
		return
	}
	respond.JSON(w, r, http.StatusOK, out)
}

// upsertEmission builds the in-tx audit row for PUT /v1/provider-costs. Wire
// strings are FROZEN vocabulary: action "update" (the route is an upsert —
// the operator is setting the current rate for a key; ADR-079 D1 gives the
// row edit-in-place semantics) and resource_type "provider_cost". Metadata
// carries the full rate so a post-mortem can answer "what did this cost
// become, and what was it billed against?" without the row still existing.
func (h *ProviderCostHandler) upsertEmission(ctx context.Context) func(tx *sql.Tx, out domain.ProviderCostRate) error {
	if h.auditLogger == nil {
		return nil
	}
	return func(tx *sql.Tx, out domain.ProviderCostRate) error {
		return h.auditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionUpdate,
			ResourceType:  "provider_cost",
			ResourceID:    out.ID,
			ResourceLabel: providerCostLabel(out),
			Metadata: map[string]any{
				"provider":        out.Provider,
				"model":           out.Model,
				"token_type":      out.TokenType,
				"unit_cost_cents": out.UnitCostCents.String(),
				"currency":        out.Currency,
			},
		})
	}
}

func (h *ProviderCostHandler) delete(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	if err := h.store.DeleteProviderCostRateAudited(r.Context(), tenantID, chi.URLParam(r, "id"), h.deleteEmission(r.Context())); err != nil {
		respond.FromError(w, r, err, "provider_cost_rate")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteEmission builds the in-tx audit row for DELETE
// /v1/provider-costs/{id}. It only ever runs when a row was actually removed
// (the store's DELETE … RETURNING gate), and it describes the row that was
// removed — the deleted rate is unrecoverable, so the metadata IS the record.
func (h *ProviderCostHandler) deleteEmission(ctx context.Context) func(tx *sql.Tx, deleted domain.ProviderCostRate) error {
	if h.auditLogger == nil {
		return nil
	}
	return func(tx *sql.Tx, deleted domain.ProviderCostRate) error {
		return h.auditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionDelete,
			ResourceType:  "provider_cost",
			ResourceID:    deleted.ID,
			ResourceLabel: providerCostLabel(deleted),
			Metadata: map[string]any{
				"provider":        deleted.Provider,
				"model":           deleted.Model,
				"token_type":      deleted.TokenType,
				"unit_cost_cents": deleted.UnitCostCents.String(),
				"currency":        deleted.Currency,
			},
		})
	}
}

// providerCostLabel is the human-readable identity of a rate in the audit
// list ("anthropic / claude-sonnet-4 (input)") — the rate's natural key, since
// its id means nothing to an operator reading the log.
func providerCostLabel(r domain.ProviderCostRate) string {
	return fmt.Sprintf("%s / %s (%s)", r.Provider, r.Model, r.TokenType)
}

// Margin serves GET /v1/customers/{id}/margin?from&to (operator auth;
// mounted from the router next to the other customer subresources).
func (h *ProviderCostHandler) Margin(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	customerID := chi.URLParam(r, "id")
	// One instant for the report, the request's: the default window and the
	// rated usage then agree.
	ctx := r.Context()
	from, to, err := h.marginWindow(ctx, r)
	if err != nil {
		respond.BadRequest(w, r, err.Error())
		return
	}
	rep, err := h.margin.Get(ctx, tenantID, customerID, from, to)
	if err != nil {
		// The one not-found the report can hit is the customer's.
		respond.FromError(w, r, err, "customer")
		return
	}
	respond.JSON(w, r, http.StatusOK, rep)
}

// marginWindow is the Margin handler's [from, to): the request's bounds,
// with missing ones defaulted around the report's instant, the one ctx
// carries.
func (h *ProviderCostHandler) marginWindow(ctx context.Context, r *http.Request) (time.Time, time.Time, error) {
	return parseWindow(r, clock.Now(ctx))
}

// parseWindow reads from/to (RFC3339); a missing bound defaults to the
// last 30 days ending at now, the report's instant.
func parseWindow(r *http.Request, now time.Time) (time.Time, time.Time, error) {
	q := r.URL.Query()
	var from, to time.Time
	if q.Get("from") == "" || q.Get("to") == "" {
		from, to = now.AddDate(0, 0, -30), now
	}
	if v := r.URL.Query().Get("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("from: must be RFC3339")
		}
		from = t
	}
	if v := r.URL.Query().Get("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("to: must be RFC3339")
		}
		to = t
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, fmt.Errorf("from must be before to")
	}
	return from, to, nil
}
