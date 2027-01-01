// Package dashmembers lists a workspace's members and removes one. A person is
// added on the server, with `hardcount password-link --add` (internal/user).
// Every member may do everything; a role is stored but not checked (ADR-081).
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

// Member is one member of a workspace.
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

// RemoveMember removes a member from the workspace and then calls then, in one
// transaction. then writes the audit row; it must not commit or roll back. If
// it fails, nothing is changed.
//
// The caller must be a member (403) and cannot remove themselves (409). A
// userID that is not a member is errs.ErrNotFound.
//
// Two members who remove each other at the same moment can leave the workspace
// with nobody. `hardcount password-link --add` adds one again (ADR-081).
func (s *PostgresStore) RemoveMember(ctx context.Context, tenantID, actorUserID, userID string, then func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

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

// stampForAudit sets the tenant and the mode that audit.Logger.LogInTx reads
// from the transaction, because a TxBypass has neither.
func stampForAudit(ctx context.Context, tx *sql.Tx, tenantID string) error {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return err
	}
	setting := "off"
	if livemode {
		setting = "on"
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		return fmt.Errorf("stamp tenant: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.livemode', $1, true)`, setting); err != nil {
		return fmt.Errorf("stamp livemode: %w", err)
	}
	return nil
}
