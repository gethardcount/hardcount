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

// shapeEvent is one usage event of a story: its quantity, and its model
// dimension ("" for none).
type shapeEvent struct {
	qty   string
	model string
}

// runPriceStory sends the events, reads every rating path, sends the events
// again, reads every path again and ends the period, then returns what each
// read and the invoice billed. keys names each price in the text.
func runPriceStory(t *testing.T, lf *liveFixture, keys map[string]string, events []shapeEvent) string {
	t.Helper()
	ctx := lf.ctx
	dims := func(model string) map[string]any {
		if model == "" {
			return nil
		}
		return map[string]any{"model": model}
	}
	for i, ev := range events {
		insertUsageAt(t, lf, lf.cycleStart.Add(time.Duration(i+1)*time.Minute), ev.qty, dims(ev.model))
	}
	var out strings.Builder
	previews := billing.NewPreviewService(lf.engine, customer.NewPostgresStore(lf.db), lf.subStore)
	writePreviewLines := func(stage string, p billing.PreviewResult) {
		fmt.Fprintf(&out, "%s:\n", stage)
		for _, l := range p.Lines {
			var dm []string
			for k, v := range l.DimensionMatch {
				dm = append(dm, fmt.Sprintf("%s=%v", k, v))
			}
			sort.Strings(dm)
			fmt.Fprintf(&out, "  line %s %q qty=%s unit=%d amount=%d rule=%s match=%s\n",
				l.LineType, l.Description, l.Quantity.String(), l.UnitAmountCents, l.AmountCents, keys[l.PriceID], strings.Join(dm, ","))
		}
		for _, tot := range p.Totals {
			fmt.Fprintf(&out, "  total %+v\n", tot)
		}
		for _, w := range p.Warnings {
			fmt.Fprintf(&out, "  warning %s\n", w)
		}
	}
	readAll := func(stage string) {
		t.Helper()
		p, err := previews.CreatePreview(ctx, lf.tenantID, billing.CreatePreviewRequest{CustomerID: lf.customerID, SubscriptionID: lf.subID})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		writePreviewLines(stage+" preview", p)
		p, err = previews.CreatePreview(ctx, lf.tenantID, billing.CreatePreviewRequest{
			CustomerID: lf.customerID, SubscriptionID: lf.subID,
			Period: billing.CreatePreviewPeriod{From: lf.cycleStart, To: time.Now().UTC()},
		})
		if err != nil {
			t.Fatalf("preview, explicit window: %v", err)
		}
		writePreviewLines(stage+" window preview", p)
		fmt.Fprintf(&out, "%s live: unbilled=%d\n", stage, lf.live(t).UnbilledUsageCents)
	}
	readAll("open")

	for i, ev := range events {
		insertUsageAt(t, lf, lf.cycleStart.Add(time.Duration(len(events)+i+1)*time.Minute), ev.qty, dims(ev.model))
	}
	readAll("later")

	periodEnd := time.Now().UTC().Add(2 * time.Second).Truncate(time.Microsecond)
	if wait := time.Until(periodEnd.Add(500 * time.Millisecond)); wait > 0 {
		time.Sleep(wait)
	}
	bypassExec(t, lf, `UPDATE subscriptions SET current_billing_period_end = $1, next_billing_at = $1 WHERE id = $2`, periodEnd, lf.subID)
	if generated, failures := lf.engine.RunCycleForTenant(ctx, lf.tenantID, 50); len(failures) > 0 || generated != 1 {
		t.Fatalf("period close: generated=%d failures=%v, want 1", generated, failures)
	}

	invs := lf.listInvoices(t, ctx)
	sort.Slice(invs, func(i, j int) bool { return invs[i].BillingPeriodEnd.Before(invs[j].BillingPeriodEnd) })
	for _, inv := range invs {
		fmt.Fprintf(&out, "invoice %s: subtotal=%d tax=%d total=%d\n", inv.BillingReason, inv.SubtotalCents, inv.TaxAmountCents, inv.TotalAmountCents)
		lines, err := lf.invStore.ListLineItems(ctx, lf.tenantID, inv.ID)
		if err != nil {
			t.Fatalf("list lines: %v", err)
		}
		for _, l := range lines {
			fmt.Fprintf(&out, "  line %s %q qty=%s unit=%d amount=%d rule=%s\n",
				l.LineType, l.Description, l.QuantityDecimal.String(), l.UnitAmountCents, l.AmountCents, keys[l.PriceID])
		}
	}
	return out.String()
}

// TestPriceShapes_ExpressibleBeforeBillUnchanged runs a price through every
// rating path, against real Postgres: the preview (close mirror and flat
// window) and the live balance, with part of the period's usage and with
// all of it, and the period close. A price that could be written before
// bills exactly what it billed before: the expected text was recorded on
// main (7b110a6c), when prices were rating rules on the meter, so the same
// test passing before and after ADR-130 PR-4 moved prices to the plan is
// the proof. A line names its price as it named its rating rule's key.
func TestPriceShapes_ExpressibleBeforeBillUnchanged(t *testing.T) {
	lf := newLiveFixture(t, "Shapes unchanged", 0)
	a := createRule(t, lf, map[string]string{"model": "a"}, shapePerUnit("model_a", "0.0035"))
	keys := map[string]string{lf.priceID: "calls_flat", a.ID: "model_a"}
	events := []shapeEvent{{"1234.5", "a"}, {"0.25", "a"}, {"999999.125", "a"}, {"33", "c"}}
	if got := runPriceStory(t, lf, keys, events); got != shapesUnchangedGolden {
		t.Errorf("output changed:\n--- want\n%s--- got\n%s", shapesUnchangedGolden, got)
	}
}

// shapesUnchangedGolden is the output, recorded on main at 7b110a6c. The
// "later" stage and the invoice are that recording's preview over the whole
// period so far: with one plan and no usage floor, the close bills the
// period over that same window.
const shapesUnchangedGolden = `open preview:
  line usage "Calls (a)" qty=1001233.875 unit=0 amount=3504 rule=model_a match=model=a
  line usage "Calls (calls)" qty=33 unit=1 amount=33 rule=calls_flat match=
  total {Currency:USD AmountCents:3537}
open window preview:
  line usage "Calls (a)" qty=1001233.875 unit=0 amount=3504 rule=model_a match=model=a
  line usage "Calls (calls)" qty=33 unit=1 amount=33 rule=calls_flat match=
  total {Currency:USD AmountCents:3537}
open live: unbilled=3537
later preview:
  line usage "Calls (a)" qty=2002467.75 unit=0 amount=7009 rule=model_a match=model=a
  line usage "Calls (calls)" qty=66 unit=1 amount=66 rule=calls_flat match=
  total {Currency:USD AmountCents:7075}
later window preview:
  line usage "Calls (a)" qty=2002467.75 unit=0 amount=7009 rule=model_a match=model=a
  line usage "Calls (calls)" qty=66 unit=1 amount=66 rule=calls_flat match=
  total {Currency:USD AmountCents:7075}
later live: unbilled=7075
invoice subscription_cycle: subtotal=7075 tax=0 total=7075
  line usage "Calls (a)" qty=2002467.75 unit=0 amount=7009 rule=model_a
  line usage "Calls (calls)" qty=66 unit=1 amount=66 rule=calls_flat
`

// shapePerUnit writes a price that both builds can express, in its build's
// words: the only part of this file that changes with the build.

func shapePerUnit(name, cents string) namedShape {
	return flatRule(name, cents)
}
