package invoice

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/activity"
	"github.com/gethardcount/hardcount/internal/platform/timeline"
)

// The invoice's Activity: one timeline from its audit rows, charge attempts, emails, credit notes, refunds and disputes.

// The order of rows that have the same time, such as a finalize and the charge
// it causes: a cause comes before its effect.
const (
	rankInvoiceCreated    = 10
	rankInvoiceFinalized  = 20
	rankChargeAttempt     = 25
	rankLifecycleTerminal = 60 // paid / voided / uncollectible
	// A top-up's payment adds its credit.
	rankCreditAdded = 61
	rankCreditNote  = 70
	// A credit note that left nothing due marked the invoice paid, so the paid
	// row follows it.
	rankPaidByNote = 71
	// A refund made in Stripe follows the payment it refunds (ADR-134).
	rankStripeRefund = 72
	// A dispute opens after the payment it disputes, and closes after it
	// opened.
	rankDisputeOpened = 74
	rankDisputeClosed = 76
	rankEmail         = 90 // last: an email follows the event it announces (ADR-104)
)

// lifecycleAuditRows finds the audit row of each step of an invoice's life,
// which says who did it (ADR-128). Creating, finalizing and voiding have an
// action of their own. A recorded payment, and a write-off from before those
// were removed, are updates, told apart by their metadata.
//
// Each step happens once, so the earliest row wins. The entries come newest
// first, so the loop runs backwards. A step without a row names no actor.
func lifecycleAuditRows(entries []domain.AuditEntry) map[string]domain.AuditEntry {
	out := map[string]domain.AuditEntry{}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		key := ""
		switch e.Action {
		case domain.AuditActionCreate:
			key = "invoice.created"
		case domain.AuditActionFinalize:
			key = "invoice.finalized"
		case domain.AuditActionVoid:
			key = "invoice.voided"
		case domain.AuditActionUpdate:
			switch e.Metadata["action"] {
			case "marked_uncollectible":
				key = "invoice.marked_uncollectible"
			case "payment_recorded":
				key = "invoice.paid"
			}
		}
		if _, seen := out[key]; key != "" && !seen {
			out[key] = e
		}
	}
	return out
}

// sortInvoiceTimeline orders the rows by exact time, then cause before effect,
// then as they were added.
func sortInvoiceTimeline(events []TimelineEvent) {
	timeline.SortStable(events,
		func(e TimelineEvent) time.Time { return e.sortAt },
		func(a, b TimelineEvent) bool { return a.tieRank < b.tieRank })
}

// TimelineEvent is one event of GET /v1/invoices/{id}/payment-timeline.
type TimelineEvent struct {
	Timestamp string `json:"timestamp"`
	// ID names the row, and stays the same on every read. A row with a record
	// of its own uses that record's ID. A step of the invoice's life gets one
	// made from the invoice's ID and the step. A time would not do, because
	// two rows can share one.
	ID              string `json:"id"`
	Source          string `json:"source"` // "stripe" / "lifecycle" / "email" / "credit_note" / "dispute" / "stripe_refund"
	EventType       string `json:"event_type"`
	Status          string `json:"status"`
	Description     string `json:"description"`
	Error           string `json:"error,omitempty"`
	AmountCents     *int64 `json:"amount_cents,omitempty"`
	Currency        string `json:"currency,omitempty"`
	PaymentIntentID string `json:"payment_intent_id,omitempty"`
	// sortAt and tieRank order the events (sortInvoiceTimeline) and are not
	// sent. sortAt is the exact time, because Timestamp drops the fraction of
	// a second. tieRank puts a cause before its effect.
	sortAt  time.Time
	tieRank int
	// Detail is a second line under the description, such as the card that
	// paid. Empty for none.
	Detail string `json:"detail,omitempty"`
	// Line is the row in the words every surface uses (ADR-128). The older
	// fields above are filled from it (fillFromLine), so a client that reads
	// only those shows the same words.
	Line activity.Line `json:"line"`
}

