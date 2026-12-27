package main

import (
	"bytes"
	"errors"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/session"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/user"
)

const (
	linkEmail       = "maya@password-link.test"
	linkOldPassword = "password-link-old-pw-12"
	linkNewPassword = "password-link-new-pw-34"
)

// newLinkUser adds a person with linkOldPassword to a new workspace.
func newLinkUser(t *testing.T, db *postgres.DB) (userID, tenantID string) {
	t.Helper()
	tenantID = testutil.CreateTestTenant(t, db, "Northwind")
	hash, err := user.HashPassword(linkOldPassword)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), postgres.TxBypass, "")
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	u, err := user.NewPostgresStore(db).CreateInTx(t.Context(), tx, linkEmail, hash, tenantID, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return u.ID, tenantID
}

// count returns the number q selects, read outside row-level security.
func count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := testutil.AdminPool(t).QueryRowContext(t.Context(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// closedOut is a standard output that refuses every write.
type closedOut struct{}

func (closedOut) Write([]byte) (int, error) { return 0, errors.New("closed") }

// The command prints a link that sets a new password, ends the person's
// sessions and kills their older links, with no server running and no email
// set up. It works past the cap on reset emails, leaves one audit row for each
// link, and logs no link. It runs as a database owner that is not a superuser.
func TestPasswordLink_SetsANewPassword(t *testing.T) {
	db := testutil.SetupTestDB(t)
	userID, tenantID := newLinkUser(t, db)
	t.Setenv("DATABASE_URL", ownerRoleURL(t))
	t.Setenv("DASHBOARD_BASE_URL", "https://app.example.com/billing/")
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(before)

	address := regexp.MustCompile(`(?m)^https://app\.example\.com/billing/reset-password\?token=\S+$`)
	var tokens []string
	for i := range user.ResetSendsPerWindow + 1 {
		var out, errOut bytes.Buffer
		if code := passwordLink([]string{" Maya@password-link.test "}, &out, &errOut); code != 0 {
			t.Fatalf("link %d: exit %d, %s", i+1, code, errOut.String())
		}
		u, err := url.Parse(address.FindString(out.String()))
		if err != nil || u.Query().Get("token") == "" {
			t.Fatalf("no link in the output:\n%s", out.String())
		}
		tokens = append(tokens, u.Query().Get("token"))
		if !strings.Contains(out.String(), linkEmail) || !strings.Contains(out.String(), "Northwind") || errOut.Len() != 0 {
			t.Errorf("output:\n%s\nstderr:\n%s", out.String(), errOut.String())
		}
	}
	// A link that cannot be printed fails, and shows the link nowhere else.
	var errOut bytes.Buffer
	if code := passwordLink([]string{linkEmail}, closedOut{}, &errOut); code != 1 || strings.Contains(errOut.String(), "token=") {
		t.Errorf("closed output: exit %d, stderr %q", code, errOut.String())
	}
	if strings.Contains(logs.String(), "token=") {
		t.Error("the log holds a link")
	}
	for _, token := range tokens {
		if strings.Contains(logs.String(), token) {
			t.Error("the log holds a link's token")
		}
	}
	if n := count(t, `SELECT count(*) FROM audit_log WHERE action = 'password_reset_requested' AND resource_id = $1
		AND tenant_id = $2 AND NOT livemode AND actor_type = 'system'
		AND COALESCE(resource_label, '') = '' AND metadata = '{"via": "command"}'`, userID, tenantID); n != len(tokens)+1 {
		t.Errorf("%d audit rows, want %d", n, len(tokens)+1)
	}

	users := user.NewService(user.NewPostgresStore(db), clock.Real(), session.NewService(session.NewPostgresStore(db)), audit.NewLogger(db))
	if _, err := users.Login(t.Context(), user.LoginInput{Email: linkEmail, Password: linkOldPassword}); err != nil {
		t.Fatalf("sign in before the reset: %v", err)
	}
	if _, err := users.ConfirmReset(t.Context(), tokens[1], linkNewPassword); err != nil {
		t.Fatalf("use the link: %v", err)
	}
	if n := count(t, `SELECT count(*) FROM dashboard_sessions WHERE user_id = $1 AND revoked_at IS NULL`, userID); n != 0 {
		t.Errorf("%d sessions still open after the reset, want 0", n)
	}
	if _, err := users.Login(t.Context(), user.LoginInput{Email: linkEmail, Password: linkNewPassword}); err != nil {
		t.Errorf("sign in with the new password: %v", err)
	}
	for _, token := range tokens {
		if err := users.CheckResetToken(t.Context(), token); err == nil {
			t.Error("a link still works after one of them set the password")
		}
	}
}

// Each refusal says why on stderr, prints nothing on stdout and writes
// nothing.
func TestPasswordLink_RefusalsWriteNothing(t *testing.T) {
	db := testutil.SetupTestDB(t)
	userID, _ := newLinkUser(t, db)
	t.Setenv("DATABASE_URL", ownerRoleURL(t))
	const base = "https://app.example.com"
	for _, c := range []struct {
		name, base string
		args       []string
		want       string
	}{
		{"no email given", base, nil, "usage: hardcount password-link EMAIL"},
		{"a blank email", base, []string{" "}, "usage: hardcount password-link EMAIL"},
		{"a flag it does not have", base, []string{"--add"}, "usage: hardcount password-link EMAIL"},
		{"address not set", "", []string{linkEmail}, "DASHBOARD_BASE_URL is not set"},
		{"address without https", "app.example.com", []string{linkEmail}, "is not a full address"},
		{"no such account", base, []string{"nobody@password-link.test"}, "no account has the email nobody@password-link.test"},
		{"no workspace", base, []string{linkEmail}, "belongs to no workspace"},
	} {
		if c.name == "no workspace" {
			seed(t, db, `DELETE FROM user_tenants WHERE user_id = $1`, userID)
		}
		t.Setenv("DASHBOARD_BASE_URL", c.base)
		var out, errOut bytes.Buffer
		if code := passwordLink(c.args, &out, &errOut); code != 1 || out.Len() != 0 || !strings.Contains(errOut.String(), c.want) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q, want exit 1 and %q on stderr", c.name, code, out.String(), errOut.String(), c.want)
		}
	}
	if n := count(t, `SELECT (SELECT count(*) FROM password_reset_tokens) + (SELECT count(*) FROM audit_log WHERE action = 'password_reset_requested')`); n != 0 {
		t.Errorf("the refusals wrote %d rows, want 0", n)
	}
}
