package pricing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

type PostgresStore struct {
	db *postgres.DB
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

const meterColumns = `id, tenant_id, event_name, name, unit, created_at, updated_at`

func scanMeter(row rowScanner) (domain.Meter, error) {
	var m domain.Meter
	err := row.Scan(&m.ID, &m.TenantID, &m.EventName, &m.Name, &m.Unit, &m.CreatedAt, &m.UpdatedAt)
	if err == sql.ErrNoRows {
		return domain.Meter{}, errs.ErrNotFound
	}
	return m, err
}

// CreateMeter creates the meter and runs emit in one transaction (Store).
func (s *PostgresStore) CreateMeter(ctx context.Context, tenantID string, m domain.Meter, emit func(tx *sql.Tx, created domain.Meter) error) (domain.Meter, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Meter{}, err
	}
	defer postgres.Rollback(tx)

	created, err := s.CreateMeterTx(ctx, tx, tenantID, m)
	if err != nil {
		return domain.Meter{}, err
	}
	if emit != nil {
		if err := emit(tx, created); err != nil {
			return domain.Meter{}, fmt.Errorf("audit emission: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return domain.Meter{}, err
	}
	return created, nil
}

// CreateMeterTx creates a meter on the caller's transaction.
func (s *PostgresStore) CreateMeterTx(ctx context.Context, tx *sql.Tx, tenantID string, m domain.Meter) (domain.Meter, error) {
	id := postgres.NewID("hc_mtr")
	now := time.Now().UTC()
	created, err := scanMeter(tx.QueryRowContext(ctx, `
		INSERT INTO meters (id, tenant_id, event_name, name, unit, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$6)
		RETURNING `+meterColumns,
		id, tenantID, m.EventName, m.Name, m.Unit, now))
	if err != nil {
		if postgres.IsUniqueViolation(err) {
			return domain.Meter{}, errs.AlreadyExists("event_name", fmt.Sprintf("a meter with event_name %q already exists", m.EventName))
		}
		return domain.Meter{}, err
	}
	return created, nil
}

func (s *PostgresStore) GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Meter{}, err
	}
	defer postgres.Rollback(tx)
	return s.GetMeterTx(ctx, tx, id)
}

// GetMeterTx reads one meter on the caller's transaction.
func (s *PostgresStore) GetMeterTx(ctx context.Context, tx *sql.Tx, id string) (domain.Meter, error) {
	return scanMeter(tx.QueryRowContext(ctx, `SELECT `+meterColumns+` FROM meters WHERE id = $1`, id))
}

func (s *PostgresStore) GetMeterByEventName(ctx context.Context, tenantID, eventName string) (domain.Meter, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Meter{}, err
	}
	defer postgres.Rollback(tx)
	return scanMeter(tx.QueryRowContext(ctx, `SELECT `+meterColumns+` FROM meters WHERE event_name = $1`, eventName))
}

// GetMeterByEventNameTx reads the meter on tx.
func (s *PostgresStore) GetMeterByEventNameTx(ctx context.Context, tx *sql.Tx, eventName string) (domain.Meter, error) {
	return scanMeter(tx.QueryRowContext(ctx, `SELECT `+meterColumns+` FROM meters WHERE event_name = $1`, eventName))
}

// ListMetersPage returns one page of the tenant's meters, newest first, and
// how many meters the tenant has.
func (s *PostgresStore) ListMetersPage(ctx context.Context, tenantID string, limit, offset int) ([]domain.Meter, int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM meters`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+meterColumns+` FROM meters ORDER BY created_at DESC, id DESC LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var meters []domain.Meter
	for rows.Next() {
		m, err := scanMeter(rows)
		if err != nil {
			return nil, 0, err
		}
		meters = append(meters, m)
	}
	return meters, total, rows.Err()
}

