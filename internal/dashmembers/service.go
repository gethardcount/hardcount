package dashmembers

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/errs"
)

// SessionEnder ends a user's sessions in one workspace, in the caller's
// transaction. *session.Service implements it.
type SessionEnder interface {
	EndForMemberTx(ctx context.Context, tx *sql.Tx, userID, tenantID string) error
}

// AuditTxLogger writes an audit row in the caller's transaction. *audit.Logger
// implements it.
type AuditTxLogger interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

type Service struct {
	store       *PostgresStore
	sessions    SessionEnder
	auditLogger AuditTxLogger
}

// NewService returns a Service.
func NewService(store *PostgresStore, sessions SessionEnder, auditLogger AuditTxLogger) *Service {
	return &Service{store: store, sessions: sessions, auditLogger: auditLogger}
}

// List returns the tenant's members.
func (s *Service) List(ctx context.Context, tenantID string) ([]Member, error) {
	return s.store.ListMembers(ctx, tenantID)
}

// RemoveMember removes a user from the workspace, ends their sessions in it in
// both modes, and writes the audit row, all in one transaction. Their sessions
// in other workspaces stay. PostgresStore.RemoveMember says what it refuses.
func (s *Service) RemoveMember(ctx context.Context, tenantID, actorUserID, targetUserID string) error {
	if targetUserID == "" {
		return errs.Required("user_id")
	}
	return s.store.RemoveMember(ctx, tenantID, actorUserID, targetUserID, func(tx *sql.Tx) error {
		if err := s.sessions.EndForMemberTx(ctx, tx, targetUserID, tenantID); err != nil {
			return fmt.Errorf("end sessions: %w", err)
		}
		// The user who did it, the address and the request ID are in ctx.
		if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:       "member.removed",
			ResourceType: "user",
			ResourceID:   targetUserID,
		}); err != nil {
			return fmt.Errorf("write the audit row: %w", err)
		}
		return nil
	})
}