// fillFromLine gives the line its ID and time, and copies its words into the
// older fields: the title to Description, the details and the actor to Detail,
// the problem to Error and the tone to Status.
func (e *TimelineEvent) fillFromLine() {
	e.Line.ID = e.ID
	e.Line = activity.Stamp(e.Line, e.sortAt)
	e.Description = e.Line.Title
	e.Detail = activity.MetaText(e.Line)
	e.Error = e.Line.Problem
	e.Status = legacyStatus(e.Line.Tone)
	e.AmountCents, e.Currency = nil, ""
	if e.Line.Amount != nil {
		c := e.Line.Amount.Cents
		e.AmountCents, e.Currency = &c, e.Line.Amount.Currency
	}
}

// renderChargeAttempts adds a row for each charge attempt. Every payment row
// comes from here (ADR-103). It leaves out:
//
//   - an attempt that is pending, because the notice above the invoice shows
//     it;
//   - a success on a paid invoice, because the "Invoice paid" row tells it.
//     That row also covers an invoice paid without a charge;
//   - a success on a voided invoice, because its refund notice tells it.
//
// A success on an invoice that is neither paid nor voided is shown, because
// something is wrong there.
func renderChargeAttempts(events []TimelineEvent, attempts []domain.InvoiceChargeAttempt, inv domain.Invoice) []TimelineEvent {
	sawSucceeded := false
	for _, a := range attempts {
		if a.Outcome == domain.ChargeAttemptSucceeded {
			sawSucceeded = true
		}
		switch a.Outcome {
		case domain.ChargeAttemptFailed, domain.ChargeAttemptUnknown, domain.ChargeAttemptBelowMinimum:
		case domain.ChargeAttemptSucceeded:
			if inv.PaidAt != nil {
				// The paid lifecycle row owns this success's story.
				continue
			}
			if inv.Status == domain.InvoiceVoided {
				// The refund notice tells of a payment made on a voided
				// invoice.
				continue
			}
		default: // pending
			continue
		}
		events = append(events, chargeAttemptRow(a, inv))
	}
	// A card paid this invoice, so a successful attempt should exist. Log it
	// when there is none, because the timeline then shows no charge. An
	// invoice paid without a charge has no PaymentIntent and no attempt.
	if inv.PaidAt != nil && !sawSucceeded && inv.HasCardPayment() {
		slog.Warn("invoice is paid by card but has no succeeded charge attempt — payment row will be missing (ADR-103 single-source invariant)",
			"invoice_id", inv.ID, "stripe_payment_intent_id", inv.StripePaymentIntentID)
	}
	return events
}

// chargeAttemptRow is the row of one attempt, at the time the charge was made
// (effective_at).
func chargeAttemptRow(a domain.InvoiceChargeAttempt, inv domain.Invoice) TimelineEvent {
	return TimelineEvent{
		ID:              "attempt:" + a.ID,
		Timestamp:       a.EffectiveAt.Format(time.RFC3339),
		sortAt:          a.EffectiveAt,
		tieRank:         rankChargeAttempt,
		Source:          "payment",
		EventType:       "charge_attempt." + string(a.Outcome),
		PaymentIntentID: a.StripePaymentIntentID,
		Line:            attemptLine(a, inv),
	}
}

// formatPaymentCardDetail is the line under "Invoice paid", such as "via Visa
// •••• 4242", or empty when the invoice has no card details.
func formatPaymentCardDetail(brand, last4 string) string {
	if last4 == "" && brand == "" {
		return ""
	}
	display := brandDisplayName(brand)
	if display == "" {
		display = "card"
	}
	if last4 == "" {
		return "via " + display
	}
	return "via " + display + " •••• " + last4
}

// brandDisplayName is the name of a card brand as Stripe's own dashboard shows
// it, from Stripe's code, such as american_express. Stripe says it may add
// codes, so an unknown one is made readable by titleCaseSnake.
func brandDisplayName(brand string) string {
	switch strings.ToLower(brand) {
	case "visa":
		return "Visa"
	case "mastercard":
		return "Mastercard"
	case "amex", "american_express", "american express":
		return "American Express"
	case "discover":
		return "Discover"
	case "jcb":
		return "JCB"
	case "diners", "diners_club":
		return "Diners Club"
	case "unionpay", "union_pay":
		return "UnionPay"
	case "cartes_bancaires":
		return "Cartes Bancaires"
	case "eftpos_australia":
		return "Eftpos Australia"
	case "interac":
		return "Interac"
	case "other":
		return "Card"
	case "":
		return ""
	default:
		return titleCaseSnake(brand)
	}
}

