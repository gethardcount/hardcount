package pricing

import (
	"encoding/json"
	"fmt"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// The request bodies keep a rate raw, so a bad one is a 422 that names the
// field, not a 400 for the whole body. checkShape checks its limits.

// shapeRequest is the rate of a price in a request.
type shapeRequest struct {
	UnitAmountCents json.RawMessage `json:"unit_amount_cents"`
}

// shape reads the rate. It is required, so a body without one is refused, not
// stored as a free price. "0" is a free price.
func (r shapeRequest) shape(prefix string) (domain.PriceShape, error) {
	unit, ok, err := domain.ParseDecimal("unit_amount_cents", r.UnitAmountCents)
	if err == nil && !ok {
		err = errs.Invalid("unit_amount_cents", `is required: the price per unit in cents, "0" for a free price`)
	}
	if err != nil {
		return domain.PriceShape{}, prefixField(prefix, err)
	}
	return domain.PriceShape{UnitAmountCents: unit}, nil
}

// priceRequest is the body of POST /v1/plans/{plan_id}/prices, and one entry
// of prices in POST /v1/plans.
type priceRequest struct {
	MeterID        string         `json:"meter_id"`
	DimensionMatch map[string]any `json:"dimension_match"`
	shapeRequest
}

func (r priceRequest) input(prefix string) (PriceInput, error) {
	match := make(map[string]string, len(r.DimensionMatch))
	for k, v := range r.DimensionMatch {
		s, ok := v.(string)
		if !ok {
			return PriceInput{}, errs.Invalid(prefix+"dimension_match", fmt.Sprintf("label %q must have a string value (got %s); write numbers and booleans as strings", k, jsonKind(v)))
		}
		match[k] = s
	}
	shape, err := r.shape(prefix)
	if err != nil {
		return PriceInput{}, err
	}
	return PriceInput{MeterID: r.MeterID, DimensionMatch: match, PriceShape: shape}, nil
}

// jsonKind names the JSON type of a decoded value.
func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "a boolean"
	case float64, json.Number:
		return "a number"
	case map[string]any:
		return "an object"
	case []any:
		return "an array"
	}
	return fmt.Sprintf("%T", v)
}

// PriceAddRequest is the body of POST /v1/plans/{plan_id}/prices: a price,
// and when it applies on a used plan (domain.RequestedFromNow).
type PriceAddRequest struct {
	priceRequest
	Effective string `json:"effective"`
}

// PriceEditRequest is the body of PATCH /v1/plans/{plan_id}/prices/{id}: the
// new rate, and when it applies on a used plan. meter_id and dimension_match
// cannot change; they are read only to refuse them by name.
type PriceEditRequest struct {
	MeterID        *string `json:"meter_id"`
	DimensionMatch any     `json:"dimension_match"`
	Effective      string  `json:"effective"`
	shapeRequest
}

func (r PriceEditRequest) shape() (domain.PriceShape, error) {
	if r.MeterID != nil {
		return domain.PriceShape{}, errs.Invalid("meter_id", "is a price's identity and cannot change; add a price on the other meter and remove this one")
	}
	if r.DimensionMatch != nil {
		return domain.PriceShape{}, errs.Invalid("dimension_match", "is a price's identity and cannot change; add a price with the other dimension_match and remove this one")
	}
	return r.shapeRequest.shape("")
}

// planRequest is the body of POST /v1/plans.
type planRequest struct {
	Code        string         `json:"code"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Currency    string         `json:"currency"`
	Prices      []priceRequest `json:"prices"`
	Status      string         `json:"status,omitempty"`
}

func (r planRequest) input() (CreatePlanInput, error) {
	prices := make([]PriceInput, 0, len(r.Prices))
	for i, p := range r.Prices {
		in, err := p.input(fmt.Sprintf("prices[%d].", i))
		if err != nil {
			return CreatePlanInput{}, err
		}
		prices = append(prices, in)
	}
	return CreatePlanInput{
		Code: r.Code, Name: r.Name, Description: r.Description, Currency: r.Currency,
		Prices: prices, Status: r.Status,
	}, nil
}
