package dashmembers_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/dashmembers"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/request/requesttest"
	"github.com/gethardcount/hardcount/internal/session"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/user"
)

// removalCtx is the context the session middleware gives the owner's request:
// workspace, actor and test mode.
func removalCtx(h *harness) context.Context {
	ctx := auth.WithTenantID(context.Background(), h.tenantID)
	ctx = auth.WithUserID(ctx, h.owner)
	return postgres.WithLivemode(ctx, false)
}

// attachMember adds an existing user to another workspace. A second
// membership, which password-link --add refuses: only SQL can make one.
func attachMember(t *testing.T, db *postgres.DB, userID, tenantID string) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), postgres.TxBypass, "")
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(t.Context(), `INSERT INTO user_tenants (user_id, tenant_id, role) VALUES ($1, $2, 'member')`, userID, tenantID); err != nil {
		t.Fatalf("attach %s to %s: %v", userID, tenantID, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// issue mints a session for userID in tenantID and mode and returns its
// cookie value.
func issue(t *testing.T, h *harness, userID, tenantID string, live bool) string {
	t.Helper()
	tx, err := h.db.BeginTx(t.Context(), postgres.TxBypass, "")
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	raw, _, err := h.sessions.IssueTx(t.Context(), tx, session.IssueInput{UserID: userID, TenantID: tenantID, Livemode: live})
	if err != nil {
		t.Fatalf("issue a session for %s in %s (live=%v): %v", userID, tenantID, live, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return raw
}

// isMember reports whether userID belongs to tenantID.
func isMember(t *testing.T, h *harness, userID, tenantID string) bool {
	t.Helper()
	tenants, err := user.NewPostgresStore(h.db).TenantsForUser(context.Background(), userID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ut := range tenants {
		if ut.TenantID == tenantID {
			return true
		}
	}
	return false
}

// TestRemoveMember_EndsTheirSessionsInThisWorkspaceOnly: removing a member
// ends their sessions in this workspace, in both modes. Their session in
// another workspace keeps working, and so does that membership.
func TestRemoveMember_EndsTheirSessionsInThisWorkspaceOnly(t *testing.T) {
	h := newHarness(t, "Team Sessions A")
	otherTenant := testutil.CreateTestTenant(t, h.db, "Team Sessions B")
	u := createUser(t, h.db, "two-teams@example.com", h.tenantID, "member")
	attachMember(t, h.db, u.ID, otherTenant)

	testInA := issue(t, h, u.ID, h.tenantID, false)
	liveInA := issue(t, h, u.ID, h.tenantID, true)
	inB := issue(t, h, u.ID, otherTenant, false)

	if err := h.svc.RemoveMember(removalCtx(h), h.tenantID, h.owner, u.ID); err != nil {
		t.Fatalf("remove member: %v", err)
	}

	ctx := context.Background()
	for _, c := range []struct{ name, raw string }{{"test-mode", testInA}, {"live-mode", liveInA}} {
		if _, err := h.sessions.Resolve(ctx, c.raw); !errors.Is(err, session.ErrNotFound) {
			t.Errorf("resolve the %s session in the workspace they left: err = %v, want session.ErrNotFound", c.name, err)
		}
	}
	if _, err := h.sessions.Resolve(ctx, inB); err != nil {
		t.Errorf("resolve the session in the other workspace: %v, want it still active", err)
	}
	if isMember(t, h, u.ID, h.tenantID) {
		t.Error("still a member of the workspace they were removed from")
	}
	if !isMember(t, h, u.ID, otherTenant) {
		t.Error("removal from one workspace also removed the membership in the other")
	}
}

// failingAudit refuses every audit row.
type failingAudit struct{}

func (failingAudit) LogInTx(context.Context, *sql.Tx, audit.Entry) error {
	return errors.New("injected: audit insert failed")
}

// serve sends one request to svc's members routes as the owner's session and
// returns the answer.
func serve(h *harness, svc *dashmembers.Service, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil).WithContext(removalCtx(h))
	rec := httptest.NewRecorder()
	requesttest.Root(dashmembers.NewHandler(svc).Routes()).ServeHTTP(rec, req)
	return rec
}

// failingSessions ends the member's sessions on the removal's transaction
// and then fails, so a test sees whether the sign-out rolls back with it.
type failingSessions struct{ *session.Service }

func (f failingSessions) EndForMemberTx(ctx context.Context, tx *sql.Tx, userID, tenantID string) error {
	if err := f.Service.EndForMemberTx(ctx, tx, userID, tenantID); err != nil {
		return err
	}
	return errors.New("injected: sign-out failed")
}

// TestRemoveMember_AFailedAuditRowLeavesNoChange: when the audit row cannot
// be written, the route answers 500 and nothing changes: the member stays
// and their sessions still work.
func TestRemoveMember_AFailedAuditRowLeavesNoChange(t *testing.T) {
	h := newHarness(t, "Team Audit Fails")
	assertRemovalFailsWhole(t, h, dashmembers.NewService(dashmembers.NewPostgresStore(h.db), h.sessions, failingAudit{}))
}

// TestRemoveMember_AFailedSignOutLeavesNoChange: when ending the member's
// sessions fails, the route answers 500 and nothing changes, the sessions it
// had already ended included.
func TestRemoveMember_AFailedSignOutLeavesNoChange(t *testing.T) {
	h := newHarness(t, "Team Sign-out Fails")
	assertRemovalFailsWhole(t, h, dashmembers.NewService(dashmembers.NewPostgresStore(h.db), failingSessions{h.sessions}, h.audit))
}

// assertRemovalFailsWhole removes a member with two sessions through
// svc's handler, and checks the route answers 500 and leaves both the
// membership and the sessions as they were.
func assertRemovalFailsWhole(t *testing.T, h *harness, svc *dashmembers.Service) {
	t.Helper()
	u := createUser(t, h.db, "stays@example.com", h.tenantID, "member")
	testSession := issue(t, h, u.ID, h.tenantID, false)
	liveSession := issue(t, h, u.ID, h.tenantID, true)

	rec := serve(h, svc, http.MethodDelete, "/"+u.ID)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("DELETE /%s answered %d, want 500; body %s", u.ID, rec.Code, rec.Body.String())
	}

	if !isMember(t, h, u.ID, h.tenantID) {
		t.Error("the failed removal deleted the membership")
	}
	for _, c := range []struct{ name, raw string }{{"test-mode", testSession}, {"live-mode", liveSession}} {
		if _, err := h.sessions.Resolve(context.Background(), c.raw); err != nil {
			t.Errorf("resolve the %s session after the failed removal: %v, want it still active", c.name, err)
		}
	}
}
