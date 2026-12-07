package api

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/leader/leadertest"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// tickAt sets the server's clock to at, then runs the billing job as its
// leader would at that instant.
func tickAt(t *testing.T, srv *Server, wall *clock.Fake, at time.Time) {
	t.Helper()
	wall.Set(at)
	ctx := clock.WithoutInstant(postgres.WithLivemode(context.Background(), false))
	if _, errs := srv.BillingEngine.RunCycle(leadertest.Token(t, testutil.AdminPool(t), ctx, leader.RoleBilling), 50, nil); len(errs) != 0 {
		t.Fatalf("billing tick at %v: %v", at, errs)
	}
}
