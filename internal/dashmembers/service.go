package dashmembers

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/errs"
)

// SessionEnder ends the member's sessions in one workspace on the caller's
// transaction (a session row pins (user, tenant)). *session.Service
// satisfies it.
type SessionEnder interface {
	EndForMemberTx(ctx context.Context, tx *sql.Tx, userID, tenantID string) error
}

// AuditTxWriter writes an audit row on the caller's transaction.
// *audit.Logger satisfies it.
type AuditTxWriter interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

type Service struct {
	store    *PostgresStore
	sessions SessionEnder
	audit    AuditTxWriter
}

// NewService returns a Service.
func NewService(store *PostgresStore, sessions SessionEnder, auditor AuditTxWriter) *Service {
	return &Service{store: store, sessions: sessions, audit: auditor}
}

// List returns the tenant's members.
func (s *Service) List(ctx context.Context, tenantID string) ([]Member, error) {
	return s.store.ListMembers(ctx, tenantID)
}

// RemoveMember removes a user from the workspace. In one transaction it
// deletes the membership, ends the user's sessions in this workspace (both
// modes), and writes the member.removed audit row. If any step fails, nothing
// changes. The user's sessions in other workspaces are not touched.
//
// The store refuses a caller who removes themselves or is not a member
// (PostgresStore.RemoveMember), so a workspace always keeps one.
func (s *Service) RemoveMember(ctx context.Context, tenantID, actorUserID, targetUserID string) error {
	if targetUserID == "" {
		return errs.Required("user_id")
	}
	return s.store.RemoveMember(ctx, tenantID, actorUserID, targetUserID, func(tx *sql.Tx) error {
		if err := s.sessions.EndForMemberTx(ctx, tx, targetUserID, tenantID); err != nil {
			return fmt.Errorf("end sessions: %w", err)
		}
		// The actor, the client address and the request id are already on
		// ctx (the session middleware and the root middlewares put them
		// there).
		if err := s.audit.LogInTx(ctx, tx, audit.Entry{
			Action:       "member.removed",
			ResourceType: "user",
			ResourceID:   targetUserID,
		}); err != nil {
			return fmt.Errorf("write the audit row: %w", err)
		}
		return nil
	})
}
