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

// Causal tie-ranks for same-instant timeline cascades (one action's
// writes share its instant, such as a finalize and the charge it causes;
// the rank encodes their causal order so ties never
// render effect-before-cause). Gaps left for future event kinds.
const (
	rankInvoiceCreated    = 10
	rankInvoiceFinalized  = 20
	rankChargeAttempt     = 25
	rankLifecycleTerminal = 60 // paid / voided / uncollectible
	// A top-up's credit is added by its payment, in the same transaction.
	rankCreditAdded = 61
	rankCreditNote  = 70
	// A credit note that left nothing due marks the invoice paid in its own
	// transaction: the paid row follows the note that caused it.
	rankPaidByNote = 71
	// A refund made in Stripe follows the payment it refunds (ADR-134).
	rankStripeRefund = 72
	// A dispute opens after the payment it disputes, and closes after it
	// opened.
	rankDisputeOpened = 74
	rankDisputeClosed = 76
	rankEmail         = 90 // last: an email follows the event it announces (ADR-104)
)

// lifecycleAuditRows joins an invoice's audit entries to the lifecycle
// event types they transition (ADR-104 Invariant A, corrected boundary №2;
// ADR-128 rule 4). EXACT keys only: the top-level action for
// create/finalize/void, the frozen-vocabulary metadata discriminator for
// the two update-flavored transitions (ADR-090 froze the action set, so
// record-payment, and a write-off before write-offs were removed, ride
// action=update). Earliest
// row wins — each transition happens once, and Query returns
// newest-first, so the walk runs backwards. A transition with no audit
// row is simply absent: its timeline row names no actor, honest for
// pre-audit history.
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

// sortInvoiceTimeline orders the invoice's rows by the full-precision
// instant, then the causal rank, then insertion order (callers append
// sources oldest-first).
func sortInvoiceTimeline(events []TimelineEvent) {
	timeline.SortStable(events,
		func(e TimelineEvent) time.Time { return e.sortAt },
		func(a, b TimelineEvent) bool { return a.tieRank < b.tieRank })
}

// TimelineEvent is one event of GET /v1/invoices/{id}/payment-timeline.
type TimelineEvent struct {
	Timestamp string `json:"timestamp"`
	// ID is a stable per-row key for the SPA. Source rows use their own
	// row id (outbox id, attempt id, credit-note id);
	// synthesized lifecycle rows derive a deterministic one from the
	// invoice id + kind. Composite timestamp keys collided the moment
	// rows shared an instant (ADR-104).
	ID              string `json:"id"`
	Source          string `json:"source"` // "stripe" / "lifecycle" / "email" / "credit_note" / "dispute" / "stripe_refund"
	EventType       string `json:"event_type"`
	Status          string `json:"status"`
	Description     string `json:"description"`
	Error           string `json:"error,omitempty"`
	AmountCents     *int64 `json:"amount_cents,omitempty"`
	Currency        string `json:"currency,omitempty"`
	PaymentIntentID string `json:"payment_intent_id,omitempty"`
	// sortAt and tieRank order the events and are never serialized
	// (sortInvoiceTimeline). sortAt is the full-precision instant, because
	// Timestamp drops the fraction of a second. tieRank puts a cause before
	// its effect when both share an instant: a failed charge, then the email
	// about it.
	sortAt  time.Time
	tieRank int
	// Detail is a sub-line rendered beneath the row's main
	// description. Used today on invoice.paid for the payment
	// instrument ("via Visa •••• 4242"); generic enough that
	// future event types can attach their own context. Empty = no
	// sub-line. ADR-020.
	Detail string `json:"detail,omitempty"`
	// Line is the row as the activity line standard words it (ADR-128).
	// Description, Detail, Error, Status, AmountCents and Currency above
	// are filled from it (fillFromLine), so a client that reads only the
	// older fields shows the same words.
	Line activity.Line `json:"line"`
}

// fillFromLine stamps the line's id and time and copies its words into the
// older fields: the title is the description, the meta line (detail parts
// and actor) is the detail, the problem is the error, the tone is the
// status, and the line's amount is the row's amount.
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

// renderChargeAttempts renders the charge-attempt facts — the single
// source of payment rows on the timeline (ADR-103).
//
// One suppression: a SUCCEEDED attempt on a paid invoice defers to the
// "Invoice paid" lifecycle row. That row is the superset — an invoice can
// also become paid with no charge at all (credits, an offline payment, a $0
// total) — so it owns the success story.
//
// `pending` attempts never render (in flight; the attention banner owns
// that), and a succeeded attempt on a NOT-paid invoice does render —
// that shape is an anomaly worth seeing — unless the invoice is voided:
// its refund notice owns a payment made on it.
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
				// A voided invoice is never paid: its refund notice owns a
				// payment made on it.
				continue
			}
		default: // pending
			continue
		}
		events = append(events, chargeAttemptRow(a, inv))
	}
	// Tripwire (ADR-103): a card-paid invoice with no succeeded attempt
	// means the one owner of payment rows is missing its fact — the
	// timeline will simply show no charge. Settlements with no charge
	// (offline payment, credit-covered, $0) have no PaymentIntent and
	// legitimately no attempt.
	if inv.PaidAt != nil && !sawSucceeded && inv.HasCardPayment() {
		slog.Warn("invoice is paid by card but has no succeeded charge attempt — payment row will be missing (ADR-103 single-source invariant)",
			"invoice_id", inv.ID, "stripe_payment_intent_id", inv.StripePaymentIntentID)
	}
	return events
}

