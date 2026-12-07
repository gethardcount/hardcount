package billing_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/customer"
)

// TestMeterSum_EveryPathUnchanged: every rating path bills a meter's sum, and
// bills exactly what it billed while a meter could count, take the highest or
// the latest instead: the preview (close mirror and flat window), the live
// balance, and the period close or an immediate cancel. Each case records
// every output of those paths as text, once with the first six events and
// once with all twelve. The two pricing rules of the recording are two prices
// for model=a and model=b, and the meter's own price is the plan's catch-all
// price. A line names its price as it named its rule's key before.
func TestMeterSum_EveryPathUnchanged(t *testing.T) {
	type event struct {
		qty   string
		model string
	}
	events := []event{{"4", "a"}, {"6", "b"}, {"3", "c"}, {"2", "a"}, {"5", "b"}, {"7", "c"}}

	for _, shape := range []string{"two pricing rules and the meter's own price", "the meter's own price only"} {
		for _, end := range []string{"period close", "immediate cancel"} {
			if end == "immediate cancel" && shape == "the meter's own price only" {
				continue
			}
			name := shape + ", " + end
			t.Run(name, func(t *testing.T) {
				lf := newLiveFixture(t, "Meter sum "+name, 0)
				ctx := lf.ctx
				keys := map[string]string{lf.priceID: "calls_flat"}
				if shape == "two pricing rules and the meter's own price" {
					a := createRule(t, lf, map[string]string{"model": "a"}, flatRule("model_a", "2"))
					b := createRule(t, lf, map[string]string{"model": "b"}, flatRule("model_b", "2.5"))
					keys[a.ID], keys[b.ID] = "model_a", "model_b"
				}
				for i, ev := range events {
					insertUsageAt(t, lf, lf.cycleStart.Add(time.Duration(i+1)*time.Minute), ev.qty, map[string]any{"model": ev.model})
				}

				var out strings.Builder
				previews := billing.NewPreviewService(lf.engine, customer.NewPostgresStore(lf.db), lf.subStore)
				readAll := func(stage string) {
					t.Helper()
					p, err := previews.CreatePreview(ctx, lf.tenantID, billing.CreatePreviewRequest{CustomerID: lf.customerID, SubscriptionID: lf.subID})
					if err != nil {
						t.Fatalf("preview: %v", err)
					}
					writePreview(&out, stage+" preview", p, keys)
					p, err = previews.CreatePreview(ctx, lf.tenantID, billing.CreatePreviewRequest{
						CustomerID: lf.customerID, SubscriptionID: lf.subID,
						Period: billing.CreatePreviewPeriod{From: lf.cycleStart, To: time.Now().UTC()},
					})
					if err != nil {
						t.Fatalf("preview, explicit window: %v", err)
					}
					writePreview(&out, stage+" window preview", p, keys)
					fmt.Fprintf(&out, "%s live: unbilled=%d\n", stage, lf.live(t).UnbilledUsageCents)
				}
				readAll("open")

				for i, ev := range events {
					insertUsageAt(t, lf, lf.cycleStart.Add(time.Duration(len(events)+i+1)*time.Minute), ev.qty, map[string]any{"model": ev.model})
				}
				readAll("later")

				periodEnd := time.Now().UTC().Add(2 * time.Second).Truncate(time.Microsecond)
				if wait := time.Until(periodEnd.Add(500 * time.Millisecond)); wait > 0 {
					time.Sleep(wait)
				}
				if end == "immediate cancel" {
					canceledAt := time.Now().UTC().Truncate(time.Microsecond)
					bypassExec(t, lf, `UPDATE subscriptions SET status = 'canceled', canceled_at = $1 WHERE id = $2`, canceledAt, lf.subID)
					sub, err := lf.subStore.Get(ctx, lf.tenantID, lf.subID)
					if err != nil {
						t.Fatalf("get sub: %v", err)
					}
					if inv, err := lf.engine.BillFinalOnCancel(ctx, sub); err != nil || inv.ID == "" {
						t.Fatalf("cancel final invoice: inv=%q err=%v", inv.ID, err)
					}
				} else {
					bypassExec(t, lf, `UPDATE subscriptions SET current_billing_period_end = $1, next_billing_at = $1 WHERE id = $2`, periodEnd, lf.subID)
					if generated, failures := lf.engine.RunCycleForTenant(ctx, lf.tenantID, 50); len(failures) > 0 || generated != 1 {
						t.Fatalf("period close: generated=%d failures=%v, want 1", generated, failures)
					}
				}

				invs := lf.listInvoices(t, ctx)
				sort.Slice(invs, func(i, j int) bool { return invs[i].BillingPeriodEnd.Before(invs[j].BillingPeriodEnd) })
				for _, inv := range invs {
					fmt.Fprintf(&out, "invoice %s: subtotal=%d total=%d\n", inv.BillingReason, inv.SubtotalCents, inv.TotalAmountCents)
					lines, err := lf.invStore.ListLineItems(ctx, lf.tenantID, inv.ID)
					if err != nil {
						t.Fatalf("list lines: %v", err)
					}
					for _, l := range lines {
						fmt.Fprintf(&out, "  line %s %q qty=%s unit=%d amount=%d mode=%s rule=%s\n",
							l.LineType, l.Description, l.QuantityDecimal.String(), l.UnitAmountCents, l.AmountCents, l.PricingMode, keys[l.PriceID])
					}
				}

				got := out.String()
				want, ok := everyPathGolden[name]
				if !ok {
					t.Fatalf("no recorded output for %q; got:\n%s", name, got)
				}
				if got != want {
					t.Errorf("output changed:\n--- want\n%s--- got\n%s", want, got)
				}
			})
		}
	}
}

