// Package user signs people in to the dashboard. It keeps their accounts,
// passwords and workspace memberships, and limits the sign-in attempts.
package user

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/session"
	"github.com/gethardcount/hardcount/internal/user/breachedpw"
)

// Service signs users in and out and sets their passwords (ADR-011). Passwords
// are stored as bcrypt hashes and reset tokens as SHA-256 hashes. The handler
// limits the attempts before it calls Login (LoginThrottle).
type Service struct {
	store       Store
	clock       clock.Clock
	sessions    SessionWriter
	auditLogger AuditTxLogger
}

// SessionWriter changes sessions. The methods ending in Tx write in the
// caller's transaction. End and SetLivemode open their own, and call the given
// function in it. *session.Service implements it.
type SessionWriter interface {
	IssueTx(ctx context.Context, tx *sql.Tx, in session.IssueInput) (rawID string, sess session.Session, err error)
	EndTx(ctx context.Context, tx *sql.Tx, rawID string) (ended bool, err error)
	EndAllForUserTx(ctx context.Context, tx *sql.Tx, userID string) error
	End(ctx context.Context, rawID string, then func(tx *sql.Tx, sess session.Session) error) (session.Session, bool, error)
	SetLivemode(ctx context.Context, rawID string, livemode bool, then func(tx *sql.Tx, sess session.Session) error) (session.Session, bool, error)
}

// AuditTxLogger writes an audit row in the caller's transaction. *audit.Logger
// implements it.
type AuditTxLogger interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// NewService returns the service. Without clk it uses the real clock.
func NewService(store Store, clk clock.Clock, sessions SessionWriter, auditLogger AuditTxLogger) *Service {
	if clk == nil {
		clk = clock.Real()
	}
	return &Service{store: store, clock: clk, sessions: sessions, auditLogger: auditLogger}
}

const (
	// bcryptCost is how much work one hash takes. A higher cost makes signing
	// in slow, and a lower one makes guessing easy.
	bcryptCost = 12

	// MinPasswordLength is the shortest password allowed. There is no rule
	// about digits or symbols, because people then choose passwords that are
	// easy to guess (NIST SP 800-63B).
	MinPasswordLength = 12

	// PasswordResetTokenTTL is how long a reset link works: long enough to
	// find the email, and short enough that a leaked link is soon useless.
	PasswordResetTokenTTL = 1 * time.Hour
)

// HashPassword checks a new password (ValidatePassword) and returns its hash
// for users.password_hash.
func HashPassword(plaintext string) (string, error) {
	if err := ValidatePassword(plaintext); err != nil {
		return "", err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(plaintext), bcryptCost)
	if err != nil {
		return "", fmt.Errorf("bcrypt: %w", err)
	}
	return string(hash), nil
}

// ValidatePassword checks the rules for a new password.
func ValidatePassword(plaintext string) error {
	if len(plaintext) < MinPasswordLength {
		return errs.Invalid("password",
			fmt.Sprintf("must be at least %d characters", MinPasswordLength))
	}
	// bcrypt does not take more than 72 bytes. Refuse a longer password here,
	// where the user is told why.
	if len(plaintext) > 72 {
		// The sign-in pages show this after the word "Password". bcrypt counts
		// bytes: an accented letter is 2, and a letter of most other scripts
		// is 3.
		return errs.Invalid("password", "is too long. Use at most 72 characters; accented and non-Latin letters count as two or more")
	}
	// Refuse a password from the list of leaked ones, in any case (ADR-095).
	// Only a new password is checked, never one at sign-in.
	if breachedpw.Contains(plaintext) {
		return errs.Invalid("password",
			"is one of the most common passwords. Pick a different one")
	}
	return nil
}

// VerifyPassword returns nil if the password fits the hash, and
// ErrBadCredentials if not.
func VerifyPassword(hash, plaintext string) error {
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(plaintext)); err != nil {
		if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
			return ErrBadCredentials
		}
		return fmt.Errorf("bcrypt compare: %w", err)
	}
	return nil
}

// ErrBadCredentials means a wrong password or an unknown email. Both give the
// same error, so the answer does not say whether the email has an account.
var ErrBadCredentials = errors.New("invalid email or password")

// wrongPasswordError is ErrBadCredentials for an email that has an account. It
// carries the user's ID for the log line, which must not hold the email. The
// answer to the user is the same.
type wrongPasswordError struct{ userID string }

func (e *wrongPasswordError) Error() string { return ErrBadCredentials.Error() }
func (e *wrongPasswordError) Unwrap() error { return ErrBadCredentials }

