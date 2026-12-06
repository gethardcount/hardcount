package billing_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// M-SUB-1 (2026-10-16): the subscription page's "Upcoming invoice" must be
// the invoice the cycle close issues. Each scenario previews the sub after
// its last call, then closes the period and compares the preview's lines
// with the invoice's, line for line (type, description, quantity, amount).
//
// Before the fix the preview rated each window over the whole period: a
// calendar stub, an item added mid-period, each side of a plan change, and
// a meter added mid-period.

func previewFingerprint(lineType, desc string, qty decimal.Decimal, amount int64) string {
	return fmt.Sprintf("%s|%s|%s|%d", lineType, desc, qty.String(), amount)
}

func (f *parityFixture) invoiceLinesNoPeriod(t *testing.T, subID string) []string {
	t.Helper()
	full := f.invoiceLines(t, subID)
	out := make([]string, 0, len(full))
	for _, fp := range full {
		parts := strings.Split(fp, "|")
		// type|desc|qty|amount|ps|pe — drop the periods (preview lines
		// carry none) and print qty in decimal form like the preview.
		out = append(out, strings.Join(parts[:4], "|"))
	}
	sort.Strings(out)
	return out
}

type previewParityScenario struct {
	name  string
	build func(t *testing.T, f *parityFixture) domain.Subscription
	// wantTotal pins the money so a scenario can't pass by both sides
	// silently producing nothing.
	wantTotal int64
}

func previewParityScenarios() []previewParityScenario {
	day := func(n int) time.Time { return parityPS.AddDate(0, 0, n) }
	var out []previewParityScenario
	// Every cycle-close shape of the ADR-101 corpus (a subscription split off
	// from a mid-period add, a split on one plan, a plan change, a plan
	// change at the period end, a plan change at the interval's start) — the
	// cancel shape bills through BillOnCancel, not a close.
	totals := map[string]int64{
		"full-period": 31, "creation-day-clamp": 31, "split-subscription-from-a-mid-period-add": 42,
		"split-on-one-plan": 31, "plan-change-mid-period": 12 + 57,
		"plan-change-at-the-period-end": 31, "plan-change-at-the-interval-start": 93,
	}
	for _, sc := range intervalCorpus() {
		if sc.cancelDay > 0 {
			continue
		}
		want, ok := totals[sc.name]
		if !ok {
			panic("preview parity: no pinned total for corpus shape " + sc.name)
		}
		out = append(out, previewParityScenario{name: sc.name, build: sc.build, wantTotal: want})
	}

	out = append(out,
		previewParityScenario{
			// Calendar billing, created on the 13th: the first period is a
			// stub to the 1st, and bills its 19 days' calls.
			name:      "calendar-stub-first-period",
			wantTotal: 19 * 5,
			build: func(t *testing.T, f *parityFixture) domain.Subscription {
				p := f.plan(t, "stub", 5)
				start := day(12) // May 13
				sub, err := f.subs.Create(clock.WithEffectiveNow(f.ctx, start), f.tenantID, domain.Subscription{
					Code: "sub-stub", DisplayName: "sub-stub", CustomerID: f.custID,
					Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
					StartedAt:                 &start,
					CurrentBillingPeriodStart: &start,
					CurrentBillingPeriodEnd:   &parityPE,
					NextBillingAt:             &parityPE,
					PlanID:                    p.ID,
				})
				if err != nil {
					t.Fatalf("create stub sub: %v", err)
				}
				return sub
			},
		},
		previewParityScenario{
			// A subscription migration 00260 split off from a metered item
			// an earlier release added on day 10: usage before the add
			// belongs to no plan on this sub and is not billed; usage after
			// is. The plan prices only its own meter, not the fixture's.
			name:      "split-subscription-with-usage",
			wantTotal: 7 * 10,
			build: func(t *testing.T, f *parityFixture) domain.Subscription {
				meter, err := f.pricing.CreateMeter(f.ctx, f.tenantID, pricing.CreateMeterInput{
					EventName: "pp_calls", Name: "PP calls", Unit: "calls",
				})
				if err != nil {
					t.Fatalf("create meter: %v", err)
				}
				pB, _ := createPlanWithPrices(t, f.db, f.ctx, f.tenantID, domain.Plan{
					Code: "mu-b", Name: "mu-b", Currency: "USD",
					BillingInterval: domain.BillingMonthly,
					Status:          domain.PlanActive,
				}, priceOn{meterID: meter.ID, shape: domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(10)}})
				sub := f.splitSub(t, "sub-mu", day(10), pB.ID)
				us := usage.NewPostgresStore(f.db)
				for _, ev := range []struct {
					at  time.Time
					qty int64
				}{{day(2).Add(time.Hour), 5}, {day(15).Add(time.Hour), 7}} {
					if _, err := us.Ingest(f.ctx, f.tenantID, domain.UsageEvent{
						CustomerID: f.custID, MeterID: meter.ID, Quantity: decimal.NewFromInt(ev.qty), Timestamp: ev.at,
					}); err != nil {
						t.Fatalf("ingest: %v", err)
					}
				}
				return sub
			},
		},
	)
	return out
}

func TestPreview_MatchesCycleClose(t *testing.T) {
	db := testutil.SetupTestDB(t)
	for _, sc := range previewParityScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			f := newParityFixture(t, db, "pv-"+sc.name)
			built := sc.build(t, f)
			sub, err := f.subs.Get(f.ctx, f.tenantID, built.ID)
			if err != nil {
				t.Fatalf("reload sub: %v", err)
			}

			// Preview after every change has landed and the last call
			// (12:00 on the period's last day) was made.
			pv := f.createPreview(t, parityPE.Add(-time.Hour), sub)
			var got []string
			for _, l := range pv.Lines {
				got = append(got, previewFingerprint(l.LineType, l.Description, l.Quantity, l.AmountCents))
			}
			sort.Strings(got)
			var pvTotal int64
			if len(pv.Totals) == 1 {
				pvTotal = pv.Totals[0].AmountCents
			}

			// Close the period.
			eng := f.engine(t, parityPE.Add(time.Nanosecond))
			if _, errs := eng.RunCycleForTenant(f.ctx, f.tenantID, 50); len(errs) > 0 {
				t.Fatalf("cycle close: %v", errs)
			}
			want := f.invoiceLinesNoPeriod(t, sub.ID)
			if len(want) == 0 {
				t.Fatal("cycle close billed nothing — scenario is not exercising billing")
			}

			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatalf("preview diverges from the invoice the close issued:\npreview:\n%s\ninvoice:\n%s",
					strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if pvTotal != sc.wantTotal {
				t.Fatalf("preview total = %d, want %d", pvTotal, sc.wantTotal)
			}
			for _, w := range pv.Warnings {
				if strings.Contains(w, "excludes mid-period proration") {
					t.Fatalf("preview still disclaims proration it now applies: %q", w)
				}
			}
		})
	}
}
