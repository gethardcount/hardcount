package billing

import (
	"context"
	"database/sql"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
)

// Usage below zero: a usage bucket (the usage one price of a meter took over
// one window) whose total is below zero counts as 0, and the rest of the
// invoice is built. So one such bucket never stops the whole invoice, base
// fee included.
//
// Ingest accepts negative quantities as usage corrections, so corrections
// larger than a window's usage put its bucket below zero. A negative
// quantity has no price (domain.ComputeAmountCents refuses it). The usage
// store returns a meter total below zero, so a meter priced by one catch-all
// price, which is read as a meter total, follows the rule too. Every path
// that prices usage follows it:
//   - the period close;
//   - the cancel's final invoice;
//   - the preview;
//   - the live balance;
//   - the customer usage view.
//
// It is never silent on an invoice or an estimate:
//   - the preview and the usage view show a warning;
//   - the period close and the cancel log a WARN and write one
//     subscription.net_negative_usage audit row on the transaction that
//     commits the close or cancel (noteNetNegativeTx). So a rolled-back
//     close writes none, and a retried one writes one.
//
// The live balance counts the bucket as 0 without a warning.
//
// The row shows on the subscription's activity timeline with each meter, its
// amount below zero and the window it was priced over. A correction larger
// than the window's usage usually means an earlier invoice billed the usage
// it corrects, so that invoice may need a credit note.
//
// The rule applies to each bucket in each window: a meter whose buckets or
// windows have different signs bills its positive ones in full. A window is
// not always the billing period, and the row names each meter's window:
//   - a cancel prices usage up to the cancel;
//   - a window starts at the latest instant strictly inside its stretch at
//     which another subscription of the customer stopped billing the meter
//     (usageFloors.start), when there is one;
//   - a meter added or removed mid-period is priced over the part of the
//     period a plan pricing it was on the subscription.

// netNegativeUsage is the usage below zero, per meter id, that one period
// close or one cancel counted as 0. rateCloseUsage fills it while it builds
// the lines; the caller writes it on the transaction that commits that close
// or cancel (noteNetNegativeTx).
type netNegativeUsage map[string]netNegativeMeter

type netNegativeMeter struct {
	key      string
	name     string          // the meter's name, which the activity line shows
	qty      decimal.Decimal // below zero
	from, to time.Time       // the window it was priced over
}

// add records one usage bucket below zero (the usage one price of the meter
// took), priced over [from, to). A meter with several such buckets gets
// their sum, and the window that spans them all.
func (n netNegativeUsage) add(meterID, meterKey, meterName string, qty decimal.Decimal, from, to time.Time) {
	m, seen := n[meterID]
	m.key = meterKey
	m.name = meterName
	m.qty = m.qty.Add(qty)
	if !seen || from.Before(m.from) {
		m.from = from
	}
	if !seen || to.After(m.to) {
		m.to = to
	}
	n[meterID] = m
}

// noteNetNegativeTx writes the subscription.net_negative_usage audit row of
// one period close or cancel on tx, that close's or cancel's transaction.
// reason is the kind of invoice it bills, [periodStart, periodEnd) its
// billing period, and inv the invoice it made (zero when it made none).
// Each meter's from and to are the window its usage below zero was priced
// over, which can start after periodStart (see the header). A no-op when
// nothing was below zero or no audit logger is wired. An error fails the
// close or cancel, as a failed finalize audit row does (ADR-090).
func (e *Engine) noteNetNegativeTx(ctx context.Context, tx *sql.Tx, sub domain.Subscription, n netNegativeUsage, reason domain.InvoiceBillingReason, periodStart, periodEnd time.Time, inv domain.Invoice) error {
	if len(n) == 0 || e.auditLogger == nil {
		return nil
	}
	ids := make([]string, 0, len(n))
	for id := range n {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if n[ids[i]].key != n[ids[j]].key {
			return n[ids[i]].key < n[ids[j]].key
		}
		return ids[i] < ids[j]
	})
	meters := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		m := map[string]any{
			"meter_id":   id,
			"event_name": n[id].key,
			"quantity":   n[id].qty.String(),
			"from":       n[id].from.UTC().Format(time.RFC3339Nano),
			"to":         n[id].to.UTC().Format(time.RFC3339Nano),
		}
		if n[id].name != "" {
			// Store the meter's name as it is now: the activity timeline
			// shows a meter by its name, never its key (ADR-128 rule 5).
			m["meter_name"] = n[id].name
		}
		meters = append(meters, m)
	}
	meta := map[string]any{
		"meters":         meters,
		"billing_reason": string(reason),
		"period_start":   periodStart.UTC().Format(time.RFC3339),
		"period_end":     periodEnd.UTC().Format(time.RFC3339),
	}
	if inv.ID != "" {
		meta["invoice_id"] = inv.ID
		meta["invoice_number"] = inv.InvoiceNumber
	}
	return e.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionSubscriptionNetNegativeUsage,
		ResourceType:  "subscription",
		ResourceID:    sub.ID,
		ResourceLabel: sub.Code,
		Metadata:      meta,
	})
}
