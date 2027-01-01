package user

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/request"
	"github.com/gethardcount/hardcount/internal/session"
)

// The sign-in throttle slows down someone who guesses passwords, without
// locking the account (ADR-094).
//
// Each attempt is counted before the password is checked:
//
//   - A browser that has signed in to this email before is counted alone.
//     Other people's guesses never hold it up. It sends the hardcount_device
//     cookie.
//   - Any other browser is counted twice: for its address and the email, which
//     stops one attacker early, and for the email alone, which limits guesses
//     from many addresses.
//
// Each of these counts has a limit. From that attempt on, every attempt starts
// a wait: 1 minute, then 2, 4, 8, and 15 from then on. An attempt during a
// wait is refused before the account or the password is looked at, and is not
// counted. A count starts again 24 hours after its last attempt.
//
// The right password or a finished password reset clears the count for this
// address and the email, and remembers the browser. The count for the email
// alone is cleared only in some cases (SignedIn).
//
// The table holds no email or address, only an HMAC with a key from
// HARDCOUNT_ENCRYPTION_KEY. An email without an account is counted and
// answered like any other. All times are the database's, so the servers share
// one count.
const (
	// DeviceCookieName is the cookie of a browser that has signed in. It holds
	// 32 random bytes and is sent only to /v1/auth.
	DeviceCookieName = "hardcount_device"

	// pairThreshold is the limit for one address and one email. The 5th
	// attempt is still checked and starts the first wait.
	pairThreshold = 5
	// accountThreshold is the limit for one email, over all browsers that have
	// not signed in to it. The 10th attempt starts the first wait. After that,
	// about 100 guesses a day get through. NIST SP 800-63B-4 would disable the
	// password after 100 failures; Hardcount never locks an account (ADR-094).
	accountThreshold = 10
	// browserThreshold is the limit for a browser that has signed in to the
	// email.
	browserThreshold = 5

	firstWait   = time.Minute
	longestWait = 15 * time.Minute
	// countFades is how long after its last attempt a count starts again from
	// zero.
	countFades = 24 * time.Hour
	// knownBrowserFor is how long a browser is remembered after its last
	// sign-in. The cookie lasts as long.
	knownBrowserFor = 180 * 24 * time.Hour
)

// throttleRow is one stored count.
type throttleRow struct {
	attempts     int
	lastAttempt  time.Time
	blockedUntil *time.Time
}

// throttleStep is what decide returns for one count.
type throttleStep struct {
	refused    bool
	retryAfter time.Duration // set when refused
	next       throttleRow   // the row to store when not refused
}

// decide says whether an attempt at the time now is refused, and how the count
// changes. A refused attempt changes nothing.
func decide(row throttleRow, threshold int, now time.Time) throttleStep {
	if row.blockedUntil != nil && now.Before(*row.blockedUntil) {
		return throttleStep{refused: true, retryAfter: row.blockedUntil.Sub(now)}
	}
	attempts := row.attempts
	if now.Sub(row.lastAttempt) >= countFades {
		attempts = 0
	}
	attempts++
	next := throttleRow{attempts: attempts, lastAttempt: now}
	if attempts >= threshold {
		wait := longestWait
		// 1, 2, 4 and 8 minutes, then 15. The check also keeps a large count
		// from overflowing the shift.
		if shift := attempts - threshold; shift < 4 {
			wait = firstWait << shift
		}
		until := now.Add(wait)
		next.blockedUntil = &until
	}
	return throttleStep{next: next}
}

// ThrottleKey makes the HMAC key from HARDCOUNT_ENCRYPTION_KEY. Without one,
// as in local development, it uses a fixed value. Then anyone who has the code
// could test whether an email is in the table. Production does not start
// without a key.
func ThrottleKey(encryptionKeyHex string) ([]byte, error) {
	secret := []byte("hardcount local development: HARDCOUNT_ENCRYPTION_KEY is not set")
	if encryptionKeyHex != "" {
		b, err := hex.DecodeString(encryptionKeyHex)
		if err != nil || len(b) != 32 {
			return nil, errors.New("HARDCOUNT_ENCRYPTION_KEY must be 64 hex characters")
		}
		secret = b
	}
	return hkdf.Key(sha256.New, secret, nil, "hardcount/login-throttle/v1", 32)
}

// LoginThrottle counts the sign-in attempts, in the login_throttle table.
type LoginThrottle struct {
	db     *postgres.DB
	key    []byte
	cookie session.CookieConfig
}

