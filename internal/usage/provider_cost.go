// This file keeps what the seller pays their model providers, and the margin
// report built on it. It is not what customers are billed: nothing here
// touches an invoice. ingestOneTx stores each event's cost.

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

// AuditEmitter writes an audit entry in the caller's transaction, so a rate
// change and its audit row commit together.
type AuditEmitter interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// ListProviderCostRates returns the tenant's rates, by provider, model and
// token type.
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

// HasProviderCostRates reports whether the tenant has any rate. The margin
// report uses it to tell "no rates" from "no rate matched".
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

// UpsertProviderCostRate saves a rate, new or changed, without an audit row.
// Events already stored keep their cost.
func (s *PostgresStore) UpsertProviderCostRate(ctx context.Context, tenantID string, r domain.ProviderCostRate) (domain.ProviderCostRate, error) {
	return s.UpsertProviderCostRateAudited(ctx, tenantID, r, nil)
}

// UpsertProviderCostRateAudited saves a rate and calls emit in the same
// transaction, with the rate as saved, so the audit row commits with it or
// not at all. A nil emit writes no audit row.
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

// ProviderCostRatesTx returns the tenant's rates in the caller's transaction,
// each with the rate a price list last wrote for it.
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
// writes only while the cost is as the caller read it, in before:
//   - nil: the account has no such cost;
//   - otherwise: its rate, and the rate the list last wrote, are before's.
//
// It returns false, and writes nothing, when the cost is not as read: a
// person or another request saved or deleted it since.
func (s *PostgresStore) SaveListCostTx(ctx context.Context, tx *sql.Tx, tenantID string, c domain.ProviderCostRate, before *domain.ProviderCostRate) (domain.ProviderCostRate, bool, error) {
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
			WHERE provider = $1 AND model = $2 AND token_type = $3
			  AND unit_cost_cents = $5 AND list_unit_cost_cents IS NOT DISTINCT FROM $6
			RETURNING id, tenant_id, provider, model, token_type, unit_cost_cents, currency, created_at, updated_at, list_unit_cost_cents
		`, c.Provider, c.Model, c.TokenType, c.UnitCostCents, before.UnitCostCents, before.ListUnitCostCents)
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

// DeleteProviderCostRate deletes a rate without an audit row. Events already
// stored keep their cost.
func (s *PostgresStore) DeleteProviderCostRate(ctx context.Context, tenantID, id string) error {
	return s.DeleteProviderCostRateAudited(ctx, tenantID, id, nil)
}

// DeleteProviderCostRateAudited deletes a rate and calls emit in the same
// transaction, with the deleted row, because the audit entry is then all that
// is left of it. It returns errs.ErrNotFound, without calling emit, when
// there is no such rate.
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

// CustomerCostByModel is what a customer's events of one model cost at the
// provider.
type CustomerCostByModel struct {
	Model      string
	CostMicros int64
	Events     int64
}

// The range of an int64, to check a sum Postgres returns as numeric.
var (
	maxInt64Micros = decimal.NewFromInt(math.MaxInt64)
	minInt64Micros = decimal.NewFromInt(math.MinInt64)
)

// CustomerProviderCost returns what the customer's events in [from, to) cost
// at the provider, by model, and how many events have an unknown cost.
func (s *PostgresStore) CustomerProviderCost(ctx context.Context, tenantID, customerID string, from, to time.Time) (byModel []CustomerCostByModel, unresolvedEvents int64, err error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	// Read the sum as numeric and check its range below, so a sum too large
	// gives a clear error.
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

	// Count the events that name a model but matched no rate. An event of
	// quantity 0 costs nothing, so it needs no rate.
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

// MarginModelRow is one model's line in the margin report. Attributed is true
// when the revenue is known to be the model's: the price that billed it names
// the model. Otherwise the line shows only the cost. Revenue is never split
// by a guess.
type MarginModelRow struct {
	Model string `json:"model"`
	// CostCents is the provider cost, in cents.
	CostCents    decimal.Decimal `json:"cost_cents"`
	RevenueCents int64           `json:"revenue_cents,omitempty"`
	Attributed   bool            `json:"attributed"`
	// MarginBps is this model's margin (marginBps). It is left out whenever
	// the report's own is, and when the model's revenue or cost is not known.
	MarginBps *int64 `json:"margin_bps,omitempty"`

	costMicros int64
}

// marginBps is (revenue − cost) / revenue in basis points, or nil when there
// is no revenue. The total and every line use it, so they agree.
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
	// RevenueCents estimates what the period's usage costs the customer, at
	// each subscription's latest prices. It can differ from the invoices.
	// Credits and tax are not in it.
	RevenueCents int64 `json:"revenue_cents"`
	// RevenueCurrency is empty when the revenue is in more than one currency,
	// or when no price applies.
	RevenueCurrency string `json:"revenue_currency,omitempty"`
	// RevenueCurrencies are the currencies the revenue is in. With more than
	// one, every revenue figure is 0: two currencies are never added.
	RevenueCurrencies []string `json:"revenue_currencies"`
	// CostCents is what the events cost at the provider, in cents.
	CostCents decimal.Decimal `json:"cost_cents"`
	// CostCurrency is always USD: rates are in USD, and so is the cost
	// LiteLLM reports.
	CostCurrency string `json:"cost_currency"`
	// MarginBps is left out when it would mislead:
	//   - there is no revenue, or it is not in CostCurrency;
	//   - no event has a cost (CostedEvents is 0): the margin would read
	//     100%;
	//   - some event's cost is unknown (UnresolvedEvents above 0): it would
	//     read too high.
	MarginBps *int64 `json:"margin_bps,omitempty"`
	// CostedEvents counts the events with a known cost, 0 included.
	CostedEvents int64 `json:"costed_events"`
	// CostRatesConfigured is whether the tenant has any rate. With
	// CostedEvents 0, false means none is set up, and true means none
	// matched.
	CostRatesConfigured      bool             `json:"cost_rates_configured"`
	ByModel                  []MarginModelRow `json:"by_model"`
	UnattributedRevenueCents int64            `json:"unattributed_revenue_cents"`
	UnresolvedEvents         int64            `json:"unresolved_events"`

	costMicros int64
}

// MarginAssembler builds the margin report from usage revenue and provider
// cost.
type MarginAssembler struct {
	store    *PostgresStore
	usageSvc *CustomerUsageService
}

// NewMarginAssembler needs usageSvc, which prices the usage.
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

	// Revenue is the period's usage as CustomerUsageService prices it. A
	// price that names a model gives that model its revenue.
	usage, err := a.usageSvc.Get(ctx, tenantID, customerID, CustomerUsagePeriod{From: from, To: to})
	if err != nil {
		return MarginReport{}, fmt.Errorf("rate usage window: %w", err)
	}
	revenueByModel := map[string]int64{}
	// earned holds the currencies with revenue. Without any, use those of
	// every priced meter, so an empty report still names its currency.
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

	// Two currencies cannot be added, so show no revenue.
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

	// A margin needs one currency and every event's cost.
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
	// Add the models with revenue but no known cost.
	for model, rev := range revenueByModel {
		if !seen[model] {
			rep.ByModel = append(rep.ByModel, MarginModelRow{Model: model, CostCents: decimal.Zero, RevenueCents: rev, Attributed: true})
		}
	}

	// Largest revenue first.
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

// ProviderCostHandler serves the provider cost rates and the margin report.
// Both are for the seller only: never show a provider cost to a customer.
type ProviderCostHandler struct {
	store       *PostgresStore
	margin      *MarginAssembler
	auditLogger AuditEmitter
}

// NewProviderCostHandler needs margin, which builds the margin report.
func NewProviderCostHandler(store *PostgresStore, margin *MarginAssembler) *ProviderCostHandler {
	if margin == nil {
		panic("usage.NewProviderCostHandler: the margin assembler is required")
	}
	return &ProviderCostHandler{store: store, margin: margin}
}

// SetAuditLogger sets the audit log for rate changes. Without one, as in unit
// tests, changes are not audited; audit.MustWired stops the server from
// starting that way.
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
	// Read all the rates and take the page from them: there are few.
	rates, err := h.store.ListProviderCostRates(r.Context(), tenantID)
	if err != nil {
		respond.FromError(w, r, err, "provider_cost_rate")
		return
	}
	respond.List(w, r, respond.Window(rates, page), len(rates))
}

// ProviderCostRequest is the body of PUT /v1/provider-costs. unit_cost_cents
// is kept raw, so a bad value is a 422 that names the field.
type ProviderCostRequest struct {
	Provider      string          `json:"provider"`
	Model         string          `json:"model"`
	TokenType     string          `json:"token_type"`
	UnitCostCents json.RawMessage `json:"unit_cost_cents"`
	Currency      string          `json:"currency"`
}

// parseUnitCostCents reads the cost of one token in cents: required, not
// negative, and small and short enough to store exactly
// (domain.ProviderCostLimits).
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
	// Refuse an unknown field, such as the old cost_per_token.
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
	// Take only USD. The events' costs and the margin report are in USD, so
	// another currency would make the margin wrong.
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

// upsertEmission returns the function that writes the audit row of a saved
// rate. Its action and resource type are stored values that readers match on:
// do not change them.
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

// deleteEmission returns the function that writes the audit row of a deleted
// rate, with all its values.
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

// providerCostLabel names a rate in the audit log, such as "anthropic /
// claude-sonnet-4 (input)".
func providerCostLabel(r domain.ProviderCostRate) string {
	return fmt.Sprintf("%s / %s (%s)", r.Provider, r.Model, r.TokenType)
}

// Margin serves GET /v1/customers/{id}/margin.
func (h *ProviderCostHandler) Margin(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	customerID := chi.URLParam(r, "id")
	ctx := r.Context()
	from, to, err := h.marginWindow(ctx, r)
	if err != nil {
		respond.BadRequest(w, r, err.Error())
		return
	}
	rep, err := h.margin.Get(ctx, tenantID, customerID, from, to)
	if err != nil {
		// Not found can only mean the customer.
		respond.FromError(w, r, err, "customer")
		return
	}
	respond.JSON(w, r, http.StatusOK, rep)
}

// marginWindow returns the report's period, with defaults from the request's
// time.
func (h *ProviderCostHandler) marginWindow(ctx context.Context, r *http.Request) (time.Time, time.Time, error) {
	return parseWindow(r, clock.Now(ctx))
}

// parseWindow reads from and to as RFC 3339 times. A missing one is taken
// from the 30 days that end at now.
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
