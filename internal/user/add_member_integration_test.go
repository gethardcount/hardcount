package user

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Two runs that add one removed account to two workspaces at the same moment
// leave it in one of them. The test holds the account's row until both runs
// wait on it: the second must read the memberships after the first commits.
func TestAddMember_OneAccountIntoTwoWorkspacesAtOnce(t *testing.T) {
	db := testutil.SetupTestDB(t)
	first := testutil.CreateTestTenant(t, db, "Two Adds A")
	second := testutil.CreateTestTenant(t, db, "Two Adds B")
	const sam = "sam@two-adds.test"
	u := CreateTestUser(t, db, sam, "two-adds-password-12", first, "member")
	admin := testutil.AdminPool(t)
	if _, err := admin.ExecContext(t.Context(), `DELETE FROM user_tenants WHERE user_id = $1`, u.ID); err != nil {
		t.Fatal(err)
	}

	store := NewPostgresStore(db)
	release := testutil.HoldLock(t, admin, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, u.ID)
	results := make(chan error, 2)
	for _, workspace := range []string{first, second} {
		go func() {
			_, err := store.AddMember(t.Context(), NewMember{
				Email: sam, PasswordHash: "new-hash", WorkspaceID: workspace,
				TokenHash: "token-" + workspace, ExpiresAt: time.Now().Add(time.Hour),
			}, func(*sql.Tx, AddedMember) error { return nil })
			results <- err
		}()
	}
	testutil.WaitForLockWaiters(t, t.Context(), admin, "user", 2)
	release()

	var joined, refused int
	for range 2 {
		switch err := <-results; {
		case err == nil:
			joined++
		case strings.Contains(err.Error(), "belongs to another workspace"):
			refused++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	memberships, err := store.TenantsForUser(t.Context(), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(memberships) != 1 || joined != 1 || refused != 1 {
		t.Errorf("%d memberships, %d joined, %d refused; want 1 of each", len(memberships), joined, refused)
	}
}

// A person whose audit row cannot be written is not added: no account, no
// membership and no link.
func TestAddMember_AFailedAuditRowAddsNobody(t *testing.T) {
	db := testutil.SetupTestDB(t)
	testutil.CreateTestTenant(t, db, "Failed Add")
	svc := NewService(NewPostgresStore(db), clock.Real(), nil, failingAuditTx{})
	if link, joined, err := svc.AddMember(t.Context(), "sam@failed-add.test", ""); err == nil || joined || link.Token != "" {
		t.Fatalf("link %+v, joined %t, err %v; want the audit failure and nothing else", link, joined, err)
	}
	var n int
	if err := testutil.AdminPool(t).QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM users)
		+ (SELECT count(*) FROM user_tenants) + (SELECT count(*) FROM password_reset_tokens)`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d rows were kept, want none", n)
	}
}
