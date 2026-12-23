package pricing

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

type Store interface {
	// CreateMeter creates the meter and runs emit in one transaction, so the
	// meter and its audit row are saved together or not at all. A nil emit
	// writes no audit row.
	CreateMeter(ctx context.Context, tenantID string, m domain.Meter, emit func(tx *sql.Tx, created domain.Meter) error) (domain.Meter, error)
	CreateMeterTx(ctx context.Context, tx *sql.Tx, tenantID string, m domain.Meter) (domain.Meter, error)
	GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error)
	GetMeterByEventName(ctx context.Context, tenantID, eventName string) (domain.Meter, error)
	// GetMeterByEventNameTx reads the meter on tx, for a plan made from a
	// price list.
	GetMeterByEventNameTx(ctx context.Context, tx *sql.Tx, eventName string) (domain.Meter, error)
	// ListMetersPage returns one page of the meters and the count.
	ListMetersPage(ctx context.Context, tenantID string, limit, offset int) ([]domain.Meter, int, error)
	// UpdateMeterAudited sets the name and the unit, each unless nil, and
	// runs emit with the updated meter in the same transaction. It returns
	// errs.ErrNotFound, without running emit, when there is no such meter.
	UpdateMeterAudited(ctx context.Context, tenantID, id string, name, unit *string, emit func(tx *sql.Tx, out domain.Meter) error) (domain.Meter, error)

	// CreatePlanWithPrices creates the plan and its prices, and runs emit, in
	// one transaction. A nil emit writes no audit row.
	CreatePlanWithPrices(ctx context.Context, tenantID string, p domain.Plan, prices []PriceChange, emit func(tx *sql.Tx, created domain.Plan, prices []domain.PlanPrice) error) (domain.Plan, []domain.PlanPrice, error)
	// CreatePlanWithPricesTx creates the plan and its prices on the caller's
	// transaction.
	CreatePlanWithPricesTx(ctx context.Context, tx *sql.Tx, tenantID string, p domain.Plan, prices []PriceChange) (domain.Plan, []domain.PlanPrice, error)
	GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error)
	// GetPlanTx is GetPlan on the caller's transaction.
	GetPlanTx(ctx context.Context, tx *sql.Tx, id string) (domain.Plan, error)
	// ListPlansPage returns one page of the plans and the count.
	ListPlansPage(ctx context.Context, tenantID string, limit, offset int) ([]domain.Plan, int, error)
	// UpdatePlan locks the plan, passes it to guard, saves what guard returns
	// and runs emit, all in one transaction. If guard makes the plan the
	// default for new customers, the plan that was the default stops being
	// it, and emit gets that plan as lostDefault (nil otherwise). A nil emit
	// writes no audit row.
	UpdatePlan(ctx context.Context, tenantID, id string, guard func(locked domain.Plan) (domain.Plan, error), emit func(tx *sql.Tx, updated domain.Plan, lostDefault *domain.Plan) error) (domain.Plan, error)
	// MakeDefaultTx makes a plan created on tx the default for new customers.
	// It returns the plan that was the default, or nil.
	MakeDefaultTx(ctx context.Context, tx *sql.Tx, planID string) (*domain.Plan, error)
	// PlanUsed reports whether the plan is used: a subscription is or was on
	// it.
	PlanUsed(ctx context.Context, tenantID, planID string) (bool, error)
	// PlanUsedTx is PlanUsed on the caller's transaction.
	PlanUsedTx(ctx context.Context, tx *sql.Tx, planID string) (bool, error)
	// PlanPriceList returns the price list the plan follows, or nil when no
	// list made it.
	PlanPriceList(ctx context.Context, tenantID, planID string) (*domain.PlanPriceList, error)
	// LockPlanTx locks the plan FOR UPDATE on the caller's transaction, or
	// returns errs.ErrNotFound. Everything that changes a plan or its prices
	// takes this lock first.
	LockPlanTx(ctx context.Context, tx *sql.Tx, planID string) (domain.Plan, error)

	// Plan prices (price_store.go).
	PriceStore
}

// PriceStore holds plan prices and their versions (ADR-130 §1, §7).
type PriceStore interface {
	// WritePrice applies one change to a plan's prices, in one transaction:
	// it locks the plan, finds whether it is used, checks the change, writes
	// the version and runs emit.
	WritePrice(ctx context.Context, tenantID, planID string, ch PriceChange, fromNow bool, emit func(tx *sql.Tx, r PriceWrite) error) (PriceWrite, error)
	// WritePricesLockedTx applies several changes on the caller's
	// transaction, which must hold the plan's lock (LockPlanTx). On a used
	// plan they all take effect at one instant. With fromNow they count from
	// that instant, inside the current periods too (EffectiveFromNow).
	WritePricesLockedTx(ctx context.Context, tx *sql.Tx, tenantID, planID string, changes []PriceChange, fromNow bool, emit func(tx *sql.Tx, r PriceWrite) error) ([]PriceWrite, error)
	// ListPrices returns the plans' prices by plan ID, each in its latest
	// version. A price's latest version may start only with the next period.
	// Removed prices are left out.
	ListPrices(ctx context.Context, tenantID string, planIDs []string) (map[string][]domain.PlanPrice, error)
	// PlanPricesFrom returns the prices in force at pin, and each from_now
	// version that takes effect after pin and before until.
	PlanPricesFrom(ctx context.Context, tenantID, planID string, pin, until time.Time) (domain.PricesFromPin, error)
	// LatestFromNow returns when the plan's latest from_now version before
	// until takes effect, or the zero time. LatestFromNowTx does so on the
	// caller's transaction, after locking the plan FOR KEY SHARE.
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
	// content to count from now, inside the current periods too.
	EffectiveFromNow Effective = "from_now"
)

// PriceWrite is the result of a price write.
type PriceWrite struct {
	// Price is the price with the content the write gave it; for a removal,
	// the content it had.
	Price     domain.PlanPrice
	Effective Effective
	Removed   bool
	// Before is the content the price had before the write, or nil for a new
	// price or one added back.
	Before *domain.PriceShape
	// ReAdded is true when an add named a removed price's meter and match:
	// the write appended to that price, which keeps its id.
	ReAdded bool
}
