package dashmembers_test

import (
	"context"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestRemoveMember_ConcurrentRemovalsKeepOneMember: two members remove each
// other at the same moment, and one member remains. A workspace with no
// member has nobody who can sign in to it.
//
// The test locks both membership rows, so the first removal waits to delete
// its row and the second waits behind it for the per-tenant lock, then the
// test lets them go. The second removal starts after the first commits
// and is refused: its caller is no longer a member.
//
// Mutation: drop the caller's membership check from the removal, and both
// succeed: zero members. Drop the per-tenant lock, and the same happens.
func TestRemoveMember_ConcurrentRemovalsKeepOneMember(t *testing.T) {
	h := newHarness(t, "Team Mutual Removal")
	ctx := postgres.WithLivemode(context.Background(), false)

	second := createUser(t, h.db, "second@example.com", h.tenantID, "member")

	admin := testutil.AdminPool(t)
	gate, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin gate tx: %v", err)
	}
	defer func() { _ = gate.Rollback() }() // the release below already ended it on the normal path
	var locked int
	if err := gate.QueryRowContext(ctx, `
		SELECT count(*) FROM (SELECT 1 FROM user_tenants WHERE tenant_id = $1 FOR UPDATE) m`,
		h.tenantID).Scan(&locked); err != nil || locked != 2 {
		t.Fatalf("lock the membership rows: locked %d, err %v; want 2", locked, err)
	}

	results := make(chan error, 2)
	go func() { results <- h.svc.RemoveMember(ctx, h.tenantID, h.owner, second.ID) }()
	go func() { results <- h.svc.RemoveMember(ctx, h.tenantID, second.ID, h.owner) }()

	// Both removals wait on a lock: the gate's, or the other removal's.
	testutil.WaitForLockWaiters(t, ctx, admin, "", 2)
	if err := gate.Rollback(); err != nil {
		t.Fatalf("release gate: %v", err)
	}

	var removed, refused int
	for range 2 {
		switch err := <-results; {
		case err == nil:
			removed++
		case errors.Is(err, errs.ErrForbidden):
			refused++
		default:
			t.Errorf("removal: unexpected error %v", err)
		}
	}
	members, err := h.svc.List(ctx, h.tenantID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(members) != 1 {
		t.Fatalf("members left after two members removed each other at once: got %d, want 1", len(members))
	}
	if removed != 1 || refused != 1 {
		t.Errorf("got %d removed and %d refused, want 1 and 1", removed, refused)
	}
}
