package subscription

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/activity"
)

// This file words the rows of the subscription timeline as activity lines
// (ADR-128). describeSubscriptionAction turns one audit row into an
// activity.Line: title, problem, meta line and tone. It reads no clock.
// activityTimeline sets the row's time and actor afterwards.

// lineLabels are the names a line shows for the objects its row names by id,
// looked up once per timeline.
type lineLabels struct {
	// plans maps a plan id to its name. A plan that could not be read shows
	// its id.
	plans map[string]string
}

func (lb lineLabels) plan(id string) string {
	return planLabel(id, lb.plans)
}

// Kinds of the subscription lines: the machine name of each event.
const (
	kindCreated             = "subscription.created"
	kindActivated           = "subscription.activated"
	kindCanceled            = "subscription.canceled"
	kindCancelScheduled     = "subscription.cancel_scheduled"
	kindCancelCleared       = "subscription.cancel_cleared"
	kindBillingRetried      = "subscription.billing_retried"
	kindThresholdsSet       = "subscription.spend_thresholds_set"
	kindThresholdsRemoved   = "subscription.spend_thresholds_removed"
	kindPlanChangeCanceled  = "subscription.plan_change_canceled"
	kindPlanChangeScheduled = "subscription.plan_change_scheduled"
	kindPlanChangeApplied   = "subscription.plan_change_applied"
	kindThresholdCrossed    = "subscription.spend_threshold_crossed"
	kindProrationNotApplied = "subscription.proration_not_applied"
	kindUsageBelowZero      = "subscription.usage_below_zero"
	// kindChanged is the kind of the fallback line (changedFallback) and of
	// the legacy rows worded below with no kind of their own.
	// TestActivityLines_NoFallback fails if an action a writer emits gets
	// this kind.
	kindChanged = "subscription.changed"
)

// describeSubscriptionAction words one subscription audit row (S-1 to S-25 in
// the activity line standard). The actor is the caller's: it comes from the
// audit row, not from its metadata.
func describeSubscriptionAction(action string, meta map[string]any, lb lineLabels) activity.Line {
	l := activity.Line{Tone: activity.ToneNeutral}
	switch action {
	case domain.AuditActionCreate:
		l.Kind, l.Title = kindCreated, "Subscription created"
	case domain.AuditActionActivate:
		// Words the activate rows earlier releases wrote when a draft
		// subscription was activated. No writer emits it now; the case stays
		// because audit rows stored by those releases still carry it.
		l.Kind, l.Title = kindActivated, "Subscription activated"
	case domain.AuditActionCancel:
		l.Kind, l.Title = kindCanceled, "Subscription canceled"
		if why := cancelWhy(meta); why != "" {
			l.Detail = append(l.Detail, activity.Text(why))
		}
		// Show "Prorated credit" on a cancel row with prorated_credit_cents,
		// written when a cancel gave back the unused part of a fee billed in
		// advance. No writer sets it now; stored rows of earlier releases
		// still carry it. The amount is on the credit note, so the line names
		// the credit only.
		if c, ok := metaInt(meta, "prorated_credit_cents"); ok && c > 0 {
			l.Detail = append(l.Detail, activity.Text("Prorated credit"))
		}
	case domain.AuditActionUpdate:
		return describeUpdate(meta, lb)
	case domain.AuditActionSubscriptionPlanChange:
		return describePlanChange(meta, lb)
	case domain.AuditActionSubscriptionPendingChangeApplied:
		l.Kind, l.Title = kindPlanChangeApplied, "Scheduled plan change applied"
		if p := planArrow(meta, lb); p != "" {
			l.Detail = append(l.Detail, activity.Text(p))
		}
	case domain.AuditActionSubscriptionThresholdCrossed:
		// Words the threshold-crossed rows of earlier releases, which invoiced
		// early when spend crossed a threshold. No writer emits it now; the
		// case stays because audit rows stored by those releases still carry
		// it. The invoice number is the one the row stored, as plain text.
		l.Kind, l.Title = kindThresholdCrossed, "Spend threshold crossed"
		if num := metaString(meta, "invoice_number"); num != "" {
			l.Detail = append(l.Detail, activity.Text("Invoice "+num+" issued early"))
		} else {
			l.Detail = append(l.Detail, activity.Text("Invoice issued early"))
		}
		if amt, ok := metaInt(meta, "amount_cents"); ok {
			l.Detail = append(l.Detail, activity.Segment{activity.M(amt, metaString(meta, "currency"))})
		}
	case domain.AuditActionSubscriptionThresholdDeferred:
		// Words the threshold-deferred rows of earlier releases with the
		// crossed line's kind and title. Such a row means a threshold was
		// crossed on a price that bills on peak usage, so nothing was invoiced
		// early and the period close billed it. No writer emits it now; the
		// case stays because audit rows stored by those releases still carry
		// it.
		l.Kind, l.Title = kindThresholdCrossed, "Spend threshold crossed"
		l.Detail = append(l.Detail, activity.Text("Billed at the end of the cycle, because this price bills on peak usage"))
	case domain.AuditActionSubscriptionProrationFailed:
		// Words a proration-failed row as a warning. The detail names the
		// plan, and the problem says what did not happen for the row's change
		// type. The raw error stays in the audit entry. Only earlier releases,
		// which changed items at once, wrote these rows. No writer emits them
		// now; the case stays because those rows are still stored.
		l.Kind, l.Title, l.Tone = kindProrationNotApplied, "Proration not applied", activity.ToneWarning
		ct := domain.ItemChangeType(metaString(meta, "change_type"))
		switch ct {
		case domain.ItemChangeTypeAdd, domain.ItemChangeTypeRemove:
			if p := metaString(meta, "plan_id"); p != "" {
				l.Detail = append(l.Detail, activity.Text(lb.plan(p)))
			}
		case domain.ItemChangeTypePlan:
			if p := planArrow(meta, lb); p != "" {
				l.Detail = append(l.Detail, activity.Text(p))
			}
		}
		l.Problem = prorationNotAppliedProblem(ct)
	case domain.AuditActionSubscriptionNetNegativeUsage:
		// Words a net-negative usage row as a warning that lists each meter.
		// Billing writes one when a meter's usage, after corrections, is below
		// zero: it counts that usage as 0 and builds the rest of the invoice
		// (billing.Engine.noteNetNegativeTx).
		l.Kind, l.Title, l.Tone = kindUsageBelowZero, "Usage below zero billed as zero", activity.ToneWarning
		for _, m := range belowZeroMeters(meta) {
			l.Detail = append(l.Detail, activity.Text(m))
		}
		l.Problem = "Usage corrections were larger than the usage they offset. If an earlier invoice billed that usage, grant the customer that amount as credit."
	default:
		return changedFallback("action", action)
	}
	return l
}