// wrongPasswordUserID returns the user's ID from a wrongPasswordError, and ""
// from any other error.
func wrongPasswordUserID(err error) string {
	var wp *wrongPasswordError
	if errors.As(err, &wp) {
		return wp.userID
	}
	return ""
}

// GetByID returns a user. GET /v1/whoami reads the email with it.
func (s *Service) GetByID(ctx context.Context, id string) (domain.User, error) {
	return s.store.GetByID(ctx, id)
}

// LoginInput is what a sign-in needs from the request.
type LoginInput struct {
	Email    string
	Password string
	IP       string
	// SessionCookie is the session cookie that the request had, or "". Its
	// session ends with the sign-in, because the browser gets a new cookie.
	SessionCookie string
}

// LoginResult is a finished sign-in. RawSessionID is for the cookie.
type LoginResult struct {
	User         domain.User
	TenantID     string
	RawSessionID string
	Session      session.Session
}

// Login checks the email and password and signs the user in to the first
// workspace they joined. An unknown email and a wrong password give the same
// ErrBadCredentials after the same time, so that nobody can find out which
// emails have an account.
//
// The password is checked outside the transaction, so that the slow bcrypt
// holds no lock. Store.SignIn then checks that the password is still the same.
// In its transaction, the old session of this browser ends, the new one is
// saved and the audit row is written. If the password has changed meanwhile,
// the answer is ErrBadCredentials. A user without a workspace gets a 409.
//
// An account is never locked, because a stranger could then lock a user out
// (ADR-094). LoginThrottle slows the guessing instead.
func (s *Service) Login(ctx context.Context, in LoginInput) (LoginResult, error) {
	u, err := s.store.GetByEmail(ctx, in.Email)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			// Spend the same time as for a wrong password.
			_ = bcrypt.CompareHashAndPassword(
				[]byte("$2a$12$AAAAAAAAAAAAAAAAAAAAAOgmlgqkZ7T3cZ6h7xQpqQ6VUCRZx0Aa"),
				[]byte(in.Password))
			return LoginResult{}, ErrBadCredentials
		}
		return LoginResult{}, err
	}

	if err := VerifyPassword(u.PasswordHash, in.Password); err != nil {
		if errors.Is(err, ErrBadCredentials) {
			return LoginResult{}, &wrongPasswordError{userID: u.ID}
		}
		return LoginResult{}, err
	}

	now := s.clock.Now(ctx)
	var rawID string
	var sess session.Session
	tenantID, err := s.store.SignIn(ctx, u.ID, u.PasswordHash, now, func(tx *sql.Tx, tenantID string) error {
		// The browser gets a new cookie, so end the session of its old one,
		// even if that was another user's.
		ended, err := s.sessions.EndTx(ctx, tx, in.SessionCookie)
		if err != nil {
			return fmt.Errorf("end the previous session: %w", err)
		}
		rawID, sess, err = s.sessions.IssueTx(ctx, tx, session.IssueInput{
			UserID:   u.ID,
			TenantID: tenantID,
			Livemode: false, // dashboard sessions start in test mode
			IP:       in.IP,
		})
		if err != nil {
			return fmt.Errorf("create the session: %w", err)
		}
		// The row has the user's ID and no email, because an audit row cannot
		// be deleted. previous_session_ended says that this browser had a
		// session, but not whose.
		meta := map[string]any{"livemode": sess.Livemode}
		if ended {
			meta["previous_session_ended"] = true
		}
		actx := auth.WithUserID(ctx, u.ID)
		if err := s.auditLogger.LogInTx(actx, tx, audit.Entry{
			Action:       "login",
			ResourceType: "user",
			ResourceID:   u.ID,
			Metadata:     meta,
		}); err != nil {
			return fmt.Errorf("write the audit row: %w", err)
		}
		return nil
	})
	if errors.Is(err, errPasswordChanged) {
		return LoginResult{}, &wrongPasswordError{userID: u.ID}
	}
	if errors.Is(err, errNoWorkspace) {
		// A session needs a workspace.
		return LoginResult{}, errs.InvalidState(
			"user has no tenant membership; contact your administrator")
	}
	if err != nil {
		return LoginResult{}, err
	}
	u.LastLoginAt = &now
	return LoginResult{User: u, TenantID: tenantID, RawSessionID: rawID, Session: sess}, nil
}

