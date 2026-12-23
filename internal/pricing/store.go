package pricing

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

type Store interface {
	// Meters
	// CreateMeter creates the meter, then runs emit, on one transaction
	// (ADR-090): the meter and its audit row are saved together or not at
	// all. A nil emit writes no audit row.
	CreateMeter(ctx context.Context, tenantID string, m domain.Meter, emit func(tx *sql.Tx, created domain.Meter) error) (domain.Meter, error)
	CreateMeterTx(ctx context.Context, tx *sql.Tx, tenantID string, m domain.Meter) (domain.Meter, error)
	GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error)
	GetMeterByEventName(ctx context.Context, tenantID, eventName string) (domain.Meter, error)
	// GetMeterByEventNameTx reads the meter on tx: the recipe install's
	// adoption read.
	GetMeterByEventNameTx(ctx context.Context, tx *sql.Tx, eventName string) (domain.Meter, error)
	// ListMetersPage returns one page of the meters and the count.
	ListMetersPage(ctx context.Context, tenantID string, limit, offset int) ([]domain.Meter, int, error)
	// UpdateMeterAudited sets the name and the unit, each unless nil, then
	// runs emit, on one transaction (ADR-090 in-tx emission): the patched row
	// and its audit row commit or roll back together. emit receives the
	// UPDATE's RETURNING row and runs only when a row was updated.
	UpdateMeterAudited(ctx context.Context, tenantID, id string, name, unit *string, emit func(tx *sql.Tx, out domain.Meter) error) (domain.Meter, error)

	// Plans
	// CreatePlanWithPrices is CreatePlanWithPricesTx on a transaction of its
	// own, which also runs emit: the plan and its audit row are saved
	// together or not at all. A nil emit writes no audit row.
	CreatePlanWithPrices(ctx context.Context, tenantID string, p domain.Plan, prices []PriceChange, emit func(tx *sql.Tx, created domain.Plan, prices []domain.PlanPrice) error) (domain.Plan, []domain.PlanPrice, error)
	// CreatePlanWithPricesTx creates the plan and its prices on the caller's
	// transaction.
	CreatePlanWithPricesTx(ctx context.Context, tx *sql.Tx, tenantID string, p domain.Plan, prices []PriceChange) (domain.Plan, []domain.PlanPrice, error)
	GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error)
	// GetPlanTx is GetPlan on the caller's transaction, which names the tenant
	// and the mode (TxTenant).
	GetPlanTx(ctx context.Context, tx *sql.Tx, id string) (domain.Plan, error)
	// PlanCodesTx returns the codes of the plans the caller's transaction sees:
	// one tenant's, in one mode (TxTenant).
	PlanCodesTx(ctx context.Context, tx *sql.Tx) ([]string, error)
	// ListPlansPage returns one page of the plans and the count.
	ListPlansPage(ctx context.Context, tenantID string, limit, offset int) ([]domain.Plan, int, error)
	// UpdatePlan locks the plan FOR UPDATE, hands guard the plan as locked,
	// writes what guard returns, then runs emit, all on one transaction. When
	// guard gives the plan the default role, the plan that had it loses it,
	// and emit gets that plan as lostDefault (else nil). A nil emit writes no
	// audit row.
	UpdatePlan(ctx context.Context, tenantID, id string, guard func(locked domain.Plan) (domain.Plan, error), emit func(tx *sql.Tx, updated domain.Plan, lostDefault *domain.Plan) error) (domain.Plan, error)
	// MakeDefaultTx gives a plan created on tx the default role, and returns
	// the plan that lost it, nil when none had it.
	MakeDefaultTx(ctx context.Context, tx *sql.Tx, planID string) (*domain.Plan, error)
	// PlanUsed reports whether the plan is used (ADR-130 §5).
	PlanUsed(ctx context.Context, tenantID, planID string) (bool, error)
	// PlanUsedTx is PlanUsed on the caller's transaction.
	PlanUsedTx(ctx context.Context, tx *sql.Tx, planID string) (bool, error)
	// PlanPriceList returns the price list the plan follows, or nil when no
	// list made it.
	PlanPriceList(ctx context.Context, tenantID, planID string) (*domain.PlanPriceList, error)
	// LockPlanTx locks the plan FOR UPDATE on the caller's transaction, as a
	// writer of its content does (ADR-130 §8), or returns errs.ErrNotFound.
	LockPlanTx(ctx context.Context, tx *sql.Tx, planID string) (domain.Plan, error)

	// Plan prices (price_store.go).
	PriceStore
}

