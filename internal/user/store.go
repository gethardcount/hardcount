package user

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// ErrResetSendCapped means that this account has had ResetSendsPerWindow reset
// emails within ResetSendWindow, so no token was made. The user is not told,
// because the answer must not say whether the address has an account.
var ErrResetSendCapped = errors.New("user: password-reset send cap reached for this account")

const (
	// An account gets at most ResetSendsPerWindow reset emails in
	// ResetSendWindow, so that nobody can flood its inbox. The limit for each
	// address (mw.LimitByAddress) is far too high for that. The rows in
	// password_reset_tokens are counted, so all servers share the count and a
	// restart keeps it.
	ResetSendsPerWindow = 3
	ResetSendWindow     = time.Hour
)

// NewMember is a person to add to a workspace, with the reset token that lets
// them choose a password. An empty WorkspaceID means the server's only
// workspace.
type NewMember struct {
	Email        string
	PasswordHash string
	WorkspaceID  string
	TokenHash    string
	ExpiresAt    time.Time
}

// AddedMember is what AddMember did.
type AddedMember struct {
	UserID     string
	Workspace  string
	Joined     bool
	NewAccount bool
}

// Store keeps users, their memberships and their password-reset tokens
// (ADR-011).
//
// Several methods take a function, then. It runs last, in the same
// transaction, which is ready for an audit row in the user's workspace. It
// must not commit or roll back. If it returns an error, nothing is saved and
// the method returns that error.
type Store interface {
	// GetByEmail returns the user with this email, in any case, or
	// errs.ErrNotFound.
	GetByEmail(ctx context.Context, email string) (domain.User, error)

	// GetByID returns a user.
	GetByID(ctx context.Context, id string) (domain.User, error)

	// SignIn saves at as the time of the user's last sign-in, calls then with
	// the first workspace they joined, and returns that workspace. It changes
	// nothing and returns errPasswordChanged if the password hash is no longer
	// verifiedHash, and errNoWorkspace for a user without a workspace.
	SignIn(ctx context.Context, userID, verifiedHash string, at time.Time, then func(tx *sql.Tx, tenantID string) error) (tenantID string, err error)

	// TenantsForUser returns the user's memberships, the first joined first.
	TenantsForUser(ctx context.Context, userID string) ([]domain.UserTenant, error)

	// CreateResetToken saves a reset token by its hash. If the account has had
	// too many emails, it saves nothing and returns ErrResetSendCapped.
	CreateResetToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time) (domain.PasswordResetToken, error)

	// CreateOperatorResetToken is CreateResetToken without the limit on
	// emails. It returns the name of the user's workspace. For a user without
	// one it saves nothing and returns errNoWorkspace.
	CreateOperatorResetToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time, then func(tx *sql.Tx) error) (workspace string, err error)

	// AddMember makes a person a member of a workspace and saves a reset token
	// for them. A new account, or one without a workspace, gets
	// in.PasswordHash. A member already keeps their password and gets only the
	// token.
	//
	// It refuses, and saves nothing, for a member of another workspace, an
	// unknown in.WorkspaceID, or an empty one when the server has several
	// workspaces.
	AddMember(ctx context.Context, in NewMember, then func(tx *sql.Tx, added AddedMember) error) (AddedMember, error)

	// ResetPassword uses up a token, makes the user's other tokens stop
	// working and saves passwordHash. It changes nothing and returns
	// errResetLinkDead for a token that is unknown, expired or used, or a user
	// without a workspace.
	ResetPassword(ctx context.Context, tokenHash, passwordHash string, then func(tx *sql.Tx, userID string) error) (domain.User, error)

	// LookupResetToken returns the token's user if ResetPassword would accept
	// it, and errs.ErrNotFound otherwise. It changes nothing.
	LookupResetToken(ctx context.Context, tokenHash string) (string, error)
}