// chargeAttemptRow renders one attempt at the instant its action decided
// (effective_at), in both modes.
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

// formatPaymentCardDetail produces the sub-line shown under the
// "Invoice paid" row, e.g. "via Visa •••• 4242". Returns empty
// when card details aren't on the invoice — graceful: no
// sub-line. Brand titlecased per Stripe convention
// (visa→Visa, mastercard→Mastercard). ADR-020.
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

// brandDisplayName converts Stripe's enum-form card brand to the
// title-cased form operators read on the dashboard. Mirrors
// Stripe's own display names so the timeline matches what
// operators see in the Stripe dashboard.
//
// Stripe's PaymentMethodCard.DisplayBrand returns one of: visa,
// mastercard, american_express, cartes_bancaires, diners_club,
// discover, eftpos_australia, interac, jcb, union_pay, other —
// "and may contain more values in the future" per the SDK
// comment. Unknown values fall through to a defensive
// title-case so a future-Stripe addition doesn't render as
// "cartes_bancaires" in the dashboard.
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
		// Unknown brand — title-case each underscore-separated
		// segment so a future-Stripe value renders legibly without
		// requiring a Hardcount release.
		return titleCaseSnake(brand)
	}
}

// titleCaseSnake turns "cartes_bancaires" into "Cartes Bancaires"
// for unrecognised brands. Defensive default so new Stripe
// networks render passably.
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

// metaNumber reads a number an audit row's metadata carries (JSON decodes
// it as float64; a row built in Go may hold an int).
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

	// A draft has no activity yet, except an unpaid top-up: its link is sent
	// and its card charged before its payment issues it.
	if inv.Status == domain.InvoiceDraft && !inv.UnpaidTopup() {
		respond.JSON(w, http.StatusOK, map[string]any{"events": []TimelineEvent{}, "degraded": []string{}, "truncated": false})
		return
	}

	// Lane-degradation disclosure (2026-07-19 audit, finding 4): a
	// side-lane fetch failure used to be swallowed (`if err == nil`) — the
	// lane silently vanished, and a timeline missing its email rows is
	// indistinguishable from an invoice that never sent one. The core
	// lifecycle rows come from the invoice row itself (a failure there
	// 500s above); side lanes degrade LOUDLY instead: named in `degraded`,
	// logged, and bannered by the UI. `truncated` discloses the one capped
	// lane (credit notes, CreditNoteLaneCap).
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
	// auditRows reads one resource's audit trail; a failure degrades the
	// audit lane (once) and the rows it would have enriched name no actor.
	auditRows := func(resourceType, resourceID string) []domain.AuditEntry {
		entries, err := h.auditStamps.ListByResource(ctx, tenantID, resourceType, resourceID)
		if err != nil {
			degrade("audit", err)
			return nil
		}
		return entries
	}

	// ── Read every source first, in lane order; build rows after. ──

	// The invoice's audit rows: its lifecycle rows' actors (ADR-128 rule
	// 4). Lifecycle rows derive from invoice state columns, so their actor
	// lives only in the audit log.
	lifecycle := lifecycleAuditRows(auditRows("invoice", inv.ID))

	// Credit notes. Issued notes only — drafts aren't activity yet, voided
	// notes vanish from the story the same way Stripe's do.
	var cns []domain.CreditNote
	if list, err := h.creditNotes.List(ctx, tenantID, inv.ID); err != nil {
		degrade("credit_notes", err)
	} else {
		// The lister fetches at most CreditNoteLaneCap notes; at the
		// cap we can't know what fell off, only that something may
		// have (the interface carries no total).
		if len(list) >= CreditNoteLaneCap {
			truncated = true
		}
		// Store returns created_at DESC — reverse so residual
		// exact-tie insertion order is causal (oldest first).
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

	// Card disputes (#979).
	disputes, derr := h.svc.ListDisputes(ctx, tenantID, inv.ID)
	if derr != nil {
		degrade("disputes", derr)
	}

	// Refunds made in Stripe outside Hardcount (ADR-134).
	stripeRefunds, srerr := h.svc.ListStripeRefunds(ctx, tenantID, inv.ID)
	if srerr != nil {
		degrade("stripe_refunds", srerr)
	}

	// The credit a paid top-up granted, in its payment's transaction.
	var grant *topupGrant
	if inv.IsPaidTopup() {
		if cents, expires, found, err := h.topupGrants.TopupGrant(ctx, tenantID, inv.ID); err != nil {
			degrade("credit", err)
		} else if found {
			grant = &topupGrant{cents: cents, expiresAt: expires}
		}
	}

	// Charge attempts: the one owner of payment rows (ADR-103).
	attempts, aerr := h.svc.ListChargeAttempts(ctx, tenantID, inv.ID)
	if aerr != nil {
		degrade("charge_attempts", aerr)
	}

	sub := h.subscriptionLink(ctx, tenantID, inv)

	// Each issued credit note's audit trail. The invoice's paid row and the
	// credit-note rows both use it.
	cnAudit := map[string][]domain.AuditEntry{}
	for _, cn := range cns {
		if cn.Status == domain.CreditNoteIssued && cn.IssuedAt != nil {
			cnAudit[cn.ID] = auditRows("credit_note", cn.ID)
		}
	}

	// ── Rows ──

	events := lifecycleTimelineEvents(inv, lifecycle, sub, cns, cnAudit, grant)
	events = append(events, creditNoteTimelineEvents(cns, cnAudit)...)
	events = append(events, emailTimelineEvents(emails, cns)...)

	// Card disputes: an opened row at Stripe's creation time, and a closed
	// row once Stripe closes it.
	if derr == nil {
		events = append(events, disputeTimelineEvents(disputes)...)
	}

	// Refunds made in Stripe that no credit note records: one row at
	// Stripe's own time. A recorded one shows as its credit note's row.
	if srerr == nil {
		events = append(events, stripeRefundTimelineEvents(stripeRefunds)...)
	}

	// Payments render from ONE owner: the charge-attempt facts (ADR-103).
	if aerr == nil {
		events = renderChargeAttempts(events, attempts, inv)
	}

	for i := range events {
		events[i].fillFromLine()
	}

	// Full-precision ascending with CAUSAL tie ranks — see
	// sortInvoiceTimeline.
	sortInvoiceTimeline(events)

	respond.JSON(w, http.StatusOK, map[string]any{"events": events, "degraded": degraded, "truncated": truncated})
}

