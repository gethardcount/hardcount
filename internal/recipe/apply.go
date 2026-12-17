package recipe

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// CodePriceListChanged is the 409 code of an update that does not match the
// preview whose fingerprint it sent: the plan's prices, its record, the
// account's provider costs or the list changed after the preview, or the
// markup or providers sent are not the preview's.
const CodePriceListChanged = "price_list_changed"

func errPriceListChanged() error {
	return errs.InvalidState("This update does not match the preview: the plan's prices, the account's provider costs or the price list changed after it, or the markup or providers sent are not the preview's. Preview again, then update with the same markup and providers.").WithCode(CodePriceListChanged)
}

// ApplyUpdate updates the plan from its price list as the preview with this
// fingerprint lists: each change is written, each follows_list line is
// recorded as the list's, and the plan's record takes the list version,
// markup and providers. It works the preview out again under the plan's
// lock and returns it. It refuses with 409 price_list_changed when the
// fingerprint differs or a cost moved before it was written, 404 for an
// unknown plan, and 409 plan_not_from_price_list as the preview does. An
// up-to-date plan writes nothing.
func (s *Service) ApplyUpdate(ctx context.Context, tenantID, planID string, opts UpdateOptions, fromNow bool, fingerprint string) (UpdatePreview, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return UpdatePreview{}, err
	}
	defer postgres.Rollback(tx)

	// The plan's lock comes first, as for every price write: its prices and
	// its record hold still until commit.
	plan, err := s.pricing.LockPlanTx(ctx, tx, planID)
	if errors.Is(err, errs.ErrNotFound) {
		return UpdatePreview{}, errs.NotFound("plan")
	}
	if err != nil {
		return UpdatePreview{}, err
	}
	preview, err := s.previewUpdateTx(ctx, tx, planID, opts)
	if err != nil {
		return UpdatePreview{}, err
	}
	if preview.Fingerprint != fingerprint {
		return UpdatePreview{}, errPriceListChanged()
	}
	if preview.UpToDate {
		// It writes nothing: the declaration keeps the audit-coverage
		// detector from reporting this 200 as a change with no audit row.
		audit.MarkSkip(ctx)
		return preview, nil
	}
	// On a used plan, fromNow makes the prices count from now, inside the
	// running periods; the answer and the audit row say so. A plan no
	// one has used takes them at once either way.
	if fromNow && preview.Effective == "next_period" {
		preview.Effective = "from_now"
	}
	if err := s.applyTx(ctx, tx, tenantID, plan, preview); err != nil {
		return UpdatePreview{}, err
	}
	if err := tx.Commit(); err != nil {
		return UpdatePreview{}, err
	}
	return preview, nil
}

// applyTx writes what the preview lists, on the caller's transaction, which
// holds the plan's lock: the prices, the costs, the record and the audit
// rows.
func (s *Service) applyTx(ctx context.Context, tx *sql.Tx, tenantID string, plan domain.Plan, p UpdatePreview) error {
	rec, err := s.store.GetPlanRecordTx(ctx, tx, p.PlanID)
	if err != nil {
		return err
	}
	list, _ := s.registry.ListFor(rec.RecipeKey) // previewUpdateTx found it
	written := make(map[string]decimal.Decimal, len(rec.WrittenRates)+len(p.Prices.Changes))
	maps.Copy(written, rec.WrittenRates)

	prices := make([]domain.PlanPrice, 0, len(p.Prices.Changes))
	for _, l := range p.Prices.Changes {
		meterID := l.MeterID
		if meterID == "" {
			// Creates the list's meter for an add on it, when the account
			// lacks it.
			for _, m := range list.Meters {
				if m.EventName == l.eventName {
					if meterID, err = s.meterTx(ctx, tx, tenantID, m); err != nil {
						return err
					}
					break
				}
			}
		}
		prices = append(prices, domain.PlanPrice{
			ID: l.PriceID, MeterID: meterID, DimensionMatch: l.DimensionMatch,
			PriceShape: domain.PriceShape{UnitAmountCents: *l.ListUnitAmountCents},
		})
	}
	saved, err := s.pricing.WritePricesLockedTx(ctx, tx, tenantID, p.PlanID, prices, p.Effective == "from_now")
	if err != nil {
		return err
	}
	priceIDs := make([]string, 0, len(saved))
	for _, sp := range saved {
		written[sp.ID] = sp.UnitAmountCents
		priceIDs = append(priceIDs, sp.ID)
	}
	markedPriceIDs := make([]string, 0, len(p.Prices.FollowsList))
	for _, l := range p.Prices.FollowsList {
		written[l.PriceID] = *l.ListUnitAmountCents
		markedPriceIDs = append(markedPriceIDs, l.PriceID)
	}

	costs, err := s.writeCostsTx(ctx, tx, tenantID, p.Costs, true)
	if err != nil {
		return err
	}
	if err := s.store.UpdatePlanRecordTx(ctx, tx, domain.RecipePlanRecord{
		PlanID: p.PlanID, RecipeKey: p.To.Key, RecipeVersion: p.To.Version,
		MarkupPercent: p.MarkupPercent, Providers: p.Providers, WrittenRates: written,
	}); err != nil {
		return err
	}
	return s.emitUpdated(ctx, tx, plan, p, priceIDs, markedPriceIDs, costs)
}

// emitUpdated writes the update's audit rows: one for each cost that took a
// new rate, with the rate before, as a hand PUT of the cost writes one; and
// one for the plan, naming what the update wrote. Each price write has
// already written its own row (WritePricesLockedTx). Added costs and the
// prices and costs whose rate was recorded as the list's are listed in the
// plan's row, as the install lists the costs it saves.
func (s *Service) emitUpdated(ctx context.Context, tx *sql.Tx, plan domain.Plan, p UpdatePreview, priceIDs, markedPriceIDs []string, costs costWrites) error {
	if s.auditLogger == nil {
		return nil
	}
	for _, r := range costs.rewritten {
		c := r.saved
		if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionUpdate,
			ResourceType:  "provider_cost",
			ResourceID:    c.ID,
			ResourceLabel: fmt.Sprintf("%s / %s (%s)", c.Provider, c.Model, c.TokenType),
			Metadata: map[string]any{
				"provider":               c.Provider,
				"model":                  c.Model,
				"token_type":             c.TokenType,
				"unit_cost_cents":        c.UnitCostCents.String(),
				"currency":               c.Currency,
				"before_unit_cost_cents": r.before.String(),
				"plan_id":                p.PlanID,
			},
		}); err != nil {
			return fmt.Errorf("audit emission: %w", err)
		}
	}
	if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionUpdate,
		ResourceType:  "plan",
		ResourceID:    plan.ID,
		ResourceLabel: plan.Name,
		Metadata: map[string]any{
			"from":                     p.From,
			"to":                       p.To,
			"markup_percent_from":      p.MarkupPercentFrom.String(),
			"markup_percent":           p.MarkupPercent.String(),
			"providers_from":           p.ProvidersFrom,
			"providers":                p.Providers,
			"effective":                p.Effective,
			"price_ids":                priceIDs,
			"marked_price_ids":         markedPriceIDs,
			"provider_cost_ids":        append([]string{}, costs.added...), // never null, like price_ids
			"marked_provider_cost_ids": append([]string{}, costs.marked...),
		},
	}); err != nil {
		return fmt.Errorf("audit emission: %w", err)
	}
	return nil
}