// titleCaseSnake turns "cartes_bancaires" into "Cartes Bancaires".
func titleCaseSnake(s string) string {
	parts := strings.Split(s, "_")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + strings.ToLower(p[1:])
	}
	return strings.Join(parts, " ")
}

// metaNumber reads a number from an audit row's metadata. JSON gives a
// float64, and a row made in Go may have an int.
func metaNumber(m map[string]any, key string) (int64, bool) {
	switch v := m[key].(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	}
	return 0, false
}

func (h *Handler) paymentTimeline(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenantID := auth.TenantID(ctx)
	id := chi.URLParam(r, "id")

	inv, err := h.svc.Get(ctx, tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "invoice")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		return
	}

	// A draft has no activity yet, except an unpaid top-up: its link is sent,
	// and its card charged, while it is still a draft.
	if inv.Status == domain.InvoiceDraft && !inv.UnpaidTopup() {
		respond.JSON(w, http.StatusOK, map[string]any{"events": []TimelineEvent{}, "degraded": []string{}, "truncated": false})
		return
	}

	// When a source cannot be read, name it in degraded, and the page says so.
	// Without that, a timeline without email rows would look like an invoice
	// that was never emailed. truncated says that there may be more credit
	// notes than were read (CreditNoteLaneCap).
	degraded := []string{}
	truncated := false
	degradedLane := map[string]bool{}
	degrade := func(lane string, err error) {
		slog.ErrorContext(ctx, "payment timeline: lane degraded", "lane", lane, "invoice_id", inv.ID, "error", err)
		if !degradedLane[lane] {
			degradedLane[lane] = true
			degraded = append(degraded, lane)
		}
	}
	// auditRows reads the audit rows of one invoice or credit note. When that
	// fails, the rows that need them name no actor.
	auditRows := func(resourceType, resourceID string) []domain.AuditEntry {
		entries, err := h.auditStamps.ListByResource(ctx, tenantID, resourceType, resourceID)
		if err != nil {
			degrade("audit", err)
			return nil
		}
		return entries
	}

	// Read every source first, then make the rows.

	// The audit rows say who did each step of the invoice's life. The invoice
	// itself does not.
	lifecycle := lifecycleAuditRows(auditRows("invoice", inv.ID))

	// Credit notes. Only issued ones get a row.
	var cns []domain.CreditNote
	if list, err := h.creditNotes.List(ctx, tenantID, inv.ID); err != nil {
		degrade("credit_notes", err)
	} else {
		// At most CreditNoteLaneCap notes are read, so with that many there
		// may be more.
		if len(list) >= CreditNoteLaneCap {
			truncated = true
		}
		// The newest comes first. Reverse them, so that notes with the same
		// time keep the order they were made in.
		slices.Reverse(list)
		cns = list
	}

	// Customer emails.
	var emails []domain.CustomerEmail
	if list, err := h.emailEvents.ListByInvoice(ctx, tenantID, inv.ID, inv.InvoiceNumber); err != nil {
		degrade("emails", err)
	} else {
		emails = list
	}

	// Card disputes.
	disputes, derr := h.svc.ListDisputes(ctx, tenantID, inv.ID)
	if derr != nil {
		degrade("disputes", derr)
	}

	// Refunds made in Stripe outside Hardcount (ADR-134).
	stripeRefunds, srerr := h.svc.ListStripeRefunds(ctx, tenantID, inv.ID)
	if srerr != nil {
		degrade("stripe_refunds", srerr)
	}

	// The credit that a paid top-up gave.
	var grant *topupGrant
	if inv.IsPaidTopup() {
		if cents, expires, found, err := h.topupGrants.TopupGrant(ctx, tenantID, inv.ID); err != nil {
			degrade("credit", err)
		} else if found {
			grant = &topupGrant{cents: cents, expiresAt: expires}
		}
	}

	// Charge attempts.
	attempts, aerr := h.svc.ListChargeAttempts(ctx, tenantID, inv.ID)
	if aerr != nil {
		degrade("charge_attempts", aerr)
	}

	sub := h.subscriptionLink(ctx, tenantID, inv)

	// The audit rows of each issued credit note. The invoice's paid row and
	// the notes' own rows use them.
	cnAudit := map[string][]domain.AuditEntry{}
	for _, cn := range cns {
		if cn.Status == domain.CreditNoteIssued && cn.IssuedAt != nil {
			cnAudit[cn.ID] = auditRows("credit_note", cn.ID)
		}
	}

	events := lifecycleTimelineEvents(inv, lifecycle, sub, cns, cnAudit, grant)
	events = append(events, creditNoteTimelineEvents(cns, cnAudit)...)
	events = append(events, emailTimelineEvents(emails, cns)...)

	if derr == nil {
		events = append(events, disputeTimelineEvents(disputes)...)
	}

	if srerr == nil {
		events = append(events, stripeRefundTimelineEvents(stripeRefunds)...)
	}

	if aerr == nil {
		events = renderChargeAttempts(events, attempts, inv)
	}

	for i := range events {
		events[i].fillFromLine()
	}

	sortInvoiceTimeline(events)

	respond.JSON(w, http.StatusOK, map[string]any{"events": events, "degraded": degraded, "truncated": truncated})
}

