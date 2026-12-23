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

// This file adds, edits and removes a plan's prices. A price is a meter, the
// labels an event needs (dimension_match) and a rate. A change applies at
// once on a plan no subscription has used, and otherwise from each
// subscriber's next period, or from now when the caller asks (fromNow).

// PriceInput is one price to add.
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

// checkMatch checks a dimension_match: at most domain.MaxDimensionKeys
// labels, each name and value a string of 1 to domain.MaxDimensionKeyLength
// characters. Values are strings only, because Go and Postgres compare
// numbers differently.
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

// checkShape checks a price's rate and returns the shape to store. prefix
// names the price in a field error. A rate of 0 is allowed: it makes the
// usage free.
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

// AddPrice adds a price to the plan. If a removed price has the same meter
// and dimension_match, that price comes back under its old ID.
func (s *Service) AddPrice(ctx context.Context, tenantID, planID string, in PriceInput, fromNow bool) (PriceWrite, error) {
	ch, err := priceAdd("", in)
	if err != nil {
		return PriceWrite{}, err
	}
	return s.store.WritePrice(ctx, tenantID, planID, ch, fromNow, s.priceEmission(ctx, planID))
}

// EditPrice changes a price's rate. Its meter and dimension_match cannot
// change: to price other events, add a price.
func (s *Service) EditPrice(ctx context.Context, tenantID, planID, priceID string, shape domain.PriceShape, fromNow bool) (PriceWrite, error) {
	checked, err := checkShape("", shape)
	if err != nil {
		return PriceWrite{}, err
	}
	return s.store.WritePrice(ctx, tenantID, planID, PriceChange{Op: PriceEdit, PriceID: priceID, Shape: checked}, fromNow, s.priceEmission(ctx, planID))
}

// RemovePrice removes a price from the plan.
func (s *Service) RemovePrice(ctx context.Context, tenantID, planID, priceID string, fromNow bool) (PriceWrite, error) {
	return s.store.WritePrice(ctx, tenantID, planID, PriceChange{Op: PriceRemove, PriceID: priceID}, fromNow, s.priceEmission(ctx, planID))
}

// LockPlanTx locks the plan on the caller's transaction, or returns
// errs.ErrNotFound.
func (s *Service) LockPlanTx(ctx context.Context, tx *sql.Tx, planID string) (domain.Plan, error) {
	return s.store.LockPlanTx(ctx, tx, planID)
}

// WritePricesLockedTx saves prices on the caller's transaction, which must
// hold the plan's lock (LockPlanTx). A price with an ID takes the new rate;
// one without is added. Each is checked and audited as in AddPrice and
// EditPrice, and on a used plan all take effect at one instant. With fromNow
// they count inside the current periods too. It returns the prices as saved,
// in the same order.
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

// ListPlanPrices returns the plan's prices as ListPrices does. An unknown
// plan is a 404, so a mistyped ID does not look like a plan without prices.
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

// ListPrices returns the plans' prices by plan ID, each in its latest
// version. A price's latest version may start only with the next period.
// Removed prices are left out.
func (s *Service) ListPrices(ctx context.Context, tenantID string, planIDs []string) (map[string][]domain.PlanPrice, error) {
	return s.store.ListPrices(ctx, tenantID, planIDs)
}

// PlanPricesFrom returns the prices in force at pin, and each from_now
// version that takes effect after pin and before until. Everything that
// prices a billing period reads prices this way.
func (s *Service) PlanPricesFrom(ctx context.Context, tenantID, planID string, pin, until time.Time) (domain.PricesFromPin, error) {
	return s.store.PlanPricesFrom(ctx, tenantID, planID, pin, until)
}

// LatestFromNow returns when the plan's latest from_now version before until
// takes effect, or the zero time.
func (s *Service) LatestFromNow(ctx context.Context, tenantID, planID string, until time.Time) (time.Time, error) {
	return s.store.LatestFromNow(ctx, tenantID, planID, until)
}

// LatestFromNowTx is LatestFromNow on the caller's transaction, after locking
// the plan FOR KEY SHARE.
func (s *Service) LatestFromNowTx(ctx context.Context, tx *sql.Tx, planID string, until time.Time) (time.Time, error) {
	return s.store.LatestFromNowTx(ctx, tx, planID, until)
}

// priceEmission returns the function that writes the audit row of a price
// change: the content before and after, and when it applies. On a never-used
// plan the change replaces the old content, so this row is the only record of
// it.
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