// describeUpdate words an AuditActionUpdate row, by its metadata "action".
func describeUpdate(meta map[string]any, lb lineLabels) activity.Line {
	l := activity.Line{Tone: activity.ToneNeutral}
	switch a := metaString(meta, "action"); a {
	case domain.SubAuditCancelScheduled:
		l.Kind, l.Title = kindCancelScheduled, "Cancellation scheduled"
		if seg := cancelScheduledWhen(meta); seg != nil {
			l.Detail = append(l.Detail, seg)
		}
	case domain.SubAuditCancelCleared:
		l.Kind, l.Title = kindCancelCleared, "Scheduled cancellation cleared"
	case domain.SubAuditBillingRetried:
		// The title matches the "Retry billing" button.
		l.Kind, l.Title = kindBillingRetried, "Billing retried"
		if n, ok := metaInt(meta, "attempts_before"); ok && n > 0 {
			l.Detail = append(l.Detail, activity.Text(failedTriesText(n)))
		}
	case domain.SubAuditThresholdsSet:
		// Words the thresholds-set rows of earlier releases, which had spend
		// thresholds. No writer emits it now; the case stays because audit
		// rows stored by those releases still carry it. The amount shows as
		// money in the currency the row stored, never as cents.
		l.Kind, l.Title = kindThresholdsSet, "Spend thresholds set"
		if amt, ok := metaInt(meta, "amount_gte"); ok && amt > 0 {
			l.Detail = append(l.Detail, activity.Segment{activity.M(amt, metaString(meta, "currency")), activity.T(" usage total")})
		}
		if n, ok := metaInt(meta, "item_threshold_count"); ok && n > 0 {
			l.Detail = append(l.Detail, activity.Text(fmt.Sprintf("%d item threshold%s", n, plural(int(n)))))
		}
	case domain.SubAuditThresholdsCleared:
		// Words the thresholds-cleared rows of earlier releases, which had
		// spend thresholds. No writer emits it now; the case stays because
		// audit rows stored by those releases still carry it.
		l.Kind, l.Title = kindThresholdsRemoved, "Spend thresholds removed"
	case domain.SubAuditPendingPlanChangeCanceled:
		l.Kind, l.Title = kindPlanChangeCanceled, "Scheduled plan change canceled"
	case "trial_ended":
		// This case and the next word the trial rows of earlier releases,
		// which had trials. No writer emits them now; the cases stay because
		// audit rows stored by those releases still carry them.
		l.Kind, l.Title = kindChanged, "Trial ended"
	case "trial_extended":
		l.Kind, l.Title = kindChanged, "Trial extended"
	case "collection_paused":
		// This case and the next word the collection rows of earlier
		// releases, which could pause collection. No writer emits them now;
		// the cases stay because audit rows stored by those releases still
		// carry them.
		l.Kind, l.Title = kindChanged, "Collection paused"
	case "collection_resumed":
		l.Kind, l.Title = kindChanged, "Collection resumed"
	case "item_added":
		// This case and the next word the item rows of earlier releases,
		// which changed a subscription's items at once. No writer emits them
		// now; the cases stay because audit rows stored by those releases
		// still carry them. describePlanChange words those releases' at-once
		// plan and quantity changes.
		l.Kind, l.Title = kindChanged, "Item added"
	case "item_removed":
		l.Kind, l.Title = kindChanged, "Item removed"
	default:
		return changedFallback("update action", a)
	}
	return l
}