// subscriptionLink is the link part to the invoice's subscription, or nil
// when it has none or the subscription is gone. A failed lookup draws no
// link: the row still says everything else.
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

// lifecycleTimelineEvents renders the invoice's own life, from its columns:
// created, finalized, voided, written off, paid, and the credit a paid top-up
// added. An invoice no charge has touched yet still shows how it began.
// lifecycle holds the audit row of each step (lifecycleAuditRows): who did it,
// the amount written off and the note of a payment. cns and cnAudit say
// whether a credit note marked the invoice paid.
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
	// An operator's draft has IssuedAt from creation; one voided before issue
	// was never finalized.
	if inv.IssuedAt != nil && !inv.VoidedBeforeIssue() {
		addLifecycle("finalized", "invoice.finalized", *inv.IssuedAt, rankInvoiceFinalized,
			finalizedLine(inv, lifecycleActor("invoice.finalized")))
	}
	// (Removed: synthetic "Payment deadline" event keyed off due_at.
	// Activity is for things that happened. The deadline is already
	// surfaced in the invoice header and the attention banner's `DueBy`
	// line.)
	if inv.VoidedAt != nil {
		addLifecycle("voided", "invoice.voided", *inv.VoidedAt, rankLifecycleTerminal,
			voidedLine(inv, lifecycleActor("invoice.voided")))
	}
	if inv.UncollectibleAt != nil {
		// The amount written off is what the write-off's own audit row
		// recorded. Without that row, the amount still due is it — unless
		// the invoice was paid since, when nothing on record says it.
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
// paid, and who issued it. Both are nil when no note did. The note's own audit
// row says that it did (marked_invoice_paid). Only notes from before migration
// 00281 have it (ADR-061 amendment 2026-10-19).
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

// creditNoteTimelineEvents renders each issued credit note at its issued_at,
// and a row of its own when its failed card refund was returned another way.
// The page's settlement section shows the same notes channel by channel; here
// they have their place in time. Drafts and voided notes have no row.
func creditNoteTimelineEvents(cns []domain.CreditNote, cnAudit map[string][]domain.AuditEntry) []TimelineEvent {
	var events []TimelineEvent
	for _, cn := range cns {
		if cn.Status != domain.CreditNoteIssued || cn.IssuedAt == nil {
			continue
		}
		// The issue row is written in the note's issuing transaction (ADR-090), so
		// every issued note has one: it names who issued it. A failed card
		// refund's provider reason is on its refund_status_changed row.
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
		// A failed card refund marked as returned another way moved to
		// out_of_band. Its note's row stays as it was issued, with the card
		// part and its failure, read back from the mark's row, and the mark
		// gets a row of its own.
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

// emailTimelineEvents renders each email to the customer about the invoice,
// whether it was sent, failed or was skipped. A credit note's email links the
// note.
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

// disputeTimelineEvents renders each dispute as the rows it has earned so
// far: "Payment disputed" when Stripe opened it, and "Dispute closed" with
// its outcome once Stripe closed it.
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

// stripeRefundTimelineEvents renders each refund made in Stripe that no
// credit note records as one row at the refund's creation time, a
// real-world Stripe instant.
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