// PriceStore holds plan prices and their versions (ADR-130 §1, §7).
type PriceStore interface {
	// WritePrice applies one change to a plan's prices: the chokepoint every
	// price writer goes through. It locks the plan, decides "used", checks
	// the change, writes the version and runs emit, all in one transaction.
	WritePrice(ctx context.Context, tenantID, planID string, ch PriceChange, fromNow bool, emit func(tx *sql.Tx, r PriceWrite) error) (PriceWrite, error)
	// WritePricesLockedTx applies several changes on the caller's
	// transaction, which holds the plan's lock (LockPlanTx), as WritePrice
	// applies one; on a used plan all take effect at one instant. fromNow
	// makes a used plan's changes count from that instant, inside the
	// running periods too (EffectiveFromNow).
	WritePricesLockedTx(ctx context.Context, tx *sql.Tx, tenantID, planID string, changes []PriceChange, fromNow bool, emit func(tx *sql.Tx, r PriceWrite) error) ([]PriceWrite, error)
	// ListPrices returns the prices of the plans that take part from now on,
	// each with its latest content, by plan id.
	ListPrices(ctx context.Context, tenantID string, planIDs []string) (map[string][]domain.PlanPrice, error)
	// PlanPricesFrom returns the plan's prices over a span from its pin to
	// until (domain.PricesFromPin): the prices in force at the pin, each
	// with its version then, in claim order, and each from_now version with
	// pin < valid_from < until.
	PlanPricesFrom(ctx context.Context, tenantID, planID string, pin, until time.Time) (domain.PricesFromPin, error)
	// LatestFromNow returns the valid_from of the plan's latest from_now
	// version before until; LatestFromNowTx reads it on the caller's
	// transaction, after it takes the plan's row FOR KEY SHARE.
	LatestFromNow(ctx context.Context, tenantID, planID string, until time.Time) (time.Time, error)
	LatestFromNowTx(ctx context.Context, tx *sql.Tx, planID string, until time.Time) (time.Time, error)
	// LatestPricesTx returns every price of the plan, removed ones
	// included, each with its latest version, on the caller's transaction.
	LatestPricesTx(ctx context.Context, tx *sql.Tx, planID string) ([]domain.PlanPriceLatest, error)
}

// PriceOp is the kind of a price change.
type PriceOp int

const (
	PriceAdd PriceOp = iota
	PriceEdit
	PriceRemove
)

// PriceChange is one change to a plan's prices. An add names the meter and
// match (the identity) and the shape; an edit names the price and the new
// shape; a removal names the price.
type PriceChange struct {
	Op      PriceOp
	PriceID string
	MeterID string
	Match   map[string]string
	Shape   domain.PriceShape
}

// Effective is when a price write applies (ADR-130 §5).
type Effective string

const (
	// EffectiveNow: the plan has never been used, so the write applies at
	// once.
	EffectiveNow Effective = "now"
	// EffectiveNextPeriod: the plan is used, so each subscriber pays the
	// new content from their next billing period.
	EffectiveNextPeriod Effective = "next_period"
	// EffectiveFromNow: the plan is used, and the caller asked for the new
	// content to count from the write's instant, inside the running periods
	// too (ADR-130 §4, amendment 2026-12-08).
	EffectiveFromNow Effective = "from_now"
)

// PriceWrite is the result of a price write.
type PriceWrite struct {
	// Price is the price with the content the write gave it; for a removal,
	// the content it had.
	Price     domain.PlanPrice
	Effective Effective
	Removed   bool
	// Before is the content the price had from now on before the write, nil
	// for a new price or a price added back.
	Before *domain.PriceShape
	// ReAdded is true when an add named a removed price's meter and match:
	// the write appended to that price, which keeps its id.
	ReAdded bool
}
