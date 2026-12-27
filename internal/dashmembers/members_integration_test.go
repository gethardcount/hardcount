package dashmembers_test

import (
	"context"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/dashmembers"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/session"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/user"
)

// createUser adds an account with testPassword that belongs to tenantID
// with role, the way bootstrap does: user.HashPassword, then CreateInTx on
// one transaction.
func createUser(t *testing.T, db *postgres.DB, address, tenantID, role string) domain.User {
	t.Helper()
	hash, err := user.HashPassword(testPassword)
	if err != nil {
		t.Fatalf("hash the password for %s: %v", address, err)
	}
	tx, err := db.BeginTx(t.Context(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin tx for %s: %v", address, err)
	}
	defer postgres.Rollback(tx)
	u, err := user.NewPostgresStore(db).CreateInTx(t.Context(), tx, address, hash, tenantID, role)
	if err != nil {
		t.Fatalf("create user %s: %v", address, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit user %s: %v", address, err)
	}
	return u
}

type harness struct {
	db       *postgres.DB
	tenantID string
	svc      *dashmembers.Service
	sessions *session.Service
	audit    *audit.Logger
	owner    string // the owner's user id
}

const testPassword = "correct-horse-battery-staple"

// newHarness makes a workspace with an owner, and the members service.
func newHarness(t *testing.T, tenantName string) *harness {
	t.Helper()
	db := testutil.SetupTestDB(t)
	h := &harness{
		db: db, tenantID: testutil.CreateTestTenant(t, db, tenantName),
		sessions: session.NewService(session.NewPostgresStore(db)), audit: audit.NewLogger(db),
	}
	h.svc = dashmembers.NewService(dashmembers.NewPostgresStore(db), h.sessions, h.audit)
	h.owner = createUser(t, db, "owner@team.test", h.tenantID, "owner").ID
	return h
}

// TestRemoveMember: self-removal is blocked, removing someone who is not a
// member is not found, a real removal deletes the membership, and a removal
// by someone who is no longer a member is refused and removes nobody.
func TestRemoveMember(t *testing.T) {
	h := newHarness(t, "Team Remove")
	ctx := postgres.WithLivemode(context.Background(), false)

	// The only member cannot remove themselves.
	if err := h.svc.RemoveMember(ctx, h.tenantID, h.owner, h.owner); !errors.Is(err, errs.ErrInvalidState) {
		t.Fatalf("self removal of the only member: got %v, want ErrInvalidState", err)
	}

	// Bring in a second member.
	second := createUser(t, h.db, "second@example.com", h.tenantID, "member")

	// Removing a non-member → not found.
	if err := h.svc.RemoveMember(ctx, h.tenantID, h.owner, "hc_user_nonexistent"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("remove non-member: got %v, want ErrNotFound", err)
	}

	if err := h.svc.RemoveMember(ctx, h.tenantID, h.owner, second.ID); err != nil {
		t.Fatalf("remove member: %v", err)
	}
	members, err := h.svc.List(ctx, h.tenantID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(members) != 1 {
		t.Fatalf("member count after removal: got %d, want 1", len(members))
	}

	// The removed member is no longer a member, so their removal of someone
	// else is refused, and so is their removal of themselves, as a non-member.
	third := createUser(t, h.db, "third@example.com", h.tenantID, "member")
	if err := h.svc.RemoveMember(ctx, h.tenantID, second.ID, second.ID); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("self removal by a former member: got %v, want ErrForbidden", err)
	}
	if err := h.svc.RemoveMember(ctx, h.tenantID, second.ID, third.ID); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("removal by a former member: got %v, want ErrForbidden", err)
	}
	if !isMember(t, h, third.ID, h.tenantID) {
		t.Error("the refused removal deleted the membership")
	}
}
