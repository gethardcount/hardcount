package pricing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// Plan prices. A price is a row on a plan: a meter, the events it
// takes (dimension_match) and its rate. Every write goes through the store's
// one chokepoint (PostgresStore.WritePrice), which decides whether it applies
// at once (a plan no subscription has used) or from each subscriber's next
// period.

// PriceInput is one price to add: its identity (meter and dimension_match)
// and its shape.
type PriceInput struct {
	MeterID        string            `json:"meter_id"`
	DimensionMatch map[string]string `json:"dimension_match"`
	domain.PriceShape
}

// priceAdds checks each input and returns the adds.
func priceAdds(in []PriceInput) ([]PriceChange, error) {
	out := make([]PriceChange, 0, len(in))
	for i, p := range in {
		ch, err := priceAdd(fmt.Sprintf("prices[%d].", i), p)
		if err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, nil
}

// priceAdd checks one price to add. prefix names it in a field error.
func priceAdd(prefix string, p PriceInput) (PriceChange, error) {
	meterID := strings.TrimSpace(p.MeterID)
	if meterID == "" {
		return PriceChange{}, errs.Required(prefix + "meter_id")
	}
	match, err := checkMatch(prefix+"dimension_match", p.DimensionMatch)
	if err != nil {
		return PriceChange{}, err
	}
	shape, err := checkShape(prefix, p.PriceShape)
	if err != nil {
		return PriceChange{}, err
	}
	return PriceChange{Op: PriceAdd, MeterID: meterID, Match: match, Shape: shape}, nil
}

// checkMatch checks a dimension_match: at most 16 labels,
// each key and value a string of 1 to 100 characters. Values are strings
// only: a number would compare one way in Go and another in Postgres.
func checkMatch(field string, m map[string]string) (map[string]string, error) {
	if len(m) > domain.MaxDimensionKeys {
		return nil, errs.Invalid(field, fmt.Sprintf("at most %d labels (got %d)", domain.MaxDimensionKeys, len(m)))
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		switch {
		case strings.TrimSpace(k) == "":
			return nil, errs.Invalid(field, "a label name is empty")
		case utf8.RuneCountInString(k) > domain.MaxDimensionKeyLength:
			return nil, errs.Invalid(field, fmt.Sprintf("label %q is longer than %d characters", errs.Clip(k, 20)+"…", domain.MaxDimensionKeyLength))
		case v == "":
			return nil, errs.Invalid(field, fmt.Sprintf("label %q has an empty value", k))
		case utf8.RuneCountInString(v) > domain.MaxDimensionKeyLength:
			return nil, errs.Invalid(field, fmt.Sprintf("the value of label %q is longer than %d characters", k, domain.MaxDimensionKeyLength))
		}
		out[k] = v
	}
	return out, nil
}

// checkShape checks a price's rate against domain.CheckRate, before anything
// prices it, and returns the shape to store. prefix names the price in a
// field error. Zero is a legal rate: "this dimension is free".
func checkShape(prefix string, s domain.PriceShape) (domain.PriceShape, error) {
	unit, err := domain.CheckRate("unit_amount_cents", s.UnitAmountCents)
	if err != nil {
		return domain.PriceShape{}, prefixField(prefix, err)
	}
	return domain.PriceShape{UnitAmountCents: unit}, nil
}

func prefixField(prefix string, err error) error {
	var de *errs.DomainError
	if prefix != "" && errors.As(err, &de) && de.Field != "" {
		de.Field = prefix + de.Field
	}
	return err
}

// AddPrice adds a price to the plan. On a plan no subscription has used it
// applies at once. On a used plan it applies from each subscriber's next
// period, or with fromNow from now, inside the running periods. A
// price that names a removed price's meter and dimension_match adds that
// price back under its id.
func (s *Service) AddPrice(ctx context.Context, tenantID, planID string, in PriceInput, fromNow bool) (PriceWrite, error) {
	ch, err := priceAdd("", in)
	if err != nil {
		return PriceWrite{}, err
	}
	return s.store.WritePrice(ctx, tenantID, planID, ch, fromNow, s.priceEmission(ctx, planID))
}

// EditPrice changes a price's content, with the same timing as AddPrice: at
// once on a never-used plan, else from each subscriber's next period, or
// with fromNow from now. Its meter and dimension_match are its identity: to
// price other events, add a price.
func (s *Service) EditPrice(ctx context.Context, tenantID, planID, priceID string, shape domain.PriceShape, fromNow bool) (PriceWrite, error) {
	checked, err := checkShape("", shape)
	if err != nil {
		return PriceWrite{}, err
	}
	return s.store.WritePrice(ctx, tenantID, planID, PriceChange{Op: PriceEdit, PriceID: priceID, Shape: checked}, fromNow, s.priceEmission(ctx, planID))
}

// RemovePrice removes a price from the plan: on a used plan from each
// subscriber's next period, or from now with fromNow.
func (s *Service) RemovePrice(ctx context.Context, tenantID, planID, priceID string, fromNow bool) (PriceWrite, error) {
	return s.store.WritePrice(ctx, tenantID, planID, PriceChange{Op: PriceRemove, PriceID: priceID}, fromNow, s.priceEmission(ctx, planID))
}

// LockPlanTx locks the plan on the caller's transaction (TxTenant), as a
// writer of its prices does, or returns errs.ErrNotFound.
func (s *Service) LockPlanTx(ctx context.Context, tx *sql.Tx, planID string) (domain.Plan, error) {
	return s.store.LockPlanTx(ctx, tx, planID)
}

// WritePricesLockedTx writes prices to the plan on the caller's
// transaction, which holds the plan's lock (LockPlanTx). A price with an id
// takes its new rate; one without is added on its meter and
// dimension_match. Each write is checked and audited as a hand write is,
// and on a used plan all take effect at one instant, from now with fromNow.
// It returns the prices as written, an added one with its id.
func (s *Service) WritePricesLockedTx(ctx context.Context, tx *sql.Tx, tenantID, planID string, prices []domain.PlanPrice, fromNow bool) ([]domain.PlanPrice, error) {
	changes := make([]PriceChange, 0, len(prices))
	for i, p := range prices {
		shape, err := checkShape(fmt.Sprintf("prices[%d].", i), p.PriceShape)
		if err != nil {
			return nil, err
		}
		ch := PriceChange{Op: PriceEdit, PriceID: p.ID, Shape: shape}
		if p.ID == "" {
			ch = PriceChange{Op: PriceAdd, MeterID: p.MeterID, Match: p.DimensionMatch, Shape: shape}
		}
		changes = append(changes, ch)
	}
	writes, err := s.store.WritePricesLockedTx(ctx, tx, tenantID, planID, changes, fromNow, s.priceEmission(ctx, planID))
	if err != nil {
		return nil, err
	}
	out := make([]domain.PlanPrice, len(writes))
	for i, w := range writes {
		out[i] = w.Price
	}
	return out, nil
}

// ListPlanPrices returns the plan's prices from now on. 404 for an unknown
// plan, so a typo'd id does not read as a plan with no prices.
func (s *Service) ListPlanPrices(ctx context.Context, tenantID, planID string) ([]domain.PlanPrice, error) {
	if _, err := s.store.GetPlan(ctx, tenantID, planID); err != nil {
		return nil, notFoundAs(err, "plan")
	}
	byPlan, err := s.store.ListPrices(ctx, tenantID, []string{planID})
	if err != nil {
		return nil, err
	}
	return byPlan[planID], nil
}

// ListPrices returns the prices of the plans from now on, by plan id.
func (s *Service) ListPrices(ctx context.Context, tenantID string, planIDs []string) (map[string][]domain.PlanPrice, error) {
	return s.store.ListPrices(ctx, tenantID, planIDs)
}

// PlanPricesFrom returns the plan's prices over a span from its pin to
// until: the prices in force at the pin and the from_now versions after it.
// It is the one price read every reader of a billing period shares.
func (s *Service) PlanPricesFrom(ctx context.Context, tenantID, planID string, pin, until time.Time) (domain.PricesFromPin, error) {
	return s.store.PlanPricesFrom(ctx, tenantID, planID, pin, until)
}

// LatestFromNow returns the valid_from of the plan's latest from_now
// version, or the zero time.
func (s *Service) LatestFromNow(ctx context.Context, tenantID, planID string, until time.Time) (time.Time, error) {
	return s.store.LatestFromNow(ctx, tenantID, planID, until)
}

// LatestFromNowTx is LatestFromNow on tx, after taking the plan's row FOR
// KEY SHARE.
func (s *Service) LatestFromNowTx(ctx context.Context, tx *sql.Tx, planID string, until time.Time) (time.Time, error) {
	return s.store.LatestFromNowTx(ctx, tx, planID, until)
}

// priceEmission builds the in-tx audit row of a price write: the
// content before and after, and when it applies. A never-used plan's write
// replaces the earlier content, so the audit row is the only record of it.
func (s *Service) priceEmission(ctx context.Context, planID string) func(tx *sql.Tx, r PriceWrite) error {
	if s.auditLogger == nil {
		return nil
	}
	return func(tx *sql.Tx, r PriceWrite) error {
		action := domain.AuditActionUpdate
		switch {
		case r.Removed:
			action = domain.AuditActionDelete
		case r.Before == nil:
			action = domain.AuditActionCreate
		}
		meta := map[string]any{
			"plan_id":         planID,
			"meter_id":        r.Price.MeterID,
			"dimension_match": r.Price.DimensionMatch,
			"effective":       string(r.Effective),
		}
		if r.Before != nil {
			meta["before"] = r.Before
		}
		if !r.Removed {
			meta["after"] = r.Price.PriceShape
		}
		if r.ReAdded {
			meta["added_back"] = true
		}
		return s.auditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:       action,
			ResourceType: "plan_price",
			ResourceID:   r.Price.ID,
			Metadata:     meta,
		})
	}
}
