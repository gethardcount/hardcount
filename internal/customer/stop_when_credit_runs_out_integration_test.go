package customer_test

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// A new customer is stopped when their credit runs out, unless the create says
// not. A customer from before the switch is not, so an upgrade stops no one.
// Every read of a customer answers the stored value.
func TestStopWhenCreditRunsOut(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := customer.NewPostgresStore(db)
	svc := testparts.Fill(customer.NewService(store))
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Stop When Credit Runs Out")
	yes, no := true, false

	create := func(externalID string, stop *bool) domain.Customer {
		t.Helper()
		c, err := svc.Create(ctx, tenantID, customer.CreateInput{ExternalID: externalID, DisplayName: externalID, StopWhenCreditRunsOut: stop})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	left, off := create("left out", nil), create("off", &no)
	if !left.StopWhenCreditRunsOut || off.StopWhenCreditRunsOut || !create("on", &yes).StopWhenCreditRunsOut {
		t.Error("the create answers: want on when left out, else as sent")
	}

	// An INSERT without the column is what a server from before the migration
	// makes, and a row from before it has the column's default too.
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ($1, $2, 'before', 'before')`, postgres.NewID("hc_cus"), tenantID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Update(ctx, tenantID, left.ID, customer.UpdateInput{DisplayName: "renamed"}); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.Update(ctx, tenantID, off.ID, customer.UpdateInput{StopWhenCreditRunsOut: &yes}); err != nil || !got.StopWhenCreditRunsOut {
		t.Errorf("switched on: %v, %v", got.StopWhenCreditRunsOut, err)
	}
	want := map[string]bool{"left out": true, "off": true, "on": true, "before": false}
	for externalID, stop := range want {
		byExternal, err := store.GetByExternalID(ctx, tenantID, externalID)
		if err != nil {
			t.Fatal(err)
		}
		byID, err := store.Get(ctx, tenantID, byExternal.ID)
		if err != nil || byExternal.StopWhenCreditRunsOut != stop || byID.StopWhenCreditRunsOut != stop {
			t.Errorf("%s: by external ID %v, by ID %v (%v); want %v", externalID, byExternal.StopWhenCreditRunsOut, byID.StopWhenCreditRunsOut, err, stop)
		}
	}
	for name, filter := range map[string]customer.ListFilter{"list": {}, "search": {Search: "o"}} {
		filter.TenantID = tenantID
		listed, _, err := store.List(ctx, filter)
		if err != nil || len(listed) == 0 {
			t.Fatalf("%s: %d rows, %v", name, len(listed), err)
		}
		for _, c := range listed {
			if c.StopWhenCreditRunsOut != want[c.ExternalID] {
				t.Errorf("%s: %s is %v, want %v", name, c.ExternalID, c.StopWhenCreditRunsOut, want[c.ExternalID])
			}
		}
	}
}
