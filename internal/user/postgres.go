package user

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// PostgresStore implements Store. It works across tenants (TxBypass), because
// a user is not part of one: the user signs in first, and that gives the
// tenant.
type PostgresStore struct {
	db *postgres.DB
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

const userCols = `id, email::text, password_hash, created_at, last_login_at`

func scanUser(row *sql.Row) (domain.User, error) {
	var u domain.User
	err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.CreatedAt, &u.LastLoginAt)
	return u, err
}

// ErrEmailTaken means that the email already has an account.
var ErrEmailTaken = errs.AlreadyExists("email", "an account with this email already exists")

func (s *PostgresStore) GetByEmail(ctx context.Context, email string) (domain.User, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return domain.User{}, err
	}
	defer postgres.Rollback(tx)

	row := tx.QueryRowContext(ctx,
		`SELECT `+userCols+` FROM users WHERE email = $1`, strings.TrimSpace(email))
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.User{}, errs.ErrNotFound
	}
	return u, err
}

func (s *PostgresStore) GetByID(ctx context.Context, id string) (domain.User, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return domain.User{}, err
	}
	defer postgres.Rollback(tx)

	row := tx.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = $1`, id)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.User{}, errs.ErrNotFound
	}
	return u, err
}

// errPasswordChanged means that the password changed, or the user was deleted,
// after the password was checked. It is answered as a wrong password.
var errPasswordChanged = errors.New("user: the password changed after it was verified")

// errNoWorkspace means that the user belongs to no workspace, and so cannot
// sign in.
var errNoWorkspace = errors.New("user: the user belongs to no workspace")

// SignIn implements Store.
//
// It locks two rows, so that what it checked is still true when it commits:
//
//   - The user's row. A password reset changes it, so SignIn waits for a reset
//     and then sees the new password. The lock is FOR UPDATE because SignIn
//     updates the row too. With FOR SHARE, two sign-ins at once would
//     deadlock.
//   - The membership row, which removing a member deletes. If the removal
//     comes first, SignIn finds no membership, or the user's next one. If
//     SignIn comes first, the removal then ends the new session. The lock is
//     FOR KEY SHARE, so that other sign-ins do not wait.
func (s *PostgresStore) SignIn(ctx context.Context, userID, verifiedHash string, at time.Time, then func(tx *sql.Tx, tenantID string) error) (string, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return "", err
	}
	defer postgres.Rollback(tx)

	var hash string
	err = tx.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errPasswordChanged
	}
	if err != nil {
		return "", fmt.Errorf("lock user: %w", err)
	}
	if hash != verifiedHash {
		return "", errPasswordChanged
	}

	var tenantID string
	err = tx.QueryRowContext(ctx, `
		SELECT tenant_id FROM user_tenants WHERE user_id = $1
		ORDER BY created_at ASC, tenant_id ASC
		LIMIT 1
		FOR KEY SHARE
	`, userID).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNoWorkspace
	}
	if err != nil {
		return "", fmt.Errorf("find workspace: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `UPDATE users SET last_login_at = $1 WHERE id = $2`, at, userID); err != nil {
		return "", fmt.Errorf("stamp last sign-in: %w", err)
	}

	// LogInTx takes the tenant and the mode from these settings. A row about an
	// account is always in test mode.
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		return "", fmt.Errorf("stamp tenant: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.livemode', 'off', true)`); err != nil {
		return "", fmt.Errorf("stamp livemode: %w", err)
	}

	if err := then(tx, tenantID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return tenantID, nil
}