func writePreview(out *strings.Builder, stage string, p billing.PreviewResult, keys map[string]string) {
	fmt.Fprintf(out, "%s:\n", stage)
	for _, l := range p.Lines {
		var dm []string
		for k, v := range l.DimensionMatch {
			dm = append(dm, fmt.Sprintf("%s=%v", k, v))
		}
		sort.Strings(dm)
		fmt.Fprintf(out, "  line %s %q qty=%s unit=%d amount=%d mode=%s rule=%s match=%s\n",
			l.LineType, l.Description, l.Quantity.String(), l.UnitAmountCents, l.AmountCents, l.PricingMode, keys[l.PriceID], strings.Join(dm, ","))
	}
	for _, tot := range p.Totals {
		fmt.Fprintf(out, "  total %+v\n", tot)
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(out, "  warning %s\n", w)
	}
}

// everyPathGolden is each case's output, recorded before ADR-130 (1717f4a8) and,
// for the cancel, on the last build that had count, max and last meters. The
// same text passing on both builds is the proof that a sum meter bills what it
// billed. ADR-130 §3 (PR-3) renamed the flat shape per_unit. model_b was
// graduated in the recording (3 at 5, then 1); migration 00277 removed
// graduated prices, so it bills 2.5 per unit, worked out again by hand: 11
// units bill 27.5, rounded half to even to 28, and 22 bill 55. The unit
// column is amount ÷ quantity rounded the same way, 3 then 2. A path that
// rounded each event instead would bill 27 and 54: 6 units bill 15, and 5
// bill 12.5, rounded to 12. The "later" stage and the invoice are that
// recording's preview over the whole period so far:
// with one plan and no usage floor, the close bills the period over that same
// window.
var everyPathGolden = map[string]string{
	"two pricing rules and the meter's own price, period close": `open preview:
  line usage "Calls (a)" qty=6 unit=2 amount=12 mode=per_unit rule=model_a match=model=a
  line usage "Calls (b)" qty=11 unit=3 amount=28 mode=per_unit rule=model_b match=model=b
  line usage "Calls (calls)" qty=10 unit=1 amount=10 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:50}
open window preview:
  line usage "Calls (a)" qty=6 unit=2 amount=12 mode=per_unit rule=model_a match=model=a
  line usage "Calls (b)" qty=11 unit=3 amount=28 mode=per_unit rule=model_b match=model=b
  line usage "Calls (calls)" qty=10 unit=1 amount=10 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:50}
open live: unbilled=50
later preview:
  line usage "Calls (a)" qty=12 unit=2 amount=24 mode=per_unit rule=model_a match=model=a
  line usage "Calls (b)" qty=22 unit=2 amount=55 mode=per_unit rule=model_b match=model=b
  line usage "Calls (calls)" qty=20 unit=1 amount=20 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:99}
later window preview:
  line usage "Calls (a)" qty=12 unit=2 amount=24 mode=per_unit rule=model_a match=model=a
  line usage "Calls (b)" qty=22 unit=2 amount=55 mode=per_unit rule=model_b match=model=b
  line usage "Calls (calls)" qty=20 unit=1 amount=20 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:99}
later live: unbilled=99
invoice subscription_cycle: subtotal=99 total=99
  line usage "Calls (a)" qty=12 unit=2 amount=24 mode=per_unit rule=model_a
  line usage "Calls (b)" qty=22 unit=2 amount=55 mode=per_unit rule=model_b
  line usage "Calls (calls)" qty=20 unit=1 amount=20 mode=per_unit rule=calls_flat
`,
	"two pricing rules and the meter's own price, immediate cancel": `open preview:
  line usage "Calls (a)" qty=6 unit=2 amount=12 mode=per_unit rule=model_a match=model=a
  line usage "Calls (b)" qty=11 unit=3 amount=28 mode=per_unit rule=model_b match=model=b
  line usage "Calls (calls)" qty=10 unit=1 amount=10 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:50}
open window preview:
  line usage "Calls (a)" qty=6 unit=2 amount=12 mode=per_unit rule=model_a match=model=a
  line usage "Calls (b)" qty=11 unit=3 amount=28 mode=per_unit rule=model_b match=model=b
  line usage "Calls (calls)" qty=10 unit=1 amount=10 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:50}
open live: unbilled=50
later preview:
  line usage "Calls (a)" qty=12 unit=2 amount=24 mode=per_unit rule=model_a match=model=a
  line usage "Calls (b)" qty=22 unit=2 amount=55 mode=per_unit rule=model_b match=model=b
  line usage "Calls (calls)" qty=20 unit=1 amount=20 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:99}
later window preview:
  line usage "Calls (a)" qty=12 unit=2 amount=24 mode=per_unit rule=model_a match=model=a
  line usage "Calls (b)" qty=22 unit=2 amount=55 mode=per_unit rule=model_b match=model=b
  line usage "Calls (calls)" qty=20 unit=1 amount=20 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:99}
later live: unbilled=99
invoice subscription_cancel: subtotal=99 total=99
  line usage "Calls (a) - canceled mid-period" qty=12 unit=2 amount=24 mode=per_unit rule=model_a
  line usage "Calls (b) - canceled mid-period" qty=22 unit=2 amount=55 mode=per_unit rule=model_b
  line usage "Calls (calls) - canceled mid-period" qty=20 unit=1 amount=20 mode=per_unit rule=calls_flat
`,
	"the meter's own price only, period close": `open preview:
  line usage "Calls (calls)" qty=27 unit=1 amount=27 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:27}
open window preview:
  line usage "Calls (calls)" qty=27 unit=1 amount=27 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:27}
open live: unbilled=27
later preview:
  line usage "Calls (calls)" qty=54 unit=1 amount=54 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:54}
later window preview:
  line usage "Calls (calls)" qty=54 unit=1 amount=54 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:54}
later live: unbilled=54
invoice subscription_cycle: subtotal=54 total=54
  line usage "Calls (calls)" qty=54 unit=1 amount=54 mode=per_unit rule=calls_flat
`,
}
