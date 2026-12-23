package billing_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
)

// TestUsageBelowZero_BillsZero (#1193): corrections larger than their usage
// put a price's quantity below zero. That price bills 0, each other price
// bills in full, and the log names the meter, the quantity and the window. A
// bill with nothing else on it makes no invoice, and still closes the period
// or ends the plan.
func TestUsageBelowZero_BillsZero(t *testing.T) {
	f := newMeteredFixture(t, "Usage Below Zero")
	// A secret key's caller: only it may send corrections.
	ctx := auth.WithCaller(postgres.WithLivemode(context.Background(), false), auth.Caller{KeyID: "key_test", KeyType: auth.KeyTypeSecret})
	tokens := tokensMeter(t, ctx, f, "tokens")
	modelB := modelA(tokens.ID)
	modelB.DimensionMatch = map[string]string{"model": "b"}
	plan, _, err := f.pricingSvc.CreatePlan(ctx, f.tenantID, pricing.CreatePlanInput{
		Code: "pln_neg", Name: "Neg", Currency: "USD",
		Prices: []pricing.PriceInput{{MeterID: f.meterID, PriceShape: perUnitShape("5")}, modelA(tokens.ID), modelB},
	})
	if err != nil {
		t.Fatal(err)
	}
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, tc := range []struct {
		name            string
		cancel, onlyNeg bool
	}{{"close", false, false}, {"cancel", true, false}, {"close_nothing_else", false, true}, {"cancel_nothing_else", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			custID, subID := seedUnpricedSub(t, ctx, f, tc.name, plan.ID)
			at := func(min int) time.Time { return f.cycleStart.Add(time.Duration(min) * time.Minute) }
			ingestUnpricedAt(t, ctx, f, custID, f.meterID, 3, at(1), nil)
			ingestUnpricedAt(t, ctx, f, custID, f.meterID, -10, at(2), nil)
			ingestUnpricedAt(t, ctx, f, custID, tokens.ID, -100, at(3), map[string]any{"model": "b"})
			want := int64(0)
			if !tc.onlyNeg {
				ingestUnpricedAt(t, ctx, f, custID, tokens.ID, 400, at(4), map[string]any{"model": "a"})
				want = 400
			}

			var logs bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			prefix := "cycle"
			if tc.cancel {
				prefix = "cancel"
				if _, err := f.subSvc.EndPlan(ctx, f.tenantID, custID); err != nil {
					t.Fatalf("end the plan: %v", err)
				}
			} else {
				endPeriodNow(t, ctx, f, subID)
				if _, failures := f.engine.RunCycleForTenant(ctx, f.tenantID, 50); len(failures) > 0 {
					t.Fatalf("billing run: %v", failures)
				}
			}

			invs, _, err := f.invStore.List(ctx, invoice.ListFilter{TenantID: f.tenantID, SubscriptionID: subID})
			if err != nil {
				t.Fatal(err)
			}
			if tc.onlyNeg {
				if len(invs) != 0 {
					t.Errorf("%d invoices, want none", len(invs))
				}
			} else if len(invs) != 1 || invs[0].SubtotalCents != want {
				t.Errorf("invoices %+v, want one of %d cents", invs, want)
			} else if lines, err := f.invStore.ListLineItems(ctx, f.tenantID, invs[0].ID); err != nil || len(lines) != 1 || lines[0].DimensionMatch["model"] != "a" {
				t.Errorf("lines %+v (%v), want model a's only", lines, err)
			}
			sub, err := f.subStore.Get(ctx, f.tenantID, subID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.cancel != (sub.Status == domain.SubscriptionCanceled) || (!tc.cancel && !sub.CurrentBillingPeriodStart.After(f.cycleStart)) {
				t.Errorf("status %s, period from %v: the bill did not finish", sub.Status, sub.CurrentBillingPeriodStart)
			}
			// The window ends at the period's end, which starts the next one, or
			// where the plan ended.
			to := sub.CurrentBillingPeriodStart
			if tc.cancel {
				to = sub.CanceledAt
			}
			for meterID, qty := range map[string]string{f.meterID: "-7", tokens.ID: "-100"} {
				found := false
				for _, l := range strings.Split(logs.String(), "\n") {
					found = found || strings.Contains(l, prefix+": usage below zero") && strings.Contains(l, "meter_id="+meterID) &&
						strings.Contains(l, "quantity="+qty+" ") && strings.Contains(l, "price_id=hc_") &&
						strings.Contains(l, "from="+f.cycleStart.UTC().Format("2006-01-02T15:04:05")) && strings.Contains(l, "to="+to.UTC().Format("2006-01-02T15:04:05"))
				}
				if !found {
					t.Errorf("no log of meter %s at %s from %v to %v in:\n%s", meterID, qty, f.cycleStart, to, logs.String())
				}
			}
		})
	}
}