// Logout ends the session and writes its audit row in the same transaction.
// Like every row about an account, it is in test mode. It reports whether
// there was a session that still worked. If not, nothing is written.
func (s *Service) Logout(ctx context.Context, rawSessionCookie string) (session.Session, bool, error) {
	return s.sessions.End(ctx, rawSessionCookie, func(tx *sql.Tx, sess session.Session) error {
		// The audit row names the session's user. Its address and request ID
		// come from ctx.
		if err := s.auditLogger.LogInTx(auth.WithUserID(ctx, sess.UserID), tx, audit.Entry{
			Action:       "logout",
			ResourceType: "user",
			ResourceID:   sess.UserID,
		}); err != nil {
			return fmt.Errorf("write the audit row: %w", err)
		}
		return nil
	})
}

// SetMode switches the session to the given mode and writes its audit row in
// the same transaction. That row is in test mode too, and names the new mode.
// It reports whether there was a session that still worked. If not, nothing
// changes.
func (s *Service) SetMode(ctx context.Context, rawSessionCookie string, livemode bool) (session.Session, bool, error) {
	changed := false
	sess, found, err := s.sessions.SetLivemode(ctx, rawSessionCookie, livemode, func(tx *sql.Tx, sess session.Session) error {
		changed = true
		if err := s.auditLogger.LogInTx(auth.WithUserID(ctx, sess.UserID), tx, audit.Entry{
			Action:       "mode_changed",
			ResourceType: "user",
			ResourceID:   sess.UserID,
			Metadata:     map[string]any{"livemode": livemode},
		}); err != nil {
			return fmt.Errorf("write the audit row: %w", err)
		}
		return nil
	})
	if err == nil && found && !changed {
		// The session was in this mode already, so there is nothing to record.
		audit.MarkSkip(ctx)
	}
	return sess, found, err
}

// IssueResetToken makes a reset token for the user with this email. It returns
// the token for the link, the workspace that the email belongs to, and the
// user's ID for the audit row. Only the token's hash is stored. Without such a
// user it returns empty strings and no error, because the answer must not say
// so.
func (s *Service) IssueResetToken(ctx context.Context, email string) (plaintext, tenantID, userID string, err error) {
	u, err := s.store.GetByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return "", "", "", nil
		}
		return "", "", "", err
	}

	tenants, err := s.store.TenantsForUser(ctx, u.ID)
	if err != nil {
		return "", "", "", fmt.Errorf("load tenants for reset: %w", err)
	}
	if len(tenants) == 0 {
		// A user without a workspace cannot sign in, so give them no link.
		return "", "", "", nil
	}

	rawToken, hash := generateResetToken()
	expiresAt := s.clock.Now(ctx).Add(PasswordResetTokenTTL)
	if _, err := s.store.CreateResetToken(ctx, u.ID, hash, expiresAt); err != nil {
		return "", "", "", err
	}
	return rawToken, tenants[0].TenantID, u.ID, nil
}

// PasswordLink is a reset token that an operator made, and the user it is for.
type PasswordLink struct {
	Token     string
	Email     string
	Workspace string
	ExpiresAt time.Time
}

// IssuePasswordLink makes a reset token for `hardcount password-link` to
// print. Whoever runs it has full access to the database, so it does say when
// there is no such account, or when the user cannot sign in, and the limit on
// emails does not apply. The audit row is written with the token. It names the
// user by ID, because it cannot be deleted.
func (s *Service) IssuePasswordLink(ctx context.Context, email string) (PasswordLink, error) {
	u, err := s.store.GetByEmail(ctx, email)
	if errors.Is(err, errs.ErrNotFound) {
		return PasswordLink{}, fmt.Errorf("no account has the email %s", email)
	}
	if err != nil {
		return PasswordLink{}, err
	}
	token, hash := generateResetToken()
	expiresAt := s.clock.Now(ctx).Add(PasswordResetTokenTTL)
	workspace, err := s.store.CreateOperatorResetToken(ctx, u.ID, hash, expiresAt, func(tx *sql.Tx) error {
		return s.logCommand(ctx, tx, "password_reset_requested", u.ID, nil)
	})
	if errors.Is(err, errNoWorkspace) {
		return PasswordLink{}, fmt.Errorf("%s belongs to no workspace, so a new password would not let them sign in", u.Email)
	}
	if err != nil {
		return PasswordLink{}, err
	}
	return PasswordLink{Token: token, Email: u.Email, Workspace: workspace, ExpiresAt: expiresAt}, nil
}

