package billing_test

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
)

// The tests here run a price through every rating path, against real Postgres: the preview (close mirror and flat
// window) and the live balance, with part of the period's usage and with all
// of it, and the period close or an immediate cancel. Each records the money
// of those paths as text.
//
//   - TestPriceShapes_ExpressibleBeforeBillUnchanged: every price that
//     could be written before and can still be written bills exactly what it
//     billed before. Its expected text was recorded on main (7b110a6c), when
//     prices were rating rules on the meter: the same test passing before and
//     after ADR-130 PR-4 moved prices to the plan is the proof. A line names
//     its price by the name the case gave it, as it named its rating rule's
//     key before. Its prices are written by the helpers at the bottom, the
//     only part of this file that changes with the build.
//   - TestPriceShapes_EachShapeBillsItsGolden: a price written in the API's
//     words bills the amounts worked out by hand in its comments.

// shapeEvent is one usage event of a story: its quantity, and its model
// dimension ("" for none).
type shapeEvent struct {
	qty   string
	model string
}

// runPriceStory sends the events, reads every rating path, sends the events
// again, reads every path again and ends the period (or cancels), then
// returns what each read and invoice billed. keys
// names each price in the text. withMode adds each line's
// pricing_mode.
func runPriceStory(t *testing.T, lf *liveFixture, keys map[string]string, events []shapeEvent, cancel, withMode bool) string {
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
	mode := func(m string) string {
		if !withMode {
			return ""
		}
		return " mode=" + m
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
			fmt.Fprintf(&out, "  line %s %q qty=%s unit=%d amount=%d%s rule=%s match=%s\n",
				l.LineType, l.Description, l.Quantity.String(), l.UnitAmountCents, l.AmountCents, mode(l.PricingMode), keys[l.PriceID], strings.Join(dm, ","))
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
	if cancel {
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
		fmt.Fprintf(&out, "invoice %s: subtotal=%d tax=%d total=%d\n", inv.BillingReason, inv.SubtotalCents, inv.TaxAmountCents, inv.TotalAmountCents)
		lines, err := lf.invStore.ListLineItems(ctx, lf.tenantID, inv.ID)
		if err != nil {
			t.Fatalf("list lines: %v", err)
		}
		for _, l := range lines {
			fmt.Fprintf(&out, "  line %s %q qty=%s unit=%d amount=%d%s rule=%s\n",
				l.LineType, l.Description, l.QuantityDecimal.String(), l.UnitAmountCents, l.AmountCents, mode(l.PricingMode), keys[l.PriceID])
		}
	}
	return out.String()
}

func TestPriceShapes_ExpressibleBeforeBillUnchanged(t *testing.T) {
	cases := []struct {
		name   string
		price  func(t *testing.T, lf *liveFixture) map[string]string // price id → name
		events []shapeEvent
		cancel bool
	}{
		{
			name: "per-unit decimal rate beside the meter's own rate",
			price: func(t *testing.T, lf *liveFixture) map[string]string {
				a := createRule(t, lf, map[string]string{"model": "a"}, shapePerUnit("model_a", "0.0035"))
				return map[string]string{a.ID: "model_a"}
			},
			events: []shapeEvent{{"1234.5", "a"}, {"0.25", "a"}, {"999999.125", "a"}, {"33", "c"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lf := newLiveFixture(t, "Shapes unchanged "+tc.name, 0)
			keys := map[string]string{lf.priceID: "calls_flat"}
			for id, k := range tc.price(t, lf) {
				keys[id] = k
			}
			got := runPriceStory(t, lf, keys, tc.events, tc.cancel, false)
			want, ok := shapesUnchangedGolden[tc.name]
			if !ok {
				t.Fatalf("no recorded output for %q; got:\n%s", tc.name, got)
			}
			if got != want {
				t.Errorf("output changed:\n--- want\n%s--- got\n%s", want, got)
			}
		})
	}
}

// TestPriceShapes_EachShapeBillsItsGolden: a price written in the API's
// words (the JSON a POST /v1/plans/{plan_id}/prices body carries), on every
// rating path. The story sends the events, sends them again and ends the
// period, so the second half shows how a price bills the whole period's
// quantity in one line. Each expected amount is worked out by hand below; a
// line rounds once, half to even.
func TestPriceShapes_EachShapeBillsItsGolden(t *testing.T) {
	cases := []struct {
		name   string
		rule   string // the plan's price, as the shape of a POST /v1/plans/{plan_id}/prices body
		events []shapeEvent
		cancel bool
		want   string
	}{
		{
			// 1000.5 units × 0.0035 = 3.50175 → 4 cents; the whole period
			// holds 2001 units: 7.0035 → 7.
			name:   "per_unit at a decimal rate",
			rule:   `{"unit_amount_cents":"0.0035"}`,
			events: []shapeEvent{{"1000", ""}, {"0.5", ""}},
			want: `open preview:
  line usage "Calls (calls)" qty=1000.5 unit=0 amount=4 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:4}
open window preview:
  line usage "Calls (calls)" qty=1000.5 unit=0 amount=4 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:4}
open live: unbilled=4
later preview:
  line usage "Calls (calls)" qty=2001 unit=0 amount=7 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:7}
later window preview:
  line usage "Calls (calls)" qty=2001 unit=0 amount=7 mode=per_unit rule=calls_flat match=
  total {Currency:USD AmountCents:7}
later live: unbilled=7
invoice subscription_cycle: subtotal=7 tax=0 total=7
  line usage "Calls (calls)" qty=2001 unit=0 amount=7 mode=per_unit rule=calls_flat
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lf := newLiveFixture(t, "Shapes golden "+tc.name, 0)
			var in domain.PriceShape
			if err := json.Unmarshal([]byte(tc.rule), &in); err != nil {
				t.Fatalf("decode price %s: %v", tc.rule, err)
			}
			v := publishCallsRule(t, lf, namedShape{"calls_flat", in})
			keys := map[string]string{v.ID: "calls_flat"}
			if got := runPriceStory(t, lf, keys, tc.events, tc.cancel, true); got != tc.want {
				t.Errorf("output:\n--- want\n%s--- got\n%s", tc.want, got)
			}
		})
	}
}

// shapesUnchangedGolden is each case's output, recorded on main at 7b110a6c.
// The "later" stage and the invoice are that recording's preview over the
// whole period so far: with one plan and no usage floor, the close bills the
// period over that same window.
var shapesUnchangedGolden = map[string]string{
	"per-unit decimal rate beside the meter's own rate": `open preview:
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
`,
}

// The helpers below write a price that both builds can express, each in its
// build's words. They are the only part of this file that changes.

func shapePerUnit(name, cents string) namedShape {
	return flatRule(name, cents)
}
