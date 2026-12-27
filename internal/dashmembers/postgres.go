// Package dashmembers lists a workspace's members and removes one. A person is
// added on the server, with `hardcount password-link --add` (internal/user).
// There is no RBAC (ADR-081): every member has the owner's permissions, and
// role is recorded, not enforced.
package dashmembers

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// PostgresStore reads and deletes memberships. Its queries run under TxBypass,
// like the other auth tables' (users, sessions), and each one filters by
// tenant_id itself.
type PostgresStore struct {
	db *postgres.DB
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

// Member is one (user, tenant) membership row for the members list.
type Member struct {
	UserID string
	Email  string
	Role   string
	// JoinedAt is when the user joined this tenant, not when their account
	// was created.
	JoinedAt time.Time
}

// ListMembers returns the tenant's members, the earliest to join first.
func (s *PostgresStore) ListMembers(ctx context.Context, tenantID string) ([]Member, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT ut.user_id, u.email::text, ut.role, ut.created_at
		FROM user_tenants ut
		JOIN users u ON u.id = ut.user_id
		WHERE ut.tenant_id = $1
		ORDER BY ut.created_at ASC, ut.user_id ASC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []Member
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.UserID, &m.Email, &m.Role, &m.JoinedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// RemoveMember removes a member from the workspace in one bypass transaction.
// It deletes the (user, tenant) membership, stamps the transaction for an
// audit row (stampForAudit), and calls then last. then must not commit or roll
// back; an error it returns rolls everything back and is returned.
//
// The caller must be a member (403) and not the one removed (409), so the
// caller is a member who stays and a workspace is never left with none. A
// userID that is not a member is errs.ErrNotFound. Nothing changes in any of
// the three cases.
func (s *PostgresStore) RemoveMember(ctx context.Context, tenantID, actorUserID, userID string, then func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// One removal at a time per tenant, held to commit. Of two members who
	// remove each other at once, the second starts after the first commits and
	// is refused below: its caller is no longer a member. The session
	// middleware's own check ran before this lock, so it cannot see that.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"user_tenants:"+tenantID); err != nil {
		return fmt.Errorf("acquire membership lock: %w", err)
	}
	var callerIsMember bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM user_tenants WHERE tenant_id = $1 AND user_id = $2)`,
		tenantID, actorUserID).Scan(&callerIsMember); err != nil {
		return fmt.Errorf("check the caller's membership: %w", err)
	}
	if !callerIsMember {
		return errs.Forbidden("you are no longer a member of this workspace")
	}
	if actorUserID == userID {
		return errs.InvalidState("you cannot remove yourself — another member must remove you")
	}
	res, err := tx.ExecContext(ctx, `
		DELETE FROM user_tenants
		WHERE tenant_id = $1 AND user_id = $2`,
		tenantID, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errs.ErrNotFound
	}

	if err := stampForAudit(ctx, tx, tenantID); err != nil {
		return err
	}
	if err := then(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// stampForAudit sets what audit.Logger.LogInTx reads on a bypass
// transaction: the row's tenant from app.tenant_id, and its mode from
// app.livemode, which takes the request's mode (postgres.Livemode).
func stampForAudit(ctx context.Context, tx *sql.Tx, tenantID string) error {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return err
	}
	livemode := "off"
	if live {
		livemode = "on"
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		return fmt.Errorf("stamp tenant: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.livemode', $1, true)`, livemode); err != nil {
		return fmt.Errorf("stamp livemode: %w", err)
	}
	return nil
}
