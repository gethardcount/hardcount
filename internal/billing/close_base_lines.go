package billing

import (
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// closeBaseLine is one base-fee line a cycle close emits, with the plan it
// bills. The plan rides along so the operator preview can stamp its
// base_fee lines (PreviewLine.PlanID / BaseBillTiming) the way every other
// base_fee producer does.
type closeBaseLine struct {
	line domain.InvoiceLineItem
	plan domain.Plan
}

// closeBaseFeeLines returns the base-fee lines the period close bills for
// [periodStart, periodEnd]. The period close and the operator preview
// (previewCycle) both call it, so they prorate the same way:
//   - a calendar stub (a period shorter than a full cycle that ends on a
//     calendar boundary, such as the first of a month);
//   - a period that an earlier Hardcount release's plan change split.
//
// stretches is periodStretches over the period (the times sub was on each
// plan); plans must already hold
// sub's plan and every plan a stretch references. terminalCycleClose skips
// the upcoming in_advance base when a scheduled cancel fires at this
// boundary.
//
// ADR-031:
//   - in_advance: when sub's plan (after any change applied at this
//     boundary) bills in advance, one line for the upcoming period at that
//     plan. The period that just ended was paid at the previous boundary.
//   - in_arrears: one line per stretch on a plan billed in arrears, at its
//     plan's rate × (stretch_days / cycle_days). There are several
//     stretches only when an earlier Hardcount release changed the plan
//     mid-period.
//     A stretch on a plan billed in advance is skipped: BillOnCreateTx or the
//     previous cycle close already billed it.
func closeBaseFeeLines(sub domain.Subscription, stretches []planStretch, plans map[string]domain.Plan, periodStart, periodEnd time.Time, invoiceCurrency string, billingLoc *time.Location, terminalCycleClose bool) ([]closeBaseLine, error) {
	var out []closeBaseLine
	if line, ok, err := upcomingBaseLine(sub, plans[sub.PlanID], periodEnd, invoiceCurrency, billingLoc, terminalCycleClose); err != nil {
		return nil, err
	} else if ok {
		out = append(out, closeBaseLine{plan: plans[sub.PlanID], line: line})
	}
	period := domain.CyclePeriod{Start: periodStart, End: periodEnd, BillingTime: sub.BillingTime, Loc: billingLoc, StoredAnchor: sub.BillingAnchorDay}
	for _, st := range stretches {
		plan, ok := plans[st.planID]
		if !ok || plan.BaseAmountCents <= 0 || plan.BaseBillTiming == domain.BillInAdvance {
			continue
		}
		var one []domain.InvoiceLineItem
		var ignored int64
		if err := emitBaseSegmentLine(st, plan, period, invoiceCurrency, &one, &ignored); err != nil {
			return nil, err
		}
		for _, li := range one {
			out = append(out, closeBaseLine{line: li, plan: plan})
		}
	}
	return out, nil
}

// upcomingBaseLine is the line a cycle close bills for the period that
// starts at periodEnd when plan bills its base fee in advance. ok is false
// when it bills nothing: a plan billed in arrears, a zero fee, a scheduled
// cancel firing at this boundary (the customer won't use the period; usage
// on this invoice still captures the just-elapsed consumption), or an
// upcoming period under a day.
func upcomingBaseLine(sub domain.Subscription, plan domain.Plan, periodEnd time.Time, invoiceCurrency string, billingLoc *time.Location, terminalCycleClose bool) (domain.InvoiceLineItem, bool, error) {
	if plan.BaseBillTiming != domain.BillInAdvance || terminalCycleClose || plan.BaseAmountCents <= 0 {
		return domain.InvoiceLineItem{}, false, nil
	}
	baseStart := periodEnd
	// Label the line with the period the engine bills next:
	// NextBillingPeriodEnd follows billing_time, so a calendar subscription
	// shows the calendar-aligned period, not the day of month carried
	// forward.
	baseEnd := domain.NextBillingPeriodEnd(periodEnd, sub.BillingTime, plan.BillingInterval, billingLoc, sub.BillingAnchorDay)
	// Prorate an upcoming period shorter than a full plan cycle, such as the
	// calendar stub after a yearly-to-monthly plan change (from the yearly
	// end to the first of the next month), as BillOnCreateTx and
	// emitBaseSegmentLine do.
	advanceDays := roundDays(baseEnd.Sub(baseStart))
	// Skip an upcoming period under a day (ADR-091). An org-timezone change
	// (ADR-077) can move the next boundary a few hours past periodEnd;
	// roundDays makes that window 0 days, so the proration below would do
	// nothing and bill a full in-advance fee. The subscription returns to
	// whole-day boundaries on the next full cycle. emitBaseSegmentLine skips
	// segDays <= 0 the same way in arrears.
	if advanceDays <= 0 {
		return domain.InvoiceLineItem{}, false, nil
	}
	// The full cycle the upcoming period is prorated over. After an
	// org-timezone change (ADR-077) baseStart may not fall on the stored
	// anchor day. CycleDays then counts the cycle from baseStart: the days of
	// its month for a calendar monthly subscription, otherwise one plan
	// interval from its own day. So a shorter upcoming period prorates
	// instead of billing a full fee.
	fullCycleDays := domain.CyclePeriod{
		Start: baseStart, End: baseEnd, BillingTime: sub.BillingTime,
		Interval: plan.BillingInterval, Loc: billingLoc, StoredAnchor: sub.BillingAnchorDay,
	}.CycleDays()
	line, err := baseFeeLine(plan, baseFeeSpan{start: baseStart, end: baseEnd, days: advanceDays, cycleDays: fullCycleDays}, invoiceCurrency)
	if err != nil {
		return domain.InvoiceLineItem{}, false, err
	}
	return line, true, nil
}

// baseFeeSpan is the stretch of time a base-fee line bills: [start, end],
// days whole days long, in a cycle of cycleDays days.
type baseFeeSpan struct {
	start, end      time.Time
	days, cycleDays int
}

// baseFeeLine is the invoice line that bills plan's base fee once over span:
// the whole base amount, or days/cycleDays of it when 0 < days < cycleDays.
// A base fee is charged once per period, so the line's quantity is 1 and its
// unit amount is its amount.
func baseFeeLine(plan domain.Plan, span baseFeeSpan, currency string) (domain.InvoiceLineItem, error) {
	fee := plan.BaseAmountCents
	description := plan.Name + " - base fee"
	if span.days > 0 && span.days < span.cycleDays {
		var err error
		if fee, err = prorateCents(fee, span.days, span.cycleDays); err != nil {
			return domain.InvoiceLineItem{}, err
		}
		description = fmt.Sprintf("%s - base fee (prorated %d/%d days)", plan.Name, span.days, span.cycleDays)
	}
	return domain.InvoiceLineItem{
		LineType:           domain.LineTypeBaseFee,
		Description:        description,
		Quantity:           1,
		UnitAmountCents:    fee,
		AmountCents:        fee,
		TotalAmountCents:   fee,
		Currency:           currency,
		TaxCode:            plan.TaxCode,
		BillingPeriodStart: &span.start,
		BillingPeriodEnd:   &span.end,
	}, nil
}