// describePlanChange words an AuditActionSubscriptionPlanChange row.
func describePlanChange(meta map[string]any, lb lineLabels) activity.Line {
	l := activity.Line{Tone: activity.ToneNeutral}
	switch a := metaString(meta, "action"); a {
	case domain.SubAuditPlanChangeScheduled:
		if immediate, _ := meta["immediate"].(bool); immediate {
			// Words an at-once plan change. Only earlier releases, which
			// changed plans at once, wrote these rows. No writer emits them
			// now; the case stays because those rows are still stored.
			l.Kind, l.Title = kindChanged, "Plan changed"
			break
		}
		// Words a scheduled change as "Plan change scheduled", with its own
		// kind: the plan has not changed yet. The detail says when, such as
		// "Starter → Pro at renewal on <time>".
		arrow := planArrow(meta, lb)
		l.Kind, l.Title = kindPlanChangeScheduled, "Plan change scheduled"
		when := "At renewal"
		switch newPlan := metaString(meta, "new_plan_id"); {
		case arrow != "":
			when = arrow + " at renewal"
		case newPlan != "":
			// Name only the new plan when the row has no old_plan_id. Rows
			// written before the old plan was recorded have none.
			when = "To " + lb.plan(newPlan) + " at renewal"
		}
		if t, ok := metaTime(meta, "effective_at"); ok {
			l.Detail = append(l.Detail, activity.Segment{activity.T(when + " on "), activity.At(t)})
		} else {
			l.Detail = append(l.Detail, activity.Text(when))
		}
	case "item_quantity_changed":
		// Words an at-once quantity change. Only earlier releases, which
		// changed items at once, wrote these rows. No writer emits them now;
		// the case stays because those rows are still stored.
		l.Kind, l.Title = kindChanged, "Quantity changed"
	default:
		return changedFallback("plan change action", a)
	}
	return l
}

// changedFallback is S-16: a row no case knows. It logs, because a writer
// emitting a token with no words is a bug the golden test should have caught.
func changedFallback(what, token string) activity.Line {
	slog.Warn("subscription timeline: audit row with no words", "token_kind", what, "token", token)
	return activity.Line{Kind: kindChanged, Title: "Subscription changed", Tone: activity.ToneNeutral}
}

// cancelWhy says why a subscription was canceled when no person did it. Only
// earlier releases wrote such a row: a cancel scheduled for the period's end,
// or payment retries that ran out (removed in migration 00278). A person's or
// API key's cancel needs no why; the actor says who.
func cancelWhy(meta map[string]any) string {
	switch metaString(meta, "canceled_by") {
	case "schedule":
		return "Scheduled cancellation"
	case "dunning":
		return "Payment retries ran out"
	}
	return ""
}

// cancelScheduledWhen returns the meta line of a "Cancellation scheduled"
// row, which only earlier releases wrote: when the cancellation was set to
// take effect, which a later row may have cleared.
//   - A row with cancel_at shows "On <date>": a cancel on a date.
//   - A row with cancel_at_period_end shows "At the end of its period", with
//     cancel_effective_at in brackets when the row has it.
//   - Any other row gets no meta line (nil).
func cancelScheduledWhen(meta map[string]any) activity.Segment {
	if t, ok := metaTime(meta, "cancel_at"); ok {
		return activity.Segment{activity.T("On "), activity.At(t)}
	}
	atPeriodEnd, _ := meta["cancel_at_period_end"].(bool)
	if !atPeriodEnd {
		return nil
	}
	label := "At the end of its period"
	if t, ok := metaTime(meta, "cancel_effective_at"); ok {
		return activity.Segment{activity.T(label + " ("), activity.At(t), activity.T(")")}
	}
	return activity.Text(label)
}