// subscriptionLink links the invoice's subscription. It is nil when there is
// none, when the subscription is gone, or when it cannot be read; the row
// still says everything else.
func (h *Handler) subscriptionLink(ctx context.Context, tenantID string, inv domain.Invoice) *activity.Part {
	if inv.SubscriptionID == "" {
		return nil
	}
	label, err := h.subscriptions.SubscriptionLabel(ctx, tenantID, inv.SubscriptionID)
	if err != nil {
		if !errors.Is(err, errs.ErrNotFound) {
			slog.WarnContext(ctx, "payment timeline: subscription label lookup failed; rows carry no subscription link",
				"invoice_id", inv.ID, "subscription_id", inv.SubscriptionID, "error", err)
		}
		return nil
	}
	if label == "" {
		label = inv.SubscriptionID
	}
	p := activity.L(activity.LinkSubscription, inv.SubscriptionID, label)
	return &p
}

// lifecycleTimelineEvents makes the rows of the invoice's own life from its
// columns: created, finalized, voided, written off, paid, and the credit that
// a paid top-up added. lifecycle has the audit row of each step. cns and
// cnAudit show whether a credit note marked the invoice paid.
func lifecycleTimelineEvents(inv domain.Invoice, lifecycle map[string]domain.AuditEntry, sub *activity.Part, cns []domain.CreditNote, cnAudit map[string][]domain.AuditEntry, grant *topupGrant) []TimelineEvent {
	var events []TimelineEvent
	lifecycleActor := func(key string) *activity.Actor {
		if e, ok := lifecycle[key]; ok {
			return actorFrom(&e)
		}
		return nil
	}
	addLifecycle := func(idKind, eventType string, at time.Time, rank int, line activity.Line) {
		events = append(events, TimelineEvent{
			ID:        "lifecycle:" + idKind + ":" + inv.ID,
			Timestamp: at.Format(time.RFC3339),
			sortAt:    at,
			tieRank:   rank,
			Source:    "lifecycle",
			EventType: eventType,
			Line:      line,
		})
	}
	addLifecycle("created", "invoice.created", inv.CreatedAt, rankInvoiceCreated,
		createdLine(inv, lifecycleActor("invoice.created"), sub))
	// An operator's draft has IssuedAt from the start, so one voided as a
	// draft has it too, but was never finalized.
	if inv.IssuedAt != nil && !inv.VoidedBeforeIssue() {
		addLifecycle("finalized", "invoice.finalized", *inv.IssuedAt, rankInvoiceFinalized,
			finalizedLine(inv, lifecycleActor("invoice.finalized")))
	}
	if inv.VoidedAt != nil {
		addLifecycle("voided", "invoice.voided", *inv.VoidedAt, rankLifecycleTerminal,
			voidedLine(inv, lifecycleActor("invoice.voided")))
	}
	if inv.UncollectibleAt != nil {
		// The write-off's audit row has the amount. Without that row it is the
		// amount still due, unless the invoice was paid since; then nothing
		// says it.
		var writtenOff *int64
		if e, ok := lifecycle["invoice.marked_uncollectible"]; ok {
			if n, ok := metaNumber(e.Metadata, "amount_due_cents"); ok {
				writtenOff = &n
			}
		}
		if writtenOff == nil && inv.PaidAt == nil {
			n := inv.AmountDueCents
			writtenOff = &n
		}
		addLifecycle("uncollectible", "invoice.marked_uncollectible", *inv.UncollectibleAt, rankLifecycleTerminal,
			uncollectibleLine(inv, writtenOff, lifecycleActor("invoice.marked_uncollectible")))
	}
	if inv.PaidAt != nil {
		byNote, byNoteActor := paidByCreditNote(cns, cnAudit)
		var note string
		if e, ok := lifecycle["invoice.paid"]; ok {
			note, _ = e.Metadata["note"].(string)
		}
		actor := lifecycleActor("invoice.paid")
		if actor == nil {
			actor = byNoteActor
		}
		rank := rankLifecycleTerminal
		if byNote != nil {
			rank = rankPaidByNote
		}
		addLifecycle("paid", "invoice.paid", *inv.PaidAt, rank,
			paidLine(inv, note, actor, byNote))
		if grant != nil {
			addLifecycle("credit_added", "credit.added", *inv.PaidAt, rankCreditAdded,
				creditAddedLine(grant.cents, inv.Currency, grant.expiresAt))
		}
	}
	return events
}