// NewLoginThrottle returns the throttle. key comes from ThrottleKey. The
// hardcount_device cookie gets its Domain and Secure from cookie.
func NewLoginThrottle(db *postgres.DB, key []byte, cookie session.CookieConfig) *LoginThrottle {
	return &LoginThrottle{db: db, key: key, cookie: cookie}
}

// ThrottleVerdict says whether the password of an attempt may be checked.
type ThrottleVerdict struct {
	Allowed    bool
	RetryAfter time.Duration // when refused: until the longest wait ends
	// Account is the start of the email's HMAC. In the log it shows which
	// attempts were for the same email, without naming it.
	Account string
	// countedForEmail is true if the attempt was counted for the email,
	// because this browser has not signed in to it before.
	countedForEmail bool
}

// subject returns the HMAC that a count is stored under. The parts are joined
// with NUL. Only the last one, the email, could hold a NUL, so no two counts
// get the same value.
func (t *LoginThrottle) subject(kind string, parts ...string) string {
	m := hmac.New(sha256.New, t.key)
	m.Write([]byte("v1\x00" + kind))
	for _, p := range parts {
		m.Write([]byte{0})
		m.Write([]byte(p))
	}
	return hex.EncodeToString(m.Sum(nil))
}

// normalizeEmail returns the email in the form that is counted.
func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// deviceToken returns the value of the hardcount_device cookie, or "" if its
// length is wrong. Any other value is looked up, and one that Hardcount did
// not give out is not found.
func deviceToken(r *http.Request) string {
	c, err := r.Cookie(DeviceCookieName)
	if err != nil || len(c.Value) != 64 {
		return ""
	}
	return c.Value
}

type thresholdSubject struct {
	subject   string
	threshold int
}