// prorationNotAppliedProblem says what did not happen when an item change's
// proration failed, and what to do about it.
func prorationNotAppliedProblem(ct domain.ItemChangeType) string {
	switch ct {
	case domain.ItemChangeTypeAdd:
		return "The item was added, but its prorated charge was not billed. Hardcount will not retry it; bill it with a one-off invoice."
	case domain.ItemChangeTypeRemove:
		return "The item was removed, but its prorated credit was not issued. Grant it to the customer as credit by hand."
	case domain.ItemChangeTypePlan:
		return "The plan changed, but the prorated difference was not billed or credited."
	case domain.ItemChangeTypeQuantity:
		return "The quantity changed, but the prorated difference was not billed or credited."
	}
	return "The change was made, but its prorated amount was not billed or credited."
}

// planArrow is "Starter → Pro" from a row's old and new plan ids; empty when
// either is missing.
func planArrow(meta map[string]any, lb lineLabels) string {
	oldPlan, newPlan := metaString(meta, "old_plan_id"), metaString(meta, "new_plan_id")
	if oldPlan == "" || newPlan == "" {
		return ""
	}
	return lb.plan(oldPlan) + " → " + lb.plan(newPlan)
}

// belowZeroMeters lists each meter of a net-negative usage row as its name
// and its amount below zero. The name is meter_name, else event_name, else
// meter_key. Rows written by earlier builds of main may have no meter_name,
// or carry the event name as meter_key. The fallbacks keep naming the
// meters on an install upgraded from such a build.
func belowZeroMeters(meta map[string]any) []string {
	var out []string
	ms, _ := meta["meters"].([]any)
	for _, m := range ms {
		mm, _ := m.(map[string]any)
		name := metaString(mm, "meter_name")
		if name == "" {
			name = metaString(mm, "event_name")
		}
		if name == "" {
			name = metaString(mm, "meter_key")
		}
		if qty := metaString(mm, "quantity"); name != "" && qty != "" {
			out = append(out, name+" "+qty)
		}
	}
	return out
}

func failedTriesText(n int64) string {
	if n == 1 {
		return "After 1 failed try"
	}
	return fmt.Sprintf("After %d failed tries", n)
}

// metaString reads a string from audit metadata.
func metaString(meta map[string]any, key string) string {
	s, _ := meta[key].(string)
	return s
}

// metaInt reads a whole number from audit metadata: float64 after the audit
// store's JSON round trip, an integer type straight from a writer's map.
func metaInt(meta map[string]any, key string) (int64, bool) {
	switch v := meta[key].(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil
	}
	return 0, false
}

// metaTime reads an instant from audit metadata: an RFC 3339 string after
// the JSON round trip, a time.Time straight from a writer's map.
func metaTime(meta map[string]any, key string) (time.Time, bool) {
	switch v := meta[key].(type) {
	case time.Time:
		return v, !v.IsZero()
	case string:
		t, err := time.Parse(time.RFC3339Nano, v)
		return t, err == nil && !t.IsZero()
	}
	return time.Time{}, false
}

// legacyStatus returns the line's tone as the word the timeline's older
// `status` field carries: succeeded, failed, warning or neutral. The
// dashboard's subscription page colors each row's dot from it.
func legacyStatus(t activity.Tone) string {
	switch t {
	case activity.ToneSuccess:
		return "succeeded"
	case activity.ToneFailure:
		return "failed"
	case activity.ToneWarning:
		return "warning"
	}
	return "neutral"
}

// legacyDetail returns the line's Detail, the meta line before the actor, as
// the older `detail` and `detail_timestamp` fields. The dashboard shows the
// actor from actor_name, and prints detail_timestamp after detail in the
// account's timezone. So when the last segment holds a time part:
//   - the time becomes detail_timestamp;
//   - the text before it, with a trailing " (" trimmed, is the last part of
//     detail ("On" from "On <date>");
//   - the parts after it, such as a closing ")", are left out.
//
// Segments are joined with " · ".
func legacyDetail(l activity.Line) (string, string) {
	var segs []string
	ts := ""
	for i, s := range l.Detail {
		last := i == len(l.Detail)-1
		at := -1
		if last {
			for j, p := range s {
				if p.Time != nil {
					at = j
					break
				}
			}
		}
		if at < 0 {
			if txt := activity.SegmentText(s); txt != "" {
				segs = append(segs, txt)
			}
			continue
		}
		ts = s[at].Time.UTC().Format(time.RFC3339)
		if before := strings.TrimRight(activity.SegmentText(s[:at]), " ("); before != "" {
			segs = append(segs, before)
		}
	}
	return strings.Join(segs, " · "), ts
}