// paidByCreditNote returns a link to the credit note that marked the invoice
// paid, and who issued it. Both are nil when none did. Only a note from before
// migration 00281 can have done so, and its audit row says it
// (marked_invoice_paid).
func paidByCreditNote(cns []domain.CreditNote, cnAudit map[string][]domain.AuditEntry) (byNote *activity.Part, byNoteActor *activity.Actor) {
	for _, cn := range cns {
		for _, e := range cnAudit[cn.ID] {
			if e.Action == "credit_note.issued" && e.Metadata["marked_invoice_paid"] == true {
				link := activity.L(activity.LinkCreditNote, cn.ID, cn.CreditNoteNumber)
				byNote = &link
				ec := e
				byNoteActor = actorFrom(&ec)
			}
		}
	}
	return byNote, byNoteActor
}

// creditNoteTimelineEvents makes a row for each issued credit note, and
// another when its failed card refund was returned another way.
func creditNoteTimelineEvents(cns []domain.CreditNote, cnAudit map[string][]domain.AuditEntry) []TimelineEvent {
	var events []TimelineEvent
	for _, cn := range cns {
		if cn.Status != domain.CreditNoteIssued || cn.IssuedAt == nil {
			continue
		}
		// The note's audit rows say who issued it, and why a card refund
		// failed.
		var issuedBy, markedBy *activity.Actor
		var refundFailure string
		var marked *domain.AuditEntry
		for _, e := range cnAudit[cn.ID] {
			switch {
			case e.Action == "credit_note.issued" && issuedBy == nil:
				ec := e
				issuedBy = actorFrom(&ec)
			case refundFailure == "" && e.Metadata["action"] == "refund_status_changed" && e.Metadata["refund_status"] == string(domain.RefundFailed):
				refundFailure, _ = e.Metadata["provider_failure_reason"].(string)
			case marked == nil && e.Metadata["action"] == "refund_returned_another_way":
				ec := e
				marked, markedBy = &ec, actorFrom(&ec)
			}
		}
		// Marking a failed card refund moves its amount to out_of_band. Show
		// the note as it was issued, with the card part and its failure, from
		// the mark's audit row. The mark gets a row of its own.
		asIssued := cn
		var markedCents int64
		if marked != nil {
			markedCents, _ = metaNumber(marked.Metadata, "refund_amount_cents")
			asIssued.RefundAmountCents, asIssued.OutOfBandAmountCents = markedCents, cn.OutOfBandAmountCents-markedCents
			asIssued.RefundStatus = domain.RefundFailed
		}
		events = append(events, TimelineEvent{
			ID:        "cn:" + cn.ID,
			Timestamp: cn.IssuedAt.Format(time.RFC3339),
			sortAt:    *cn.IssuedAt,
			tieRank:   rankCreditNote,
			Source:    "credit_note",
			EventType: "credit_note.issued",
			Line:      creditNoteLine(asIssued, issuedBy, refundFailure),
		})
		if cn.ReturnedAnotherWayAt != nil {
			events = append(events, TimelineEvent{
				ID:        "cn_returned:" + cn.ID,
				Timestamp: cn.ReturnedAnotherWayAt.Format(time.RFC3339),
				sortAt:    *cn.ReturnedAnotherWayAt,
				tieRank:   rankCreditNote,
				Source:    "credit_note",
				EventType: "credit_note.refund_returned_another_way",
				Line:      refundReturnedAnotherWayLine(cn, markedCents, markedBy),
			})
		}
	}
	return events
}