// Reserve counts an attempt before the password is checked. If one of its
// counts is in a wait, it counts nothing and refuses.
func (t *LoginThrottle) Reserve(r *http.Request, email string) (ThrottleVerdict, error) {
	ctx := r.Context()
	email = normalizeEmail(email)
	account := t.subject("account", email)
	verdict := ThrottleVerdict{Account: account[:12]}

	tx, err := t.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return verdict, fmt.Errorf("login throttle: begin: %w", err)
	}
	defer postgres.Rollback(tx)

	var now time.Time
	if err := tx.QueryRowContext(ctx, `SELECT now()`).Scan(&now); err != nil {
		return verdict, fmt.Errorf("login throttle: read the clock: %w", err)
	}

	var subjects []thresholdSubject
	knownBrowser := false
	if tok := deviceToken(r); tok != "" {
		browser := t.subject("browser", tok, email)
		// This read needs no lock, because the INSERT below takes one before
		// the count is read. If the cleanup deletes the row in between, just
		// as its 180 days end, this one attempt is still counted as from a
		// known browser.
		var one int
		err := tx.QueryRowContext(ctx, `
			SELECT 1 FROM login_throttle
			 WHERE subject = $1 AND signed_in_at > $2`, browser, now.Add(-knownBrowserFor)).Scan(&one)
		switch {
		case err == nil:
			knownBrowser = true
			subjects = []thresholdSubject{{browser, browserThreshold}}
		case !errors.Is(err, sql.ErrNoRows):
			return verdict, fmt.Errorf("login throttle: read the browser: %w", err)
		}
	}
	if !knownBrowser {
		subjects = []thresholdSubject{
			{t.subject("pair", request.Of(r.Context()).ClientIP(), email), pairThreshold},
			{account, accountThreshold},
		}
	}
	// Lock in one order, so that two attempts never deadlock.
	sort.Slice(subjects, func(i, j int) bool { return subjects[i].subject < subjects[j].subject })

	steps := make([]throttleStep, len(subjects))
	for i, s := range subjects {
		// Add the row if it is new, lock it and read it, all in one statement.
		// In two, a row deleted in between would leave nothing to lock, and
		// the attempt would fail.
		var row throttleRow
		var blocked sql.NullTime
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO login_throttle (subject) VALUES ($1)
			ON CONFLICT (subject) DO UPDATE SET attempts = login_throttle.attempts
			RETURNING attempts, last_attempt_at, blocked_until`, s.subject).
			Scan(&row.attempts, &row.lastAttempt, &blocked); err != nil {
			return verdict, fmt.Errorf("login throttle: lock a subject: %w", err)
		}
		if blocked.Valid {
			row.blockedUntil = &blocked.Time
		}
		steps[i] = decide(row, s.threshold, now)
		if steps[i].refused && steps[i].retryAfter > verdict.RetryAfter {
			verdict.RetryAfter = steps[i].retryAfter
		}
	}
	if verdict.RetryAfter > 0 {
		// Refused. The rollback leaves the counts as they were.
		return verdict, nil
	}

	for i, s := range subjects {
		next := steps[i].next
		if _, err := tx.ExecContext(ctx, `
			UPDATE login_throttle
			   SET attempts = $2, last_attempt_at = $3, blocked_until = $4
			 WHERE subject = $1`, s.subject, next.attempts, next.lastAttempt, next.blockedUntil); err != nil {
			return verdict, fmt.Errorf("login throttle: count an attempt: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return verdict, fmt.Errorf("login throttle: commit: %w", err)
	}
	verdict.Allowed = true
	verdict.countedForEmail = !knownBrowser
	return verdict, nil
}

// SignedIn records a sign-in with the right password. v is what Reserve
// returned for the same request. It remembers the browser and clears the count
// for this address and email.
//
// The email's own count is cleared only if the attempt was counted in it, so
// from a browser that had not signed in before. Otherwise someone who always
// signs in from a private window would collect longer and longer waits.
//
// A known browser does not clear it. That would end the wait of whoever is
// guessing. They would learn that the email has an account, and could guess
// again.
func (t *LoginThrottle) SignedIn(w http.ResponseWriter, r *http.Request, email string, v ThrottleVerdict) error {
	return t.proved(w, r, email, v.countedForEmail)
}

// InboxProved records a finished password reset. The user can read the
// account's email, so it does what SignedIn does, but leaves the email's
// count. This browser is no longer held by it, and clearing it would end the
// wait of whoever is guessing.
func (t *LoginThrottle) InboxProved(w http.ResponseWriter, r *http.Request, email string) error {
	return t.proved(w, r, email, false)
}

// proved remembers the browser, clears the count for this address and email,
// and with clearEmail also the email's count. The counts for other addresses
// stay.
func (t *LoginThrottle) proved(w http.ResponseWriter, r *http.Request, email string, clearEmail bool) error {
	ctx := r.Context()
	email = normalizeEmail(email)
	tok := deviceToken(r)
	if tok == "" {
		buf := make([]byte, 32)
		rand.Read(buf)
		tok = hex.EncodeToString(buf)
	}
	cleared := []string{t.subject("pair", request.Of(r.Context()).ClientIP(), email)}
	if clearEmail {
		cleared = append(cleared, t.subject("account", email))
	}
	sort.Strings(cleared)

	tx, err := t.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return fmt.Errorf("login throttle: begin: %w", err)
	}
	defer postgres.Rollback(tx)
	for _, s := range cleared {
		if _, err := tx.ExecContext(ctx, `DELETE FROM login_throttle WHERE subject = $1`, s); err != nil {
			return fmt.Errorf("login throttle: clear a count: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO login_throttle (subject, attempts, last_attempt_at, blocked_until, signed_in_at)
		VALUES ($1, 0, now(), NULL, now())
		ON CONFLICT (subject) DO UPDATE
		   SET attempts = 0, last_attempt_at = now(), blocked_until = NULL, signed_in_at = now()`,
		t.subject("browser", tok, email)); err != nil {
		return fmt.Errorf("login throttle: mark the browser: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("login throttle: commit: %w", err)
	}

	http.SetCookie(w, &http.Cookie{
		Name:     DeviceCookieName,
		Value:    tok,
		Path:     "/v1/auth",
		Domain:   t.cookie.Domain,
		MaxAge:   int(knownBrowserFor / time.Second),
		HttpOnly: true,
		Secure:   t.cookie.Secure,
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

// Cleanup deletes the counts that no longer matter: no attempt for 24 hours,
// no wait, and no sign-in from that browser for 180 days.
func (t *LoginThrottle) Cleanup(ctx context.Context) (int, error) {
	n, err := t.db.DeleteInBatches(ctx, "login_throttle", `
		    last_attempt_at < now() - make_interval(secs => $1)
		AND (blocked_until IS NULL OR blocked_until <= now())
		AND (signed_in_at IS NULL OR signed_in_at < now() - make_interval(secs => $2))`,
		countFades.Seconds(), knownBrowserFor.Seconds())
	if err != nil {
		return n, fmt.Errorf("login throttle cleanup: %w", err)
	}
	return n, nil
}
