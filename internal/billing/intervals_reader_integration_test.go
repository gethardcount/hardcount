package billing_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/subscription/subscriptiontest"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
	"github.com/shopspring/decimal"
)

// ADR-101 Phase 4 corpus gate: billing_intervals is the ONLY segment
// source, so every walked mutation shape asserts its invoice lines
// against GOLDEN fingerprints — captured from the two-mode parity gate
// that ran on every PR between cutover (#635) and Phase 4, where the
// interval reader billed line-for-line identically to the legacy
// interpretation across this exact corpus. A writer or reader
// regression changes a line and fails the golden.
//
// Every plan prices one meter, each at its own rate, and the customer makes
// one call at 12:00 on each day of the period. So a stretch's usage line
// counts the days the stretch covers, and its amount names the plan that
// billed it.
//
// The mid-period plan changes are rows an earlier release's change left
// (testutil.EarlierReleasePlanChange): a period that holds one still closes
// from them after an upgrade, with one usage line per stretch.

var parityPS = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
var parityPE = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

type parityFixture struct {
	db       *postgres.DB
	ctx      context.Context
	tenantID string
	custID   string
	subs     *subscription.PostgresStore
	pricing  *pricing.Service
	meterID  string
	invoices *invoice.PostgresStore
	plans    map[string]domain.Plan
}

func newParityFixture(t *testing.T, db *postgres.DB, label string) *parityFixture {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Parity "+label)
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_parity_" + label, DisplayName: label,
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	svc := pricing.NewService(pricing.NewPostgresStore(db))
	meter, err := svc.CreateMeter(ctx, tenantID, pricing.CreateMeterInput{EventName: "calls", Name: "Calls", Unit: "calls"})
	if err != nil {
		t.Fatalf("create meter: %v", err)
	}
	store := usage.NewPostgresStore(db)
	for d := parityPS; d.Before(parityPE); d = d.AddDate(0, 0, 1) {
		if _, err := store.Ingest(ctx, tenantID, domain.UsageEvent{
			CustomerID: cust.ID, MeterID: meter.ID, Quantity: decimal.NewFromInt(1), Timestamp: d.Add(12 * time.Hour),
		}); err != nil {
			t.Fatalf("usage on %v: %v", d, err)
		}
	}
	return &parityFixture{
		db: db, ctx: ctx, tenantID: tenantID, custID: cust.ID,
		subs: subscription.NewPostgresStore(db), pricing: svc, meterID: meter.ID,
		invoices: invoice.NewPostgresStore(db), plans: map[string]domain.Plan{},
	}
}

// plan creates a monthly plan pricing the fixture's meter at centsPerCall.
func (f *parityFixture) plan(t *testing.T, code string, centsPerCall int64) domain.Plan {
	t.Helper()
	p, _, err := f.pricing.CreatePlan(f.ctx, f.tenantID, pricing.CreatePlanInput{
		Code: code, Name: code, Currency: "USD", BillingInterval: domain.BillingMonthly,
		Prices: []pricing.PriceInput{{MeterID: f.meterID, PriceShape: domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(centsPerCall)}}},
	})
	if err != nil {
		t.Fatalf("create plan %s: %v", code, err)
	}
	f.plans[code] = p
	return p
}

func (f *parityFixture) activeSub(t *testing.T, code string, at time.Time, planID string) domain.Subscription {
	t.Helper()
	sub, err := f.subs.Create(clock.WithEffectiveNow(f.ctx, at), f.tenantID, domain.Subscription{
		Code: code, DisplayName: code, CustomerID: f.custID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt:                 &parityPS,
		CurrentBillingPeriodStart: &parityPS,
		CurrentBillingPeriodEnd:   &parityPE,
		NextBillingAt:             &parityPE,
		PlanID:                    planID,
	})
	if err != nil {
		t.Fatalf("create sub %s: %v", code, err)
	}
	return sub
}

