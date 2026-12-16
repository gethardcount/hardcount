package api

import (
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// TestWebhook_CardOfAnotherCustomer_NotAttached: a Stripe object made outside
// Hardcount can carry Hardcount's metadata naming one customer for a card
// another customer owns. Here both webhooks name customer "named" for the
// card saved under customer "owner": a SetupIntent and a hosted-page Checkout
// session, each on the owner's Stripe customer. Each is acknowledged, and no
// card row of either customer changes, so "named" keeps its default card.
func TestWebhook_CardOfAnotherCustomer_NotAttached(t *testing.T) {
	r := newHardDeclineRig(t, "Card Of Another Customer")
	owner := r.customerWithCard("owner", "pm_owner")
	named := r.customerWithCard("named", "pm_named")
	before := r.cardRows(owner, named)

	r.setupIntentSucceeded("evt_other_setup", "cus_stripe_owner", "pm_owner",
		map[string]string{"hardcount_customer_id": named, "hardcount_tenant_id": r.tenantID})
	if after := r.cardRows(owner, named); after != before {
		t.Errorf("setup_intent.succeeded changed card rows:\nbefore:\n%s\nafter:\n%s", before, after)
	}

	r.hostedPayCompleted("evt_other_checkout", named, "cus_stripe_owner", "pm_owner")
	if after := r.cardRows(owner, named); after != before {
		t.Errorf("checkout.session.completed changed card rows:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// cardRows lists the two customers' payment_methods rows, removed ones too,
// one line each with its owner, default flag and last write time.
func (r *hardDeclineRig) cardRows(a, b string) string {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var rows string
	if err := tx.QueryRowContext(r.ctx, `
		SELECT string_agg(format('%s %s default=%s removed=%s updated=%s',
			customer_id, stripe_payment_method_id, is_default, detached_at IS NOT NULL, updated_at), E'\n' ORDER BY id)
		FROM payment_methods WHERE customer_id IN ($1, $2)`, a, b).Scan(&rows); err != nil {
		r.t.Fatalf("read card rows: %v", err)
	}
	return rows
}
