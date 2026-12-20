package creditnote

import (
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// TestIssue_RecordsTruePendingRefundStatus locks the core fix: when Stripe
// returns the refund sent after an issue as `pending` (async settlement), the
// issue must record `pending`, NOT a blanket `succeeded`. A blanket succeeded is the
// false-success bug — a pending refund can still flip to failed later.
func TestIssue_RecordsTruePendingRefundStatus(t *testing.T) {
	t.Parallel()
	svc, store, _, refunder := setupRefundSvc(t)
	refunder.returnStatus = domain.RefundPending // Stripe: async, still settling

	cn := issueFullRefund(t, svc)
	if cn.RefundStatus != domain.RefundPending {
		t.Errorf("refund_status: got %q, want pending (must record Stripe's true status, not blanket succeeded)", cn.RefundStatus)
	}
	if store.notes[cn.ID].RefundStatus != domain.RefundPending {
		t.Errorf("persisted refund_status: got %q, want pending", store.notes[cn.ID].RefundStatus)
	}
}