// AddMember makes a person a member of a workspace, and makes the link where
// they choose a password, for `hardcount password-link --add` to print.
// workspaceID may be empty when the server has one workspace. joined is false
// for someone who was a member already. They keep their password and only get
// the link.
//
// Until the link is used, the password is a random one that nobody knows. That
// is so also for someone who was removed earlier, so their old password does
// not work again.
func (s *Service) AddMember(ctx context.Context, email, workspaceID string) (link PasswordLink, joined bool, err error) {
	address, err := domain.ValidateEmail("email", strings.ToLower(email))
	if err != nil {
		return PasswordLink{}, false, fmt.Errorf("%q is not an email address", email)
	}
	unknown, _ := generateResetToken()
	passwordHash, err := HashPassword(unknown)
	if err != nil {
		return PasswordLink{}, false, err
	}
	token, tokenHash := generateResetToken()
	expiresAt := s.clock.Now(ctx).Add(PasswordResetTokenTTL)
	added, err := s.store.AddMember(ctx, NewMember{
		Email: address, PasswordHash: passwordHash, WorkspaceID: workspaceID, TokenHash: tokenHash, ExpiresAt: expiresAt,
	}, func(tx *sql.Tx, added AddedMember) error {
		if added.Joined {
			if err := s.logCommand(ctx, tx, "member.joined", added.UserID, map[string]any{"new_account": added.NewAccount}); err != nil {
				return err
			}
		}
		return s.logCommand(ctx, tx, "password_reset_requested", added.UserID, nil)
	})
	if err != nil {
		return PasswordLink{}, false, err
	}
	return PasswordLink{Token: token, Email: address, Workspace: added.Workspace, ExpiresAt: expiresAt}, added.Joined, nil
}

// logCommand writes an audit row for a command that was run on the server.
// Nobody is signed in, so the row names no one. more is added to its metadata.
func (s *Service) logCommand(ctx context.Context, tx *sql.Tx, action, userID string, more map[string]any) error {
	meta := map[string]any{"via": "command"}
	maps.Copy(meta, more)
	if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:       action,
		ResourceType: "user",
		ResourceID:   userID,
		Metadata:     meta,
	}); err != nil {
		return fmt.Errorf("write the audit row: %w", err)
	}
	return nil
}

// CheckResetToken returns nil if a reset link still works, and the error for
// its token otherwise. It does not use the link up. The page asks before it
// shows the form.
func (s *Service) CheckResetToken(ctx context.Context, plaintext string) error {
	if plaintext == "" {
		return errs.Invalid("token", "reset token is invalid, expired, or already used")
	}
	tokenHash := hashResetToken(plaintext)
	if _, err := s.store.LookupResetToken(ctx, tokenHash); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return errs.Invalid("token", "reset token is invalid, expired, or already used")
		}
		return err
	}
	return nil
}

// ConfirmReset sets a new password from a reset link and returns the user. The
// link is checked first, so a link that no longer works gives the token's
// error even when the password is bad too.
//
// The password is checked and hashed before the transaction. A refused
// password then does not use up the link, and the slow bcrypt holds no lock.
// The transaction uses up the link, makes the user's other links stop working,
// saves the password, ends all of the user's sessions and writes the audit
// row.
func (s *Service) ConfirmReset(ctx context.Context, plaintext, newPassword string) (domain.User, error) {
	if err := s.CheckResetToken(ctx, plaintext); err != nil {
		return domain.User{}, err
	}
	hash, err := HashPassword(newPassword)
	if err != nil {
		return domain.User{}, err
	}
	u, err := s.store.ResetPassword(ctx, hashResetToken(plaintext), hash, func(tx *sql.Tx, userID string) error {
		if err := s.sessions.EndAllForUserTx(ctx, tx, userID); err != nil {
			return fmt.Errorf("end sessions: %w", err)
		}
		// Whoever had the link is the user, so the audit row names them. Its
		// address and request ID come from ctx.
		if err := s.auditLogger.LogInTx(auth.WithUserID(ctx, userID), tx, audit.Entry{
			Action:       "password_reset_completed",
			ResourceType: "user",
			ResourceID:   userID,
		}); err != nil {
			return fmt.Errorf("write the audit row: %w", err)
		}
		return nil
	})
	if errors.Is(err, errResetLinkDead) {
		return domain.User{}, errs.Invalid("token", "reset token is invalid, expired, or already used")
	}
	if err != nil {
		return domain.User{}, err
	}
	return u, nil
}

// generateResetToken returns a random token for the link and its hash for the
// database.
func generateResetToken() (string, string) {
	buf := make([]byte, 32)
	rand.Read(buf)
	plaintext := hex.EncodeToString(buf)
	return plaintext, hashResetToken(plaintext)
}

func hashResetToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}