// CreateInTx creates a user and makes them a member of the tenant, in the
// caller's transaction. Creating a workspace uses it, so that the owner is
// saved together with the workspace (tenant.RunBootstrap, ADR-073).
// passwordHash comes from HashPassword.
func (s *PostgresStore) CreateInTx(ctx context.Context, tx *sql.Tx, email, passwordHash, tenantID, role string) (domain.User, error) {
	row := tx.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash)
		VALUES ($1, $2)
		RETURNING `+userCols, strings.TrimSpace(email), passwordHash)
	u, err := scanUser(row)
	if err != nil {
		if postgres.IsUniqueViolation(err) {
			return domain.User{}, ErrEmailTaken
		}
		return domain.User{}, fmt.Errorf("create user: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_tenants (user_id, tenant_id, role)
		VALUES ($1, $2, $3)
	`, u.ID, tenantID, role); err != nil {
		return domain.User{}, fmt.Errorf("attach tenant: %w", err)
	}
	return u, nil
}

// AddMember implements Store.
func (s *PostgresStore) AddMember(ctx context.Context, in NewMember, then func(tx *sql.Tx, added AddedMember) error) (AddedMember, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return AddedMember{}, err
	}
	defer postgres.Rollback(tx)
	workspaceID, err := workspaceToJoin(ctx, tx, in.WorkspaceID)
	if err != nil {
		return AddedMember{}, err
	}

	// Lock the user's row, so that two calls at once cannot put one account in
	// two workspaces.
	var added AddedMember
	err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE email = $1 FOR UPDATE`, in.Email).Scan(&added.UserID)
	if errors.Is(err, sql.ErrNoRows) {
		u, err := s.CreateInTx(ctx, tx, in.Email, in.PasswordHash, workspaceID, memberRole)
		if err != nil {
			return AddedMember{}, err
		}
		added = AddedMember{UserID: u.ID, Joined: true, NewAccount: true}
	} else if err != nil {
		return AddedMember{}, fmt.Errorf("lock user: %w", err)
	} else if added.Joined, err = joinWorkspace(ctx, tx, added.UserID, workspaceID, in); err != nil {
		return AddedMember{}, err
	}

	if added.Workspace, err = insertOperatorToken(ctx, tx, added.UserID, in.TokenHash, in.ExpiresAt); err != nil {
		return AddedMember{}, err
	}
	if err := then(tx, added); err != nil {
		return AddedMember{}, err
	}
	return added, tx.Commit()
}

// memberRole is the role of a person who is added. The first user is the
// owner. Nothing checks the role (ADR-081).
const memberRole = "member"

// workspaceToJoin returns id if there is such a workspace. Without an id it
// returns the server's only workspace. If there are several, the error lists
// them.
func workspaceToJoin(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, name FROM tenants WHERE $1 IN ('', id) ORDER BY created_at, id`, id)
	if err != nil {
		return "", fmt.Errorf("find the workspace: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids, lines []string
	for rows.Next() {
		var tenantID, name string
		if err := rows.Scan(&tenantID, &name); err != nil {
			return "", fmt.Errorf("find the workspace: %w", err)
		}
		ids, lines = append(ids, tenantID), append(lines, "  "+tenantID+"  "+name)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("find the workspace: %w", err)
	}
	switch {
	case len(ids) == 1:
		return ids[0], nil
	case len(ids) > 1:
		return "", fmt.Errorf("this server has several workspaces; choose one with --workspace ID:\n%s", strings.Join(lines, "\n"))
	case id != "":
		return "", fmt.Errorf("no workspace has the id %s", id)
	default:
		return "", errors.New("this server has no workspace yet; set it up first")
	}
}

// joinWorkspace makes an existing account a member and reports whether it did.
// Someone who is a member already stays as they are. A member of another
// workspace is refused, because an email signs in to only one (ADR-081).
//
// An account without a workspace belongs to someone who was removed. It gets
// the new password hash and its old reset links stop working, so that neither
// opens the account again.
func joinWorkspace(ctx context.Context, tx *sql.Tx, userID, workspaceID string, in NewMember) (bool, error) {
	var here, elsewhere bool
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(bool_or(tenant_id = $2), false), COALESCE(bool_or(tenant_id <> $2), false)
		FROM user_tenants WHERE user_id = $1`, userID, workspaceID).Scan(&here, &elsewhere); err != nil {
		return false, fmt.Errorf("read the memberships: %w", err)
	}
	if here {
		return false, nil
	}
	if elsewhere {
		return false, fmt.Errorf("%s belongs to another workspace on this server, and an email can belong to only one; use a different email", in.Email)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = $1 WHERE id = $2`, in.PasswordHash, userID); err != nil {
		return false, fmt.Errorf("replace the old password: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE password_reset_tokens SET used_at = now() WHERE user_id = $1 AND used_at IS NULL`, userID); err != nil {
		return false, fmt.Errorf("end the old reset links: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_tenants (user_id, tenant_id, role) VALUES ($1, $2, $3)`,
		userID, workspaceID, memberRole); err != nil {
		return false, fmt.Errorf("join the workspace: %w", err)
	}
	return true, nil
}

func (s *PostgresStore) TenantsForUser(ctx context.Context, userID string) ([]domain.UserTenant, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// The first one joined comes first. An account from before ADR-081 can
	// have several, and signs in to that one.
	rows, err := tx.QueryContext(ctx,
		`SELECT user_id, tenant_id, role FROM user_tenants WHERE user_id = $1
		 ORDER BY created_at ASC, tenant_id ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []domain.UserTenant
	for rows.Next() {
		var ut domain.UserTenant
		if err := rows.Scan(&ut.UserID, &ut.TenantID, &ut.Role); err != nil {
			return nil, err
		}
		out = append(out, ut)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CreateResetToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time) (domain.PasswordResetToken, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return domain.PasswordResetToken{}, err
	}
	defer postgres.Rollback(tx)

	// Lock the user's row before counting the emails sent. Otherwise two
	// requests at once could both count 2 and both send. The count is in the
	// database, so all servers share it.
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, userID); err != nil {
		return domain.PasswordResetToken{}, fmt.Errorf("lock user for reset cap: %w", err)
	}
	var sent int
	if err := tx.QueryRowContext(ctx, `
		SELECT count(*) FROM password_reset_tokens
		WHERE user_id = $1 AND created_at > now() - $2::interval
	`, userID, ResetSendWindow.String()).Scan(&sent); err != nil {
		return domain.PasswordResetToken{}, fmt.Errorf("count recent reset tokens: %w", err)
	}
	if sent >= ResetSendsPerWindow {
		return domain.PasswordResetToken{}, ErrResetSendCapped
	}

	var t domain.PasswordResetToken
	row := tx.QueryRowContext(ctx, `
		INSERT INTO password_reset_tokens (user_id, token_hash, expires_at)
		VALUES ($1, $2, $3)
		RETURNING id, user_id, token_hash, expires_at, used_at, created_at
	`, userID, tokenHash, expiresAt)
	err = row.Scan(&t.ID, &t.UserID, &t.TokenHash, &t.ExpiresAt, &t.UsedAt, &t.CreatedAt)
	if err != nil {
		return domain.PasswordResetToken{}, fmt.Errorf("create reset token: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return domain.PasswordResetToken{}, err
	}
	return t, nil
}

// CreateOperatorResetToken implements Store.
func (s *PostgresStore) CreateOperatorResetToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time, then func(tx *sql.Tx) error) (string, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return "", err
	}
	defer postgres.Rollback(tx)
	workspace, err := insertOperatorToken(ctx, tx, userID, tokenHash, expiresAt)
	if err != nil {
		return "", err
	}
	if err := then(tx); err != nil {
		return "", err
	}
	return workspace, tx.Commit()
}

// insertOperatorToken saves a reset token without the limit on emails, and
// prepares tx for its audit rows (stampAccountAudit). It returns the name of
// the user's workspace, or errNoWorkspace.
func insertOperatorToken(ctx context.Context, tx *sql.Tx, userID, tokenHash string, expiresAt time.Time) (string, error) {
	workspace, err := stampAccountAudit(ctx, tx, userID)
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO password_reset_tokens (user_id, token_hash, expires_at)
		VALUES ($1, $2, $3)
	`, userID, tokenHash, expiresAt); err != nil {
		return "", fmt.Errorf("create reset token: %w", err)
	}
	return workspace, nil
}

// stampAccountAudit prepares tx for an audit row about an account:
// audit.Logger.LogInTx takes the tenant and the mode from the settings made
// here. The tenant is the workspace that the user signs in to, and the mode is
// test. It returns the workspace's name, or errNoWorkspace.
func stampAccountAudit(ctx context.Context, tx *sql.Tx, userID string) (string, error) {
	var tenantID, name string
	err := tx.QueryRowContext(ctx, `
		SELECT t.id, t.name FROM user_tenants ut JOIN tenants t ON t.id = ut.tenant_id
		WHERE ut.user_id = $1
		ORDER BY ut.created_at ASC, ut.tenant_id ASC
		LIMIT 1
	`, userID).Scan(&tenantID, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNoWorkspace
	}
	if err != nil {
		return "", fmt.Errorf("find workspace: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true), set_config('app.livemode', 'off', true)`, tenantID); err != nil {
		return "", fmt.Errorf("stamp workspace: %w", err)
	}
	return name, nil
}

// errResetLinkDead means that a reset link does not work: its token is
// unknown, expired or used, or its user has no workspace.
var errResetLinkDead = errors.New("user: reset link cannot be used")

// ResetPassword implements Store. A user without a workspace is refused,
// because they could not sign in and the audit row would have no tenant.
func (s *PostgresStore) ResetPassword(ctx context.Context, tokenHash, passwordHash string, then func(tx *sql.Tx, userID string) error) (domain.User, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return domain.User{}, err
	}
	defer postgres.Rollback(tx)

	// The condition lets a token be used only once. Of two requests at once,
	// one finds it used.
	var userID string
	err = tx.QueryRowContext(ctx, `
		UPDATE password_reset_tokens
		SET used_at = now()
		WHERE token_hash = $1
		  AND used_at IS NULL
		  AND expires_at > now()
		RETURNING user_id
	`, tokenHash).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.User{}, errResetLinkDead
	}
	if err != nil {
		return domain.User{}, fmt.Errorf("spend reset token: %w", err)
	}

	// Make the user's other links stop working. Someone else may have one,
	// from an old mailbox or a forwarded email.
	if _, err := tx.ExecContext(ctx, `
		UPDATE password_reset_tokens
		SET used_at = now()
		WHERE user_id = $1
		  AND token_hash <> $2
		  AND used_at IS NULL
	`, userID, tokenHash); err != nil {
		return domain.User{}, fmt.Errorf("void other reset tokens: %w", err)
	}

	u, err := scanUser(tx.QueryRowContext(ctx, `
		UPDATE users SET password_hash = $1 WHERE id = $2
		RETURNING `+userCols, passwordHash, userID))
	if err != nil {
		return domain.User{}, fmt.Errorf("set password: %w", err)
	}

	if _, err := stampAccountAudit(ctx, tx, userID); errors.Is(err, errNoWorkspace) {
		return domain.User{}, errResetLinkDead
	} else if err != nil {
		return domain.User{}, err
	}

	if err := then(tx, userID); err != nil {
		return domain.User{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.User{}, err
	}
	return u, nil
}

// LookupResetToken implements Store.
func (s *PostgresStore) LookupResetToken(ctx context.Context, tokenHash string) (string, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return "", err
	}
	defer postgres.Rollback(tx)
	var userID string
	row := tx.QueryRowContext(ctx, `
		SELECT t.user_id FROM password_reset_tokens t
		WHERE t.token_hash = $1
		  AND t.used_at IS NULL
		  AND t.expires_at > now()
		  AND EXISTS (SELECT 1 FROM user_tenants ut WHERE ut.user_id = t.user_id)
	`, tokenHash)
	if err := row.Scan(&userID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", errs.ErrNotFound
		}
		return "", err
	}
	return userID, nil
}
