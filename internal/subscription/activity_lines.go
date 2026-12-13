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

// Kinds of the subscription lines: the machine name of each event.
const (
	kindCreated        = "subscription.created"
	kindCanceled       = "subscription.canceled"
	kindBillingRetried = "subscription.billing_retried"
	kindUsageBelowZero = "subscription.usage_below_zero"
	// kindEarlierRelease is the kind of a row only an earlier release wrote
	// (earlierReleaseLine).
	kindEarlierRelease = "subscription.earlier_release"
	// kindChanged is the kind of the fallback line (changedFallback).
	// TestActivityLines_NoFallback fails if a token a writer emits gets it.
	kindChanged = "subscription.changed"
)

// earlierReleaseActions and earlierReleaseUpdates are the audit actions, and
// the metadata actions of update rows, that only earlier releases wrote: an
// activation, a scheduled cancel, spend thresholds, a plan change at the
// period's end or at once, an item or quantity change, a failed proration, a
// trial and a collection pause. Audit rows are kept for good, so each reads
// as one line (earlierReleaseLine), without the fallback's warning. The
// Audit log page shows each row's own facts.
var (
	earlierReleaseActions = map[string]bool{
		"activate":                            true,
		"subscription.item_updated":           true,
		"subscription.pending_change_applied": true,
		"subscription.proration_failed":       true,
		"subscription.threshold_crossed":      true,
		"subscription.threshold_deferred":     true,
	}
	earlierReleaseUpdates = map[string]bool{
		"billing_thresholds_cleared":      true,
		"billing_thresholds_set":          true,
		"cancel_cleared":                  true,
		"cancel_pending_item_plan_change": true,
		"cancel_scheduled":                true,
		"collection_paused":               true,
		"collection_resumed":              true,
		"item_added":                      true,
		"item_removed":                    true,
		"trial_ended":                     true,
		"trial_extended":                  true,
	}
)

// describeSubscriptionAction words one subscription audit row. The actor is
// the caller's: it comes from the audit row, not from its metadata.
func describeSubscriptionAction(action string, meta map[string]any) activity.Line {
	l := activity.Line{Tone: activity.ToneNeutral}
	switch action {
	case domain.AuditActionCreate:
		l.Kind, l.Title = kindCreated, "Subscription created"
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
		return describeUpdate(meta)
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
		if earlierReleaseActions[action] {
			return earlierReleaseLine()
		}
		return changedFallback("action", action)
	}
	return l
}

// describeUpdate words an AuditActionUpdate row, by its metadata "action".
func describeUpdate(meta map[string]any) activity.Line {
	a := metaString(meta, "action")
	switch {
	case a == domain.SubAuditBillingRetried:
		// The title matches the "Retry billing" button.
		l := activity.Line{Kind: kindBillingRetried, Title: "Billing retried", Tone: activity.ToneNeutral}
		if n, ok := metaInt(meta, "attempts_before"); ok && n > 0 {
			l.Detail = append(l.Detail, activity.Text(failedTriesText(n)))
		}
		return l
	case earlierReleaseUpdates[a]:
		return earlierReleaseLine()
	}
	return changedFallback("update action", a)
}

// earlierReleaseLine is the line of a row only an earlier release wrote
// (earlierReleaseActions).
func earlierReleaseLine() activity.Line {
	return activity.Line{Kind: kindEarlierRelease, Title: "Recorded in an earlier release", Tone: activity.ToneNeutral}
}

// changedFallback is the line of a row no case knows. It logs, because a
// writer emitting a token with no words is a bug the golden test should have
// caught.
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
