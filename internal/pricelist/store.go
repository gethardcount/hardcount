package pricelist

import (
	"context"
	"database/sql"

	"github.com/gethardcount/hardcount/internal/domain"
)

// Store keeps each plan's record of the price list it follows
// (plan_price_lists), on the caller's transaction. The plans and their
// prices are in the pricing domain's store.
type Store interface {
	// CreatePlanRecordTx inserts the record of a plan made from a list.
	CreatePlanRecordTx(ctx context.Context, tx *sql.Tx, rec domain.PlanPriceListRecord) error
	// UpdatePlanRecordTx replaces the plan's record, when the plan is
	// updated from the list.
	UpdatePlanRecordTx(ctx context.Context, tx *sql.Tx, rec domain.PlanPriceListRecord) error
	// GetPlanRecordTx returns the plan's record, or errs.ErrNotFound when
	// no list made the plan.
	GetPlanRecordTx(ctx context.Context, tx *sql.Tx, planID string) (domain.PlanPriceListRecord, error)
}
