package user

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// Store is the persistence boundary for user accounts, the user↔tenant
// join, and password reset tokens. ADR-011.
// ErrResetSendCapped means this account has already been sent
// ResetSendsPerWindow reset links inside ResetSendWindow, so no token was
// issued. It is not an error the caller surfaces: the endpoint's response is
// fixed either way (the fixed body is the account-enumeration defence).
var ErrResetSendCapped = errors.New("user: password-reset send cap reached for this account")

const (
	// One account is sent at most ResetSendsPerWindow password-reset emails
	// in any ResetSendWindow, so nobody can flood its inbox. The limit on
	// requests per address (mw.LimitByAddress) is far too high to stop that.
	//
	// The count is the account's rows in password_reset_tokens, so every copy
	// of the server shares it and a restart keeps it.
	ResetSendsPerWindow = 3
	ResetSendWindow     = time.Hour
)

// NewMember is a person to add to a workspace, with the reset token that lets
// them choose a password. An empty WorkspaceID means the server's only one.
type NewMember struct {
	Email        string
	PasswordHash string
	WorkspaceID  string
	TokenHash    string
	ExpiresAt    time.Time
}

// AddedMember is what AddMember did: who the person is, the name of the
// workspace they sign in to, whether they joined it now, and whether their
// account is new.
type AddedMember struct {
	UserID     string
	Workspace  string
	Joined     bool
	NewAccount bool
}

type Store interface {
	// GetByEmail loads the user with the given email (case-insensitive
	// via citext). Returns errs.ErrNotFound when no row matches.
	GetByEmail(ctx context.Context, email string) (domain.User, error)

	// GetByID loads the user by id.
	GetByID(ctx context.Context, id string) (domain.User, error)

	// SignIn locks the user's row, checks that its password hash is still
	// verifiedHash, locks the user's first-joined membership, writes at as
	// last_login_at and stamps the transaction for an audit row in that
	// workspace. then runs last, on the same transaction, with the
	// workspace. It must not commit or roll back tx; an error it returns
	// rolls the whole sign-in back and is returned. Returns
	// errPasswordChanged when the hash is no longer verifiedHash, and
	// errNoWorkspace when the user belongs to no workspace, and changes
	// nothing in both cases.
	SignIn(ctx context.Context, userID, verifiedHash string, at time.Time, then func(tx *sql.Tx, tenantID string) error) (tenantID string, err error)

	// TenantsForUser returns the tenant memberships for a user. v1 has
	// 1:1 user:tenant; the shape supports growth.
	TenantsForUser(ctx context.Context, userID string) ([]domain.UserTenant, error)

	// CreateResetToken enforces the per-account send cap and inserts a row
	// whose token_hash matches the caller-provided hash. Plaintext token
	// never enters the DB. Over the cap it returns ErrResetSendCapped and
	// writes nothing; the caller sends no email and answers with the same
	// fixed generic body.
	CreateResetToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time) (domain.PasswordResetToken, error)

	// CreateOperatorResetToken inserts a reset token for the user, as
	// CreateResetToken does but with no send cap, and stamps the transaction
	// for an audit row in the user's first-joined workspace, whose name it
	// returns. then runs last, on the same transaction. It must not commit or
	// roll back tx; an error it returns undoes the token and is returned.
	// Returns errNoWorkspace, and writes nothing, for a user with no
	// workspace.
	CreateOperatorResetToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time, then func(tx *sql.Tx) error) (workspace string, err error)

	// AddMember makes the person with in.Email a member of a workspace and
	// inserts a reset token for them, in one transaction. A new account and
	// an account in no workspace get in.PasswordHash. A member of the
	// workspace already keeps their password and gets only the token.
	// Refused, with nothing written: a member of another workspace, an
	// unknown in.WorkspaceID, and an empty one on a server with several
	// workspaces.
	//
	// then runs last, on the same transaction, which is ready for audit rows
	// in the person's workspace. It must not commit or roll back tx; an error
	// it returns undoes everything and is returned.
	AddMember(ctx context.Context, in NewMember, then func(tx *sql.Tx, added AddedMember) error) (AddedMember, error)

	// ResetPassword spends the token whose hash is tokenHash, voids the
	// user's other tokens, sets passwordHash and stamps the transaction for
	// an audit row in the user's first-joined workspace. then runs last, on
	// the same transaction, with the token's owner. It must not commit or
	// roll back tx; an error it returns rolls the whole reset back and is
	// returned. Returns errResetLinkDead, and changes nothing, for a token
	// that is unknown, expired or used, or a user with no workspace.
	ResetPassword(ctx context.Context, tokenHash, passwordHash string, then func(tx *sql.Tx, userID string) error) (domain.User, error)

	// LookupResetToken returns the owning user_id when ResetPassword would
	// accept the token: unused, unexpired, and its user belongs to a
	// workspace. It changes nothing. Returns errs.ErrNotFound otherwise.
	LookupResetToken(ctx context.Context, tokenHash string) (string, error)
}