// splitSub is a subscription as migration 00260 leaves one it split off
// from an item an earlier release added at `added`: the period of the
// subscription it came from, its start at the add, and the item's billing
// interval from the add. Raw SQL moves the start and the interval: no
// writer since 00260 makes a subscription whose interval opens after its
// period start.
func (f *parityFixture) splitSub(t *testing.T, code string, added time.Time, planID string) domain.Subscription {
	t.Helper()
	sub := f.activeSub(t, code, added, planID)
	tx, err := f.db.BeginTx(f.ctx, postgres.TxTenant, f.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	for _, q := range []string{
		`UPDATE subscriptions SET started_at = $2, created_at = $2 WHERE id = $1`,
		`UPDATE billing_intervals SET starts_at = $2 WHERE subscription_id = $1`,
	} {
		if _, err := tx.ExecContext(f.ctx, q, sub.ID, added); err != nil {
			t.Fatalf("split subscription %s: %v", code, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	sub.StartedAt = &added
	return sub
}

func (f *parityFixture) engine(t *testing.T, now time.Time) *billing.Engine {
	t.Helper()
	return newRealEngine(f.db, clock.NewFake(now))
}

// createPreview asks POST /v1/invoices/create_preview's service, on an engine
// whose clock reads now, for the subscription's next invoice.
func (f *parityFixture) createPreview(t *testing.T, now time.Time, sub domain.Subscription) billing.PreviewResult {
	t.Helper()
	svc := billing.NewPreviewService(f.engine(t, now), customer.NewPostgresStore(f.db), f.subs)
	pv, err := svc.CreatePreview(f.ctx, f.tenantID, billing.CreatePreviewRequest{CustomerID: sub.CustomerID, SubscriptionID: sub.ID})
	if err != nil {
		t.Fatalf("create preview: %v", err)
	}
	return pv
}

// lineFingerprint is the golden unit: everything about a line except IDs
// and invoice linkage.
func lineFingerprint(li domain.InvoiceLineItem) string {
	ps, pe := "-", "-"
	if li.BillingPeriodStart != nil {
		ps = li.BillingPeriodStart.UTC().Format(time.RFC3339)
	}
	if li.BillingPeriodEnd != nil {
		pe = li.BillingPeriodEnd.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("%s|%s|%s|%d|%s|%s", li.LineType, li.Description, li.ExactQuantity(), li.AmountCents, ps, pe)
}

func (f *parityFixture) invoiceLines(t *testing.T, subID string) []string {
	t.Helper()
	invs, _, err := f.invoices.List(f.ctx, invoice.ListFilter{TenantID: f.tenantID})
	if err != nil {
		t.Fatalf("list invoices: %v", err)
	}
	var out []string
	for _, iv := range invs {
		if iv.SubscriptionID != subID {
			continue
		}
		lines, err := f.invoices.ListLineItems(f.ctx, f.tenantID, iv.ID)
		if err != nil {
			t.Fatalf("list invoice lines: %v", err)
		}
		for _, li := range lines {
			out = append(out, lineFingerprint(li))
		}
	}
	sort.Strings(out)
	return out
}

// intervalScenario builds one mutation shape and pins its expected
// invoice lines. cancelDay != 0 routes through BillOnCancel instead of
// the cycle close.
type intervalScenario struct {
	name      string
	cancelDay int
	build     func(t *testing.T, f *parityFixture) domain.Subscription
	want      []string
}

func intervalCorpus() []intervalScenario {
	day := func(n int) time.Time { return parityPS.AddDate(0, 0, n) }
	return []intervalScenario{
		{name: "full-period", want: []string{
			"usage|Calls (calls)|31|31|2026-05-01T00:00:00Z|2026-06-01T00:00:00Z",
		}, build: func(t *testing.T, f *parityFixture) domain.Subscription {
			p := f.plan(t, "fp", 1)
			return f.activeSub(t, "sub-fp", parityPS, p.ID)
		}},
		{name: "creation-day-clamp", want: []string{
			"usage|Calls (calls)|31|31|2026-05-01T00:00:00Z|2026-06-01T00:00:00Z",
		}, build: func(t *testing.T, f *parityFixture) domain.Subscription {
			// Created 14:00 on the period-start day: the stored period
			// start is the day-snapped midnight; the interval writer
			// opened the lifetime at the stored start (write-time
			// day-grade), so the first period bills the 12:00 call too.
			p := f.plan(t, "cd", 1)
			return f.activeSub(t, "sub-cd", parityPS.Add(14*time.Hour), p.ID)
		}},
		{name: "split-subscription-from-a-mid-period-add", want: []string{
			"usage|Calls (calls)|21|42|2026-05-11T00:00:00Z|2026-06-01T00:00:00Z",
		}, build: func(t *testing.T, f *parityFixture) domain.Subscription {
			// The window the added item billed before 00260 split it off.
			pB := f.plan(t, "ma-b", 2)
			return f.splitSub(t, "sub-ma", day(10), pB.ID)
		}},
		{name: "split-on-one-plan", want: []string{
			"usage|Calls (calls)|31|31|2026-05-01T00:00:00Z|2026-06-01T00:00:00Z",
		}, build: func(t *testing.T, f *parityFixture) domain.Subscription {
			// A period an earlier release split without moving the
			// subscription to another plan bills as one line.
			p := f.plan(t, "sp", 1)
			sub := f.activeSub(t, "sub-sp", parityPS, p.ID)
			testutil.EarlierReleasePlanChange(t, f.ctx, f.db, f.tenantID, sub.ID, day(8), p.ID)
			return sub
		}},
		{name: "plan-change-mid-period", want: []string{
			"usage|Calls (calls)|12|12|2026-05-01T00:00:00Z|2026-05-13T00:00:00Z",
			"usage|Calls (calls)|19|57|2026-05-13T00:00:00Z|2026-06-01T00:00:00Z",
		}, build: func(t *testing.T, f *parityFixture) domain.Subscription {
			pA := f.plan(t, "ps-a", 1)
			pB := f.plan(t, "ps-b", 3)
			sub := f.activeSub(t, "sub-ps", parityPS, pA.ID)
			testutil.EarlierReleasePlanChange(t, f.ctx, f.db, f.tenantID, sub.ID, day(12), pB.ID)
			return sub
		}},
		{name: "plan-change-at-the-period-end", want: []string{
			"usage|Calls (calls)|31|31|2026-05-01T00:00:00Z|2026-06-01T00:00:00Z",
		}, build: func(t *testing.T, f *parityFixture) domain.Subscription {
			// The plan moved to at the period end bills nothing of it.
			pA := f.plan(t, "ss-a", 1)
			pB := f.plan(t, "ss-b", 3)
			sub := f.activeSub(t, "sub-ss", parityPS, pA.ID)
			testutil.EarlierReleasePlanChange(t, f.ctx, f.db, f.tenantID, sub.ID, parityPE, pB.ID)
			return sub
		}},
		{name: "plan-change-at-the-interval-start", want: []string{
			"usage|Calls (calls)|31|93|2026-05-01T00:00:00Z|2026-06-01T00:00:00Z",
		}, build: func(t *testing.T, f *parityFixture) domain.Subscription {
			// A change bound to the instant its interval opened leaves a
			// zero-width row and its successor at one instant — the shape
			// that exposed the id-order tie bug on real data. The reader
			// must bill the plan the change moved to.
			pA := f.plan(t, "si-a", 1)
			pC := f.plan(t, "si-c", 3)
			sub := f.activeSub(t, "sub-si", parityPS, pA.ID)
			testutil.EarlierReleasePlanChange(t, f.ctx, f.db, f.tenantID, sub.ID, parityPS, pC.ID)
			return sub
		}},
		{name: "cancel-mid-period", want: []string{
			"usage|Calls (calls) - canceled mid-period|11|22|2026-05-10T00:00:00Z|2026-05-21T00:00:00Z",
			"usage|Calls (calls) - canceled mid-period|9|9|2026-05-01T00:00:00Z|2026-05-10T00:00:00Z",
		}, cancelDay: 20, build: func(t *testing.T, f *parityFixture) domain.Subscription {
			pA := f.plan(t, "cx-a", 1)
			pB := f.plan(t, "cx-b", 2)
			sub := f.activeSub(t, "sub-cx", parityPS, pA.ID)
			testutil.EarlierReleasePlanChange(t, f.ctx, f.db, f.tenantID, sub.ID, day(9), pB.ID)
			return sub
		}},
	}
}

// runIntervalScenario executes one shape and returns the sub's sorted
// line fingerprints.
func runIntervalScenario(t *testing.T, db *postgres.DB, sc intervalScenario) []string {
	t.Helper()
	f := newParityFixture(t, db, sc.name)
	sub := sc.build(t, f)

	if sc.cancelDay > 0 {
		at := parityPS.AddDate(0, 0, sc.cancelDay)
		canceled, err := subscriptiontest.Cancel(clock.WithEffectiveNow(f.ctx, at), f.subs, f.tenantID, sub.ID)
		if err != nil {
			t.Fatalf("cancel: %v", err)
		}
		eng := f.engine(t, at.Add(time.Minute))
		// The final-on-cancel invoice (the segment-walk path).
		if _, err := eng.BillFinalOnCancel(f.ctx, canceled); err != nil {
			t.Fatalf("bill final on cancel: %v", err)
		}
		return f.invoiceLines(t, sub.ID)
	}

	eng := f.engine(t, parityPE.Add(time.Nanosecond))
	count, errs := eng.RunCycleForTenant(f.ctx, f.tenantID, 50)
	if len(errs) > 0 {
		t.Fatalf("cycle close: %v", errs)
	}
	if count == 0 {
		t.Fatal("cycle close: no invoice generated")
	}
	return f.invoiceLines(t, sub.ID)
}

// TestIntervalReader_Corpus is the ADR-101 CI hard gate post-Phase-4:
// each corpus shape's invoice lines must match the pinned goldens.
func TestIntervalReader_Corpus(t *testing.T) {
	db := testutil.SetupTestDB(t)
	for _, sc := range intervalCorpus() {
		t.Run(sc.name, func(t *testing.T) {
			got := runIntervalScenario(t, db, sc)
			if len(got) == 0 {
				t.Fatal("scenario produced no lines — corpus shape is not exercising billing")
			}
			if len(sc.want) == 0 {
				t.Fatalf("golden missing for %s — captured lines:\n%s", sc.name, strings.Join(got, "\n"))
			}
			if strings.Join(got, "\n") != strings.Join(sc.want, "\n") {
				t.Fatalf("lines diverge from golden:\ngot:\n%s\nwant:\n%s",
					strings.Join(got, "\n"), strings.Join(sc.want, "\n"))
			}
		})
	}
}

// TestIntervalReader_CatchupLifetimeOutsideWindow: a plan an earlier
// release changed to AFTER the closing window (engine-down catch-up
// interleave) must NOT be billed for that window — its interval starts
// later. This is the shape the legacy fact-log walk got wrong (billed the
// phantom full window); the interval reader fixes it structurally.
func TestIntervalReader_CatchupLifetimeOutsideWindow(t *testing.T) {
	db := testutil.SetupTestDB(t)
	f := newParityFixture(t, db, "cu")
	pA := f.plan(t, "cu-a", 1)
	pB := f.plan(t, "cu-b", 7700) // loud in any line it appears on
	sub := f.activeSub(t, "sub-cu", parityPS, pA.ID)
	testutil.EarlierReleasePlanChange(t, f.ctx, f.db, f.tenantID, sub.ID, parityPE.AddDate(0, 0, 2), pB.ID)

	eng := f.engine(t, parityPE.Add(time.Nanosecond))
	if _, errs := eng.RunCycleForTenant(f.ctx, f.tenantID, 50); len(errs) > 0 {
		t.Fatalf("close: %v", errs)
	}
	// The whole window at plan A's 1c: plan B's 7700c is on no line.
	want := "usage|Calls (calls)|31|31|2026-05-01T00:00:00Z|2026-06-01T00:00:00Z"
	if lines := f.invoiceLines(t, sub.ID); strings.Join(lines, "\n") != want {
		t.Fatalf("lines = %v, want only %s: the reader must not bill a plan changed to after the window", lines, want)
	}
}

// TestIntervalReader_MissingIntervalRowsLoud: the reader refuses to
// bill an active subscription that has NO interval rows at all — that is
// a writer bug, and silence would bill it zero forever.
func TestIntervalReader_MissingIntervalRowsLoud(t *testing.T) {
	db := testutil.SetupTestDB(t)
	f := newParityFixture(t, db, "missing")
	p := f.plan(t, "mi", 1)
	sub := f.activeSub(t, "sub-mi", parityPS, p.ID)

	tx, err := db.BeginTx(f.ctx, postgres.TxTenant, f.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(f.ctx, `DELETE FROM billing_intervals WHERE subscription_id = $1`, sub.ID); err != nil {
		t.Fatalf("wipe intervals: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	eng := f.engine(t, parityPE.Add(time.Nanosecond))
	_, errs := eng.RunCycleForTenant(f.ctx, f.tenantID, 50)
	if len(errs) == 0 {
		t.Fatal("the reader must fail loud on an active subscription with no interval rows")
	}
	if !strings.Contains(fmt.Sprint(errs), "no interval rows") {
		t.Fatalf("error must name the missing-interval invariant: %v", errs)
	}
}

// TestIntervalReader_TZChangeDoesNotReinterpret: the day-grade decision
// was made ONCE at write time in the tenant TZ that existed then; a
// later TZ change must not re-render it (the org-TZ clamp-miss class
// ADR-101 §Context names — the legacy read-time walk re-evaluated the
// calendar day in the NEW zone and disagreed with itself).
func TestIntervalReader_TZChangeDoesNotReinterpret(t *testing.T) {
	db := testutil.SetupTestDB(t)
	f := newParityFixture(t, db, "tz")
	settings := tenant.NewSettingsStore(db)
	setTZ := func(tz string) {
		t.Helper()
		if _, err := settings.Update(f.ctx, f.tenantID, func(ts *domain.TenantSettings) error {
			ts.Timezone = tz
			return nil
		}); err != nil {
			t.Fatalf("set tz %s: %v", tz, err)
		}
	}
	setTZ("Asia/Kolkata")

	pA := f.plan(t, "tz-a", 1)
	pB := f.plan(t, "tz-b", 2)
	sub := f.activeSub(t, "sub-tz", parityPS, pA.ID)
	// An earlier release's plan change at 2026-05-01 20:00 UTC, 2026-05-02
	// 01:30 in Kolkata: the interval opens at the raw instant. Flipping the
	// tenant to UTC (where it is the period-start day) must not change what
	// bills.
	addAt := parityPS.Add(20 * time.Hour)
	testutil.EarlierReleasePlanChange(t, f.ctx, f.db, f.tenantID, sub.ID, addAt, pB.ID)
	setTZ("UTC")

	eng := f.engine(t, parityPE.Add(time.Nanosecond))
	if _, errs := eng.RunCycleForTenant(f.ctx, f.tenantID, 50); len(errs) > 0 {
		t.Fatalf("close: %v", errs)
	}
	// pB bills from the write-time instant, not a re-clamped parityPS: the
	// day-0 12:00 call is plan A's, at 1c, and the other 30 are pB's, at 2c.
	want := []string{
		"usage|Calls (calls)|1|1|2026-05-01T00:00:00Z|2026-05-01T20:00:00Z",
		"usage|Calls (calls)|30|60|2026-05-01T20:00:00Z|2026-06-01T00:00:00Z",
	}
	if got := f.invoiceLines(t, sub.ID); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines (the later TZ change must not re-clamp the open):\ngot:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
