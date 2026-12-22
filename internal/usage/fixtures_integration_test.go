package usage_test

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// insertTestCustomer and insertTestMeter add the customer and the meter that
// this package's integration tests send usage for.
func insertTestCustomer(t *testing.T, db *postgres.DB, tenantID, externalID string) string {
	t.Helper()

	id := postgres.NewID("hc_cus")
	tx, err := db.BeginTx(postgres.WithLivemode(context.Background(), false), postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin cust: %v", err)
	}
	defer postgres.Rollback(tx)

	_, err = tx.ExecContext(context.Background(), `
		INSERT INTO customers (id, tenant_id, external_id, display_name, email)
		VALUES ($1, $2, $3, $4, $5)
	`, id, tenantID, externalID, "Test Customer", externalID+"@example.com")
	if err != nil {
		t.Fatalf("insert cust: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit cust: %v", err)
	}
	return id
}

func insertTestMeter(t *testing.T, db *postgres.DB, tenantID, name, key string) string {
	t.Helper()

	id := postgres.NewID("hc_mtr")
	tx, err := db.BeginTx(postgres.WithLivemode(context.Background(), false), postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin meter: %v", err)
	}
	defer postgres.Rollback(tx)

	_, err = tx.ExecContext(context.Background(), `
		INSERT INTO meters (id, tenant_id, name, event_name, unit)
		VALUES ($1, $2, $3, $4, 'requests')
	`, id, tenantID, name, key)
	if err != nil {
		t.Fatalf("insert meter: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit meter: %v", err)
	}
	return id
}
