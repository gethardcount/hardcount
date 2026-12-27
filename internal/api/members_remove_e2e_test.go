package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/session"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/user"
)

// TestE2E_AddAMemberThenRemoveThem: over the real router, a person added on
// the server opens their link, chooses a password and signs in, and the
// member list shows both people. An API key cannot read that list. Removing
// the person answers 204, signs them out, and writes one member.removed row
// with the remover as actor, the client address, the request id and the
// remover's session mode.
func TestE2E_AddAMemberThenRemoveThem(t *testing.T) {
	db := testutil.SetupTestDB(t)
	t.Setenv("HARDCOUNT_BOOTSTRAP_TOKEN", "remove-member-bootstrap")
	ts := httptest.NewServer(NewServer(db, clock.Real()))
	defer ts.Close()

	const ownerEmail, ownerPassword = "owner@remove-member.test", "remove-member-owner-pw"
	const mateEmail, matePassword = "teammate@remove-member.test", "remove-member-mate-pw"
	boot := flowBootstrap(t, ts, "remove-member-bootstrap", ownerEmail, ownerPassword)
	tenantID := flowStr(boot, "tenant", "id")
	ownerCookie := login(t, ts, ownerEmail, ownerPassword)
	ownerID := flowStr(flowDo(t, ts, "GET", "/v1/whoami", flowReq{cookie: ownerCookie}).want(t, 200, "owner whoami").body, "user_id")
	flowDo(t, ts, "GET", "/v1/members", flowReq{bearer: flowStr(boot, "secret_key_test")}).want(t, 403, "list the members with an API key")

	users := user.NewService(user.NewPostgresStore(db), clock.Real(), session.NewService(session.NewPostgresStore(db)), audit.NewLogger(db))
	link, joined, err := users.AddMember(t.Context(), mateEmail, "")
	if err != nil || !joined {
		t.Fatalf("add the teammate: joined %v, err %v", joined, err)
	}
	flowDo(t, ts, "POST", "/v1/auth/password-reset/confirm", flowReq{body: map[string]any{
		"token": link.Token, "password": matePassword,
	}}).want(t, 200, "choose a password with the link")
	mateCookie := login(t, ts, mateEmail, matePassword)
	members := flowList(flowDo(t, ts, "GET", "/v1/members", flowReq{cookie: mateCookie}).want(t, 200, "list the members").body, "members")
	if len(members) != 2 || flowStr(members[1], "email") != mateEmail || flowStr(members[1], "role") != "member" {
		t.Fatalf("members = %v, want the owner, then %s as a member", members, mateEmail)
	}
	mateID := flowStr(members[1], "user_id")

	flowDo(t, ts, "POST", "/v1/auth/mode", flowReq{cookie: ownerCookie, body: map[string]any{"livemode": true}}).want(t, 200, "switch the owner to live")
	req, err := http.NewRequest(http.MethodDelete, ts.URL+"/v1/members/"+mateID, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(ownerCookie)
	remove, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = remove.Body.Close()
	assertStatus(t, remove, 204)

	var n int
	if err := testutil.AdminPool(t).QueryRowContext(t.Context(), `
		SELECT count(*) FROM audit_log
		WHERE action = 'member.removed' AND resource_type = 'user' AND resource_id = $1 AND tenant_id = $2
		  AND actor_type = 'user' AND actor_id = $3 AND livemode AND ip_address = '127.0.0.1' AND request_id = $4`,
		mateID, tenantID, ownerID, remove.Header.Get("Hardcount-Request-Id")).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d member.removed rows by the owner in live mode, want 1", n)
	}
	flowDo(t, ts, "GET", "/v1/whoami", flowReq{cookie: mateCookie}).want(t, 401, "the removed teammate's whoami")
}

// login posts credentials and returns the hardcount_session cookie.
func login(t *testing.T, ts *httptest.Server, email, password string) *http.Cookie {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"email": email, "password": password})
	resp, err := http.Post(ts.URL+"/v1/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status: %d", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "hardcount_session" && c.Value != "" {
			return c
		}
	}
	t.Fatal("login set no hardcount_session cookie")
	return nil
}
