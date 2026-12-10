package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// storedFlag is a usage row's stored billing_status and plan_id.
type storedFlag struct{ status, planID string }

// storedFlags reads the stored billing_status and plan_id of the tenant's
// usage rows, by idempotency key.
func (r *lagRig) storedFlags() map[string]storedFlag {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT idempotency_key, billing_status, COALESCE(plan_id, '')
		FROM usage_events WHERE tenant_id = $1`, r.tenantID)
	if err != nil {
		r.t.Fatalf("read stored flags: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]storedFlag{}
	for rows.Next() {
		var key string
		var f storedFlag
		if err := rows.Scan(&key, &f.status, &f.planID); err != nil {
			r.t.Fatalf("scan stored flag: %v", err)
		}
		out[key] = f
	}
	return out
}

// TestBillingStatus_StoredWithTheRow: each of the four doors stores the
// billing_status it answers with the row, and for no_price and not_on_plan
// the plan whose time holds it (Home's list reads both). A replay of a
// flagged key answers the stored status.
//
// The plan prices calls for model a only and has no price on tokens. The
// LiteLLM call and the held release write tokens rows.
//
// Mutation: drop the flag before the insert at any door → its rows are
// stored with an empty status. Store the plan for every status → the
// after_close and outside_subscription rows carry one.
func TestBillingStatus_StoredWithTheRow(t *testing.T) {
	r := newLagRigBare(t, 0, WithInvoiceGrace(e2eGrace))
	r.newMeter("tokens")
	plan := r.planPricing("plan_a_only", map[string]any{"meter_id": r.meterID, "dimension_match": map[string]any{"model": "a"}})
	r.newSub(plan, lagP0)
	r.must(http.MethodPost, "/v1/customers", lagP0, map[string]any{
		"external_id": "no_sub_cust", "display_name": "No subscription", "email": "nosub@example.test",
	}, http.StatusCreated)
	at := lagP0.AddDate(0, 0, 4)
	a, b := map[string]any{"model": "a"}, map[string]any{"model": "b"}

	// The single and backfill doors.
	wantStatus(t, "single, no price", r.postLabelled("calls", "s-no-price", at, at, 1, b), "no_price")
	wantStatus(t, "single, priced", r.postLabelled("calls", "s-priced", at, at, 1, a), "")
	out := r.postEvent("/v1/usage-events/backfill", "tokens", "bf-not-on-plan", at, at.Add(time.Hour), 1, http.StatusCreated)
	wantStatus(t, "backfill, meter not on the plan", out, "not_on_plan")

	// The batch door.
	noSub := r.labelled("calls", "b-outside", at, 1, a)
	noSub["external_customer_id"] = "no_sub_cust"
	batch := []map[string]any{r.labelled("calls", "b-no-price", at, 1, b), noSub}
	if code, out, _ := r.doH(http.MethodPost, "/v1/usage-events/batch", at, batch); code != http.StatusCreated ||
		count(out, "no_price") != 1 || count(out, "outside_subscription") != 1 {
		t.Fatalf("batch: %d %v, want 201 with no_price 1 and outside_subscription 1", code, out)
	}

	// The LiteLLM door, and a held release, write tokens rows.
	out = r.must(http.MethodPost, "/v1/integrations/litellm/spend", at, litellmCall("llm", r.custExt, at, 10, 5), http.StatusOK)
	if count(out, "not_on_plan") != 2 {
		t.Fatalf("LiteLLM call = %v, want not_on_plan 2", out)
	}
	if out := r.heldRelease(at, at.Add(time.Hour)); count(out, "not_on_plan") != 2 {
		t.Fatalf("held release = %v, want not_on_plan 2", out)
	}

	// after_close, once April is invoiced.
	r.run(lagB.Add(2 * time.Hour))
	out = r.postLabelled("calls", "s-after-close", at, lagB.Add(3*time.Hour), 1, a)
	wantStatus(t, "single, after April's invoice", out, "after_close")

	want := map[string]storedFlag{
		"s-no-price":     {"no_price", plan},
		"s-priced":       {"", ""},
		"bf-not-on-plan": {"not_on_plan", plan},
		"b-no-price":     {"no_price", plan},
		"b-outside":      {"outside_subscription", ""},
		"s-after-close":  {"after_close", ""},
	}
	got := r.storedFlags()
	llm := 0
	for key, f := range got {
		if strings.HasPrefix(key, "llm") || strings.HasPrefix(key, "held-") {
			llm++
			want[key] = storedFlag{"not_on_plan", plan}
		}
		if f != want[key] {
			t.Errorf("stored %s = %+v, want %+v", key, f, want[key])
		}
	}
	if llm != 4 || len(got) != len(want) {
		t.Errorf("stored %d rows, %d of them LiteLLM or released; want %d and 4", len(got), llm, len(want))
	}

	// A replay answers the stored status.
	code, body, _ := r.doH(http.MethodPost, "/v1/usage-events", lagB.Add(4*time.Hour), r.labelled("calls", "s-no-price", at, 1, b))
	if code != http.StatusOK {
		t.Fatalf("replay: %d %v, want 200", code, body)
	}
	wantStatus(t, "replay of a no_price event", body, "no_price")
}
