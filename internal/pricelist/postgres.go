package pricelist

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// PostgresStore is the Postgres implementation of Store.
type PostgresStore struct{}

// NewPostgresStore returns a PostgresStore. It holds no connection: every
// method runs on its caller's transaction.
func NewPostgresStore() *PostgresStore {
	return &PostgresStore{}
}

// CreatePlanRecordTx implements Store on the caller's transaction. The
// written rates are stored as decimal strings, so they read back exactly.
func (s *PostgresStore) CreatePlanRecordTx(ctx context.Context, tx *sql.Tx, rec domain.PlanPriceListRecord) error {
	written, err := json.Marshal(rec.WrittenRates)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO plan_price_lists (plan_id, tenant_id, list_key, list_version, markup_percent, providers, written_rates)
		VALUES ($1, $2, $3, $4, $5, $6::text[], $7)
	`, rec.PlanID, rec.TenantID, rec.ListKey, rec.ListVersion, rec.MarkupPercent, rec.Providers, written)
	return err
}

// UpdatePlanRecordTx implements Store on the caller's transaction.
func (s *PostgresStore) UpdatePlanRecordTx(ctx context.Context, tx *sql.Tx, rec domain.PlanPriceListRecord) error {
	written, err := json.Marshal(rec.WrittenRates)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE plan_price_lists
		SET list_key = $2, list_version = $3, markup_percent = $4, providers = $5::text[], written_rates = $6, updated_at = now()
		WHERE plan_id = $1
	`, rec.PlanID, rec.ListKey, rec.ListVersion, rec.MarkupPercent, rec.Providers, written)
	if err != nil {
		return fmt.Errorf("update the record of plan %s: %w", rec.PlanID, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("update the record of plan %s: %d rows, %v", rec.PlanID, n, err)
	}
	return nil
}

// GetPlanRecordTx implements Store on the caller's transaction.
func (s *PostgresStore) GetPlanRecordTx(ctx context.Context, tx *sql.Tx, planID string) (domain.PlanPriceListRecord, error) {
	var (
		rec                domain.PlanPriceListRecord
		providers, written []byte
	)
	err := tx.QueryRowContext(ctx, `
		SELECT plan_id, tenant_id, list_key, list_version, markup_percent, to_json(providers), written_rates
		FROM plan_price_lists WHERE plan_id = $1
	`, planID).Scan(&rec.PlanID, &rec.TenantID, &rec.ListKey, &rec.ListVersion, &rec.MarkupPercent, &providers, &written)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.PlanPriceListRecord{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.PlanPriceListRecord{}, err
	}
	if err := json.Unmarshal(providers, &rec.Providers); err != nil {
		return domain.PlanPriceListRecord{}, fmt.Errorf("record of plan %s: providers: %w", planID, err)
	}
	if err := json.Unmarshal(written, &rec.WrittenRates); err != nil {
		return domain.PlanPriceListRecord{}, fmt.Errorf("record of plan %s: written rates: %w", planID, err)
	}
	return rec, nil
}