// UpdateMeterAudited changes the meter and runs emit in one transaction
// (Store).
func (s *PostgresStore) UpdateMeterAudited(ctx context.Context, tenantID, id string, name, unit *string, emit func(tx *sql.Tx, out domain.Meter) error) (domain.Meter, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Meter{}, err
	}
	defer postgres.Rollback(tx)
	out, err := scanMeter(tx.QueryRowContext(ctx, `
		UPDATE meters SET name = COALESCE($1, name), unit = COALESCE($2, unit), updated_at = $3
		WHERE id = $4
		RETURNING `+meterColumns,
		name, unit, time.Now().UTC(), id))
	if err != nil {
		return domain.Meter{}, err
	}
	if emit != nil {
		if err := emit(tx, out); err != nil {
			return domain.Meter{}, fmt.Errorf("audit emission: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return domain.Meter{}, err
	}
	return out, nil
}

const planColumns = `id, tenant_id, code, name, COALESCE(description,''), currency,
	status, default_for_new_customers, created_at, updated_at`

func scanPlan(row rowScanner) (domain.Plan, error) {
	var p domain.Plan
	err := row.Scan(&p.ID, &p.TenantID, &p.Code, &p.Name, &p.Description, &p.Currency,
		&p.Status, &p.DefaultForNewCustomers, &p.CreatedAt, &p.UpdatedAt)
	if err == sql.ErrNoRows {
		return domain.Plan{}, errs.ErrNotFound
	}
	return p, err
}

// CreatePlan creates a plan with no prices.
func (s *PostgresStore) CreatePlan(ctx context.Context, tenantID string, p domain.Plan) (domain.Plan, error) {
	created, _, err := s.CreatePlanWithPrices(ctx, tenantID, p, nil, nil)
	return created, err
}

// CreatePlanWithPrices creates the plan and its prices, and runs emit, in one
// transaction (Store).
func (s *PostgresStore) CreatePlanWithPrices(ctx context.Context, tenantID string, p domain.Plan, prices []PriceChange, emit func(tx *sql.Tx, created domain.Plan, prices []domain.PlanPrice) error) (domain.Plan, []domain.PlanPrice, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	defer postgres.Rollback(tx)

	created, out, err := s.CreatePlanWithPricesTx(ctx, tx, tenantID, p, prices)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	if emit != nil {
		if err := emit(tx, created, out); err != nil {
			return domain.Plan{}, nil, fmt.Errorf("audit emission: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return domain.Plan{}, nil, err
	}
	return created, out, nil
}

// CreatePlanWithPricesTx creates the plan and its prices on the caller's
// transaction.
func (s *PostgresStore) CreatePlanWithPricesTx(ctx context.Context, tx *sql.Tx, tenantID string, p domain.Plan, prices []PriceChange) (domain.Plan, []domain.PlanPrice, error) {
	created, err := s.createPlanTx(ctx, tx, tenantID, p)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	out, err := s.newPlanPricesTx(ctx, tx, created, prices)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	return created, out, nil
}

func (s *PostgresStore) createPlanTx(ctx context.Context, tx *sql.Tx, tenantID string, p domain.Plan) (domain.Plan, error) {
	id := postgres.NewID("hc_pln")
	now := time.Now().UTC()
	created, err := scanPlan(tx.QueryRowContext(ctx, `
		INSERT INTO plans (id, tenant_id, code, name, description, currency,
			status, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$8)
		RETURNING `+planColumns,
		id, tenantID, p.Code, p.Name, postgres.NullableString(p.Description),
		p.Currency, p.Status, now))
	if err != nil {
		if postgres.IsUniqueViolation(err) {
			return domain.Plan{}, errs.AlreadyExists("code", fmt.Sprintf("plan code %q already exists", p.Code))
		}
		return domain.Plan{}, err
	}
	return created, nil
}

func (s *PostgresStore) GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Plan{}, err
	}
	defer postgres.Rollback(tx)
	return s.GetPlanTx(ctx, tx, id)
}

// GetPlanTx is GetPlan on the caller's transaction, whose row-level security
// limits it to one tenant and mode.
func (s *PostgresStore) GetPlanTx(ctx context.Context, tx *sql.Tx, id string) (domain.Plan, error) {
	return scanPlan(tx.QueryRowContext(ctx, `SELECT `+planColumns+` FROM plans WHERE id = $1`, id))
}

// ListPlansPage returns one page of the tenant's plans, newest first, and how
// many plans the tenant has.
func (s *PostgresStore) ListPlansPage(ctx context.Context, tenantID string, limit, offset int) ([]domain.Plan, int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	total := 0
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM plans`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+planColumns+` FROM plans
		ORDER BY created_at DESC, id DESC LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var plans []domain.Plan
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, 0, err
		}
		plans = append(plans, p)
	}
	return plans, total, rows.Err()
}

