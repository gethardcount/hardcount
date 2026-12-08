package webhook_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// Rotating the secret of a deleted endpoint is not found, which the API
// answers 404 (#1555).
func TestRotateEndpointSecret_DeletedEndpointNotFound(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 15*time.Second)
	defer cancel()

	tenantID := testutil.CreateTestTenant(t, db, "Rotate Deleted")
	store := webhook.NewPostgresStore(db)
	ep, err := store.CreateEndpoint(ctx, tenantID, domain.WebhookEndpoint{
		URL: "https://acme.test/hooks", Events: []string{"*"}, Active: true, Secret: "whsec_old1",
	})
	if err != nil {
		t.Fatalf("create endpoint: %v", err)
	}
	if err := store.DeleteEndpoint(ctx, tenantID, ep.ID); err != nil {
		t.Fatalf("delete endpoint: %v", err)
	}

	if _, err := store.RotateEndpointSecret(ctx, tenantID, ep.ID, "whsec_new2", 0); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("rotate on a deleted endpoint: err = %v, want ErrNotFound", err)
	}
}