// emailTimelineEvents makes a row for each email to the customer about the
// invoice, whether it was sent, failed or was skipped. The email of a credit
// note links the note.
func emailTimelineEvents(emails []domain.CustomerEmail, cns []domain.CreditNote) []TimelineEvent {
	cnLinks := map[string]activity.Part{}
	for _, cn := range cns {
		if cn.CreditNoteNumber != "" {
			cnLinks[cn.CreditNoteNumber] = activity.L(activity.LinkCreditNote, cn.ID, cn.CreditNoteNumber)
		}
	}
	var events []TimelineEvent
	for _, evt := range emails {
		var cnLink *activity.Part
		if evt.EmailType == "credit_note" && evt.CreditNoteNumber != "" {
			p, ok := cnLinks[evt.CreditNoteNumber]
			if !ok {
				p = activity.T(evt.CreditNoteNumber)
			}
			cnLink = &p
		}
		line, ok := emailLine(evt, cnLink)
		if !ok {
			continue
		}
		events = append(events, TimelineEvent{
			ID:        "email:" + evt.ID,
			Timestamp: evt.EffectiveAt.Format(time.RFC3339),
			sortAt:    evt.EffectiveAt,
			tieRank:   rankEmail,
			Source:    "email",
			EventType: "email." + evt.EmailType,
			Line:      line,
		})
	}
	return events
}

// disputeTimelineEvents makes the rows of each dispute: when Stripe opened it,
// and when Stripe closed it, with the outcome.
func disputeTimelineEvents(disputes []domain.InvoiceDispute) []TimelineEvent {
	var out []TimelineEvent
	for _, d := range disputes {
		opened, closed := disputeLines(d)
		out = append(out, TimelineEvent{
			ID:              "dispute:opened:" + d.ID,
			Timestamp:       d.OpenedAt.Format(time.RFC3339),
			sortAt:          d.OpenedAt,
			tieRank:         rankDisputeOpened,
			Source:          "dispute",
			EventType:       domain.EventPaymentDisputeOpened,
			PaymentIntentID: d.StripePaymentIntentID,
			Line:            opened,
		})
		if closed == nil {
			continue
		}
		out = append(out, TimelineEvent{
			ID:              "dispute:closed:" + d.ID,
			Timestamp:       d.ClosedAt.Format(time.RFC3339),
			sortAt:          *d.ClosedAt,
			tieRank:         rankDisputeClosed,
			Source:          "dispute",
			EventType:       domain.EventPaymentDisputeClosed,
			PaymentIntentID: d.StripePaymentIntentID,
			Line:            *closed,
		})
	}
	return out
}

// stripeRefundTimelineEvents makes a row for each refund made in Stripe that
// no credit note records, at the time Stripe gives for it.
func stripeRefundTimelineEvents(refunds []domain.InvoiceStripeRefund) []TimelineEvent {
	var out []TimelineEvent
	for _, r := range refunds {
		if r.Outcome == domain.StripeRefundRecordedAsCreditNote {
			continue
		}
		out = append(out, TimelineEvent{
			ID:              "stripe_refund:" + r.ID,
			Timestamp:       r.RefundCreatedAt.Format(time.RFC3339),
			sortAt:          r.RefundCreatedAt,
			tieRank:         rankStripeRefund,
			Source:          "stripe_refund",
			EventType:       domain.EventPaymentRefundedInStripe,
			PaymentIntentID: r.StripePaymentIntentID,
			Line:            stripeRefundLine(r),
		})
	}
	return out
}
