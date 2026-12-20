package creditnote

import (
	"context"
	"database/sql"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// CreateForTest creates cn and its lines through the production create,
// CreateUnderInvoiceLockDynamicTx, on a transaction of its own. It inserts cn
// as given, with its own number: no cap check and no audit row, which the
// service's build and its caller add.
func CreateForTest(ctx context.Context, t testing.TB, s *PostgresStore, tenantID string, cn domain.CreditNote, lines ...domain.CreditNoteLineItem) domain.CreditNote {
	t.Helper()
	tx, err := s.BeginTx(ctx, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	created, err := s.CreateUnderInvoiceLockDynamicTx(ctx, tx, tenantID, cn.InvoiceID, givenNumber(cn.CreditNoteNumber),
		func([]domain.CreditNote) (domain.CreditNote, []domain.CreditNoteLineItem, error) {
			return cn, lines, nil
		})
	if err != nil {
		t.Fatalf("create credit note %s: %v", cn.CreditNoteNumber, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit credit note %s: %v", cn.CreditNoteNumber, err)
	}
	return created
}

// givenNumber numbers a note with the number its test gave it.
type givenNumber string

func (n givenNumber) NextCreditNoteNumberTx(context.Context, *sql.Tx, string) (string, error) {
	return string(n), nil
}

// TransitionForTest moves a note from `from` to `to` on a transaction of its
// own (TransitionStatusTx), as an issue does, and reports whether it won.
func TransitionForTest(ctx context.Context, s *PostgresStore, tenantID, id string, from, to domain.CreditNoteStatus) (bool, error) {
	tx, err := s.BeginTx(ctx, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	won, err := s.TransitionStatusTx(ctx, tx, tenantID, id, from, to, true)
	if err != nil {
		return false, err
	}
	return won, tx.Commit()
}
