package pricelist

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

// CodePriceListChanged is the 409 code of an update that no longer matches
// its preview: the plan, the account's provider costs or the list changed
// since, or the request sent another markup or other providers.
const CodePriceListChanged = "price_list_changed"

func errPriceListChanged() error {
	return errs.InvalidState("This update does not match the preview: the plan's prices, the account's provider costs or the price list changed after it, or the markup or providers sent are not the preview's. Preview again, then update with the same markup and providers.").WithCode(CodePriceListChanged)
}

// ApplyUpdate updates the plan from its price list and returns the preview of
// what it changed. fingerprint identifies the preview the caller saw, so
// nothing is applied that they did not see. In one transaction it saves each
// changed price and cost, and the plan's record: the list's version, the
// markup, the providers, and the rates the list wrote. A plan that is up to
// date gets no write.
//
// It returns 409 price_list_changed when the preview is no longer the same or
// a cost changed before it was saved, 404 for an unknown plan, and 409
// plan_not_from_price_list for a plan no list made or whose list is gone.
func (s *Service) ApplyUpdate(ctx context.Context, tenantID, planID string, opts UpdateOptions, fromNow bool, fingerprint string) (UpdatePreview, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return UpdatePreview{}, err
	}
	defer postgres.Rollback(tx)

	// Lock the plan first, so its prices and its record cannot change before
	// the commit.
	plan, err := s.pricing.LockPlanTx(ctx, tx, planID)
	if errors.Is(err, errs.ErrNotFound) {
		return UpdatePreview{}, errs.NotFound("plan")
	}
	if err != nil {
		return UpdatePreview{}, err
	}
	u, err := s.planUpdateTx(ctx, tx, planID, opts)
	if err != nil {
		return UpdatePreview{}, err
	}
	preview := &u.preview
	if preview.Fingerprint != fingerprint {
		return UpdatePreview{}, errPriceListChanged()
	}
	if preview.UpToDate {
		// Nothing to write. Say so, or the audit check reports this POST as a
		// change without an audit row.
		audit.MarkSkip(ctx)
		return *preview, nil
	}
	// A never-used plan takes the prices at once, so fromNow changes nothing
	// there.
	if fromNow && preview.Effective == "next_period" {
		preview.Effective = "from_now"
	}
	if err := s.applyTx(ctx, tx, tenantID, plan, u); err != nil {
		return UpdatePreview{}, err
	}
	if err := tx.Commit(); err != nil {
		return UpdatePreview{}, err
	}
	return *preview, nil
}

// applyTx writes the update on the caller's transaction, which must hold the
// plan's lock: the prices, the costs, the record and the audit rows.
func (s *Service) applyTx(ctx context.Context, tx *sql.Tx, tenantID string, plan domain.Plan, u planUpdate) error {
	p := u.preview
	written := make(map[string]decimal.Decimal, len(u.record.WrittenRates)+len(p.Prices.Changes))
	maps.Copy(written, u.record.WrittenRates)
	maps.Copy(written, u.atListRate)

	prices := make([]domain.PlanPrice, 0, len(p.Prices.Changes))
	for _, l := range p.Prices.Changes {
		meterID := l.MeterID
		if meterID == "" {
			// The account lacks this meter: create it.
			for _, m := range u.list.Meters {
				if m.EventName == l.eventName {
					var err error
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

	costs, err := s.writeCostsTx(ctx, tx, tenantID, u.costs, errPriceListChanged())
	if err != nil {
		return err
	}
	if err := s.store.UpdatePlanRecordTx(ctx, tx, domain.PlanPriceListRecord{
		PlanID: p.PlanID, ListKey: p.To.Key, ListVersion: p.To.Version,
		MarkupPercent: p.MarkupPercent, Providers: p.Providers, WrittenRates: written,
	}); err != nil {
		return err
	}
	return s.emitUpdated(ctx, tx, plan, u, priceIDs, costs)
}

// emitUpdated writes the audit rows of an update: one for the plan, and one
// for each cost whose rate changed. The plan's row lists the prices written
// and the costs added. Each price already has its own row
// (WritePricesLockedTx). costs holds the saved costs, in the order of
// u.costs.
func (s *Service) emitUpdated(ctx context.Context, tx *sql.Tx, plan domain.Plan, u planUpdate, priceIDs []string, costs []domain.ProviderCostRate) error {
	if s.auditLogger == nil {
		return nil
	}
	p := u.preview
	addedCostIDs := []string{} // [] in the audit row, not null
	for i, c := range costs {
		before := u.costs[i].before
		if before == nil {
			addedCostIDs = append(addedCostIDs, c.ID)
			continue
		}
		if before.UnitCostCents.Equal(c.UnitCostCents) {
			continue
		}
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
				"before_unit_cost_cents": before.UnitCostCents.String(),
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
			"from":                p.From,
			"to":                  p.To,
			"markup_percent_from": p.MarkupPercentFrom.String(),
			"markup_percent":      p.MarkupPercent.String(),
			"providers_from":      p.ProvidersFrom,
			"providers":           p.Providers,
			"effective":           p.Effective,
			"price_ids":           priceIDs,
			"provider_cost_ids":   addedCostIDs,
		},
	}); err != nil {
		return fmt.Errorf("audit emission: %w", err)
	}
	return nil
}
