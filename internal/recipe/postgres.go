package recipe

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// PostgresStore is the Postgres implementation of Store.
type PostgresStore struct {
	db *postgres.DB
}

// NewPostgresStore returns a PostgresStore on db.
func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

const recipeInstanceColumns = `
	id, tenant_id, recipe_key, recipe_version,
	overrides, created_object_ids, created_at, COALESCE(created_by, '')
`

// GetByKey implements Store, in a tenant transaction of its own.
func (s *PostgresStore) GetByKey(ctx context.Context, tenantID, recipeKey string) (domain.RecipeInstance, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.RecipeInstance{}, err
	}
	defer postgres.Rollback(tx)
	inst, err := s.GetByKeyTx(ctx, tx, tenantID, recipeKey)
	if err != nil {
		return domain.RecipeInstance{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.RecipeInstance{}, err
	}
	return inst, nil
}

// List implements Store, in a tenant transaction of its own.
func (s *PostgresStore) List(ctx context.Context, tenantID string) ([]domain.RecipeInstance, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT `+recipeInstanceColumns+`
		FROM recipe_instances
		WHERE tenant_id = $1
		ORDER BY created_at DESC, id DESC
	`, tenantID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []domain.RecipeInstance
	for rows.Next() {
		inst, err := scanInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inst)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// GetByKeyTx implements Store on the caller's transaction.
func (s *PostgresStore) GetByKeyTx(ctx context.Context, tx *sql.Tx, tenantID, recipeKey string) (domain.RecipeInstance, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT `+recipeInstanceColumns+`
		FROM recipe_instances WHERE tenant_id = $1 AND recipe_key = $2
	`, tenantID, recipeKey)
	inst, err := scanInstance(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RecipeInstance{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.RecipeInstance{}, err
	}
	return inst, nil
}

// CreateTx implements Store on the caller's transaction.
func (s *PostgresStore) CreateTx(ctx context.Context, tx *sql.Tx, inst domain.RecipeInstance) (domain.RecipeInstance, error) {
	overridesJSON, err := json.Marshal(safeMap(inst.Overrides))
	if err != nil {
		return domain.RecipeInstance{}, err
	}
	createdJSON, err := json.Marshal(inst.CreatedObjects)
	if err != nil {
		return domain.RecipeInstance{}, err
	}

	row := tx.QueryRowContext(ctx, `
		INSERT INTO recipe_instances (
			tenant_id, recipe_key, recipe_version, overrides, created_object_ids, created_by
		) VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''))
		RETURNING `+recipeInstanceColumns+`
	`, inst.TenantID, inst.RecipeKey, inst.RecipeVersion,
		overridesJSON, createdJSON, inst.CreatedBy)

	out, err := scanInstance(row)
	if err != nil {
		// Another install of this recipe committed after this one read the
		// badge. Answer 409, like the meter and plan-code conflicts. A retry
		// returns that install.
		if postgres.IsUniqueViolation(err) {
			return domain.RecipeInstance{}, errs.AlreadyExists("recipe_key", fmt.Sprintf("recipe %q is already installed", inst.RecipeKey))
		}
		return domain.RecipeInstance{}, err
	}
	return out, nil
}

// CreatePlanRecordTx implements Store on the caller's transaction. The
// written rates are stored as decimal strings, so they read back exactly.
func (s *PostgresStore) CreatePlanRecordTx(ctx context.Context, tx *sql.Tx, rec domain.RecipePlanRecord) error {
	written, err := json.Marshal(rec.WrittenRates)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO recipe_plans (plan_id, tenant_id, recipe_key, recipe_version, markup_percent, providers, written_rates)
		VALUES ($1, $2, $3, $4, $5, $6::text[], $7)
	`, rec.PlanID, rec.TenantID, rec.RecipeKey, rec.RecipeVersion, rec.MarkupPercent, rec.Providers, written)
	return err
}

// UpdatePlanRecordTx implements Store on the caller's transaction.
func (s *PostgresStore) UpdatePlanRecordTx(ctx context.Context, tx *sql.Tx, rec domain.RecipePlanRecord) error {
	written, err := json.Marshal(rec.WrittenRates)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE recipe_plans
		SET recipe_key = $2, recipe_version = $3, markup_percent = $4, providers = $5::text[], written_rates = $6, updated_at = now()
		WHERE plan_id = $1
	`, rec.PlanID, rec.RecipeKey, rec.RecipeVersion, rec.MarkupPercent, rec.Providers, written)
	if err != nil {
		return fmt.Errorf("update the record of plan %s: %w", rec.PlanID, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("update the record of plan %s: %d rows, %v", rec.PlanID, n, err)
	}
	return nil
}

// GetPlanRecordTx implements Store on the caller's transaction.
func (s *PostgresStore) GetPlanRecordTx(ctx context.Context, tx *sql.Tx, planID string) (domain.RecipePlanRecord, error) {
	var (
		rec                domain.RecipePlanRecord
		providers, written []byte
	)
	err := tx.QueryRowContext(ctx, `
		SELECT plan_id, tenant_id, recipe_key, recipe_version, markup_percent, to_json(providers), written_rates
		FROM recipe_plans WHERE plan_id = $1
	`, planID).Scan(&rec.PlanID, &rec.TenantID, &rec.RecipeKey, &rec.RecipeVersion, &rec.MarkupPercent, &providers, &written)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RecipePlanRecord{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.RecipePlanRecord{}, err
	}
	if err := json.Unmarshal(providers, &rec.Providers); err != nil {
		return domain.RecipePlanRecord{}, fmt.Errorf("record of plan %s: providers: %w", planID, err)
	}
	if err := json.Unmarshal(written, &rec.WrittenRates); err != nil {
		return domain.RecipePlanRecord{}, fmt.Errorf("record of plan %s: written rates: %w", planID, err)
	}
	return rec, nil
}

// rowScanner is the Scan method that a QueryRowContext row and Rows share,
// so the per-column scan code lives only in scanInstance.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanInstance(s rowScanner) (domain.RecipeInstance, error) {
	var inst domain.RecipeInstance
	var overridesJSON, createdJSON []byte
	if err := s.Scan(
		&inst.ID, &inst.TenantID, &inst.RecipeKey, &inst.RecipeVersion,
		&overridesJSON, &createdJSON, &inst.CreatedAt, &inst.CreatedBy,
	); err != nil {
		return domain.RecipeInstance{}, err
	}
	if len(overridesJSON) > 0 {
		if err := json.Unmarshal(overridesJSON, &inst.Overrides); err != nil {
			return domain.RecipeInstance{}, err
		}
	}
	if len(createdJSON) > 0 {
		if err := json.Unmarshal(createdJSON, &inst.CreatedObjects); err != nil {
			return domain.RecipeInstance{}, err
		}
	}
	if inst.Overrides == nil {
		inst.Overrides = map[string]any{}
	}
	return inst, nil
}

func safeMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