// UpdatePlan locks the plan and saves what guard returns for it (Store).
// Without the lock, two updates at once could each read the old plan, and the
// later one would undo the other's change.
func (s *PostgresStore) UpdatePlan(ctx context.Context, tenantID, id string, guard func(locked domain.Plan) (domain.Plan, error), emit func(tx *sql.Tx, updated domain.Plan, lostDefault *domain.Plan) error) (domain.Plan, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Plan{}, err
	}
	defer postgres.Rollback(tx)

	locked, err := lockPlanTx(ctx, tx, id)
	if err != nil {
		return domain.Plan{}, err
	}
	p, err := guard(locked)
	if err != nil {
		return domain.Plan{}, err
	}
	var lostDefault *domain.Plan
	if p.DefaultForNewCustomers && !locked.DefaultForNewCustomers {
		if lostDefault, err = clearDefaultTx(ctx, tx); err != nil {
			return domain.Plan{}, err
		}
	}
	out, err := scanPlan(tx.QueryRowContext(ctx, `
		UPDATE plans SET name = $1, description = $2, status = $3,
			default_for_new_customers = $4, updated_at = $5
		WHERE id = $6
		RETURNING `+planColumns,
		p.Name, postgres.NullableString(p.Description), p.Status,
		p.DefaultForNewCustomers, time.Now().UTC(), p.ID))
	if err != nil {
		return domain.Plan{}, defaultRaceAsConflict(err)
	}
	if emit != nil {
		if err := emit(tx, out, lostDefault); err != nil {
			return domain.Plan{}, fmt.Errorf("audit emission: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return domain.Plan{}, err
	}
	return out, nil
}

// MakeDefaultTx makes the plan, created on tx, the default for new customers.
// It returns the plan that was the default, or nil.
func (s *PostgresStore) MakeDefaultTx(ctx context.Context, tx *sql.Tx, planID string) (*domain.Plan, error) {
	lost, err := clearDefaultTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plans SET default_for_new_customers = true WHERE id = $1`, planID); err != nil {
		return nil, defaultRaceAsConflict(err)
	}
	return lost, nil
}

// clearDefaultTx makes the default plan of the transaction's tenant and mode
// no longer the default, and returns it, or nil when there is none.
func clearDefaultTx(ctx context.Context, tx *sql.Tx) (*domain.Plan, error) {
	lost, err := scanPlan(tx.QueryRowContext(ctx, `
		UPDATE plans SET default_for_new_customers = false, updated_at = $1
		WHERE default_for_new_customers
		RETURNING `+planColumns, time.Now().UTC()))
	if errors.Is(err, errs.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("clear the default plan: %w", err)
	}
	return &lost, nil
}

// defaultRaceAsConflict turns a unique violation on the default plan into 409
// concurrent_change. It happens when two requests each make a plan the
// default at once: neither sees the other's plan, so the index refuses the
// second. Sent again, the request works.
func defaultRaceAsConflict(err error) error {
	if postgres.UniqueViolationConstraint(err) == "idx_plans_one_default_per_mode" {
		return errs.InvalidState("another plan became the default for new customers at the same time; send the request again").WithCode("concurrent_change")
	}
	return err
}

// PlanUsed reports whether the plan is used (planUsedSQL).
func (s *PostgresStore) PlanUsed(ctx context.Context, tenantID, planID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	return planUsedTx(ctx, tx, planID)
}

// PlanPriceList returns the price list the plan follows, or nil when no list
// made it. The pricelist package writes that table; it is read here because
// pricing answers the plan and may not import pricelist (internal/arch).
func (s *PostgresStore) PlanPriceList(ctx context.Context, tenantID, planID string) (*domain.PlanPriceList, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	var (
		l         domain.PlanPriceList
		providers []byte
	)
	err = tx.QueryRowContext(ctx, `
		SELECT list_key, list_version, markup_percent, to_json(providers)
		FROM plan_price_lists WHERE plan_id = $1
	`, planID).Scan(&l.Key, &l.Version, &l.MarkupPercent, &providers)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the price list of plan %s: %w", planID, err)
	}
	if err := json.Unmarshal(providers, &l.Providers); err != nil {
		return nil, fmt.Errorf("price list of plan %s: providers: %w", planID, err)
	}
	return &l, nil
}

// PlanUsedTx is PlanUsed on the caller's transaction.
func (s *PostgresStore) PlanUsedTx(ctx context.Context, tx *sql.Tx, planID string) (bool, error) {
	return planUsedTx(ctx, tx, planID)
}

// LockPlanTx is lockPlanTx for other packages.
func (s *PostgresStore) LockPlanTx(ctx context.Context, tx *sql.Tx, planID string) (domain.Plan, error) {
	return lockPlanTx(ctx, tx, planID)
}

// lockPlanTx reads the plan and locks its row FOR UPDATE. Every change to a
// plan's own fields or its prices takes this lock first. Only clearDefaultTx
// does not: it updates the old default plan directly.
func lockPlanTx(ctx context.Context, tx *sql.Tx, planID string) (domain.Plan, error) {
	p, err := scanPlan(tx.QueryRowContext(ctx, `SELECT `+planColumns+` FROM plans WHERE id = $1 FOR UPDATE`, planID))
	if err != nil && err != errs.ErrNotFound {
		return domain.Plan{}, fmt.Errorf("lock plan %s: %w", planID, err)
	}
	return p, err
}

// planUsedSQL says whether a plan is used: a subscription, canceled ones
// included, or a billing interval names it. Billing intervals are checked
// too, because before v0.13.0 a subscription could change plan, and only the
// interval still names the old one.
//
// A price write must run it after lockPlanTx. Adding such a row locks the
// plan FOR KEY SHARE through its foreign key, so a row added earlier has
// committed and is seen, and a later one waits.
const planUsedSQL = `
	SELECT EXISTS (SELECT 1 FROM subscriptions WHERE plan_id = $1)
	    OR EXISTS (SELECT 1 FROM billing_intervals WHERE plan_id = $1)`

func planUsedTx(ctx context.Context, tx *sql.Tx, planID string) (bool, error) {
	var used bool
	if err := tx.QueryRowContext(ctx, planUsedSQL, planID).Scan(&used); err != nil {
		return false, fmt.Errorf("read whether plan %s was used: %w", planID, err)
	}
	return used, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}
