package invoice

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/logging"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// What a read adds to an invoice: its notice and its dates in the account's timezone.

// attachAttention computes the unified Attention surface from durable
// invoice fields plus the customer's payment-method status. Internal
// callers that read straight from the store (engine, scheduler,
// finalize path) skip this; only user-facing reads see the Attention
// field. Keeps the derivation single-source so handlers, webhook
// serializers, and hosted-invoice rendering all see the same shape.
//
// One invoice is a page of one: the same reads, the same classifier, as a
// list page (attachAttentionAll).
func (s *Service) attachAttention(ctx context.Context, inv domain.Invoice) domain.Invoice {
	return s.attachAttentionAll(ctx, []domain.Invoice{inv})[0]
}

// attentionFacts is what the attention classifier needs from outside the
// invoice row, read for a whole page at once. Before issue #1142 every row
// read its own facts — a payment-setup read (customer + payment methods), a
// Stripe-credential read and, for unpaid rows, customer and
// payment-page reads — each its own transaction. A 25-row page cost ~75-175
// transactions, ~110 ms. Batched, a page costs a fixed handful whatever its
// size. The per-row guards below decide WHICH ids join each batch, so a row
// pays for a read exactly when it did before.
type attentionFacts struct {
	stripeKey    domain.StripeKeyState                  // "" when the read failed
	paymentReady map[string]bool                        // customer id → ready payment method
	hasEmail     map[string]bool                        // customer id → email on file
	pageLive     map[string]bool                        // invoice id → hosted payment page live
	chargeHeld   map[string]bool                        // invoice id → a live charge hold
	refusedCard  map[string]string                      // invoice id → decline code that makes Retry the wrong offer for the default card
	toRefund     map[string]bool                        // invoice id → a payment to refund in Stripe; nil when the read failed
	dispute      map[string]domain.InvoiceDispute       // invoice id → newest lost dispute, else newest open chargeback
	refundReview map[string]domain.FlaggedStripeRefunds // invoice id → the refund made in Stripe its notice shows, and how many are flagged (StripeRefundsNeedingReview)
}

// attachAttentionAll decorates every invoice with its Attention, reading the
// outside facts once per tenant rather than once per row. List rows share one
// tenant; grouping keeps the reads tenant-scoped for any caller that doesn't.
func (s *Service) attachAttentionAll(ctx context.Context, invs []domain.Invoice) []domain.Invoice {
	byTenant := map[string][]int{}
	var order []string
	for i, inv := range invs {
		if _, ok := byTenant[inv.TenantID]; !ok {
			order = append(order, inv.TenantID)
		}
		byTenant[inv.TenantID] = append(byTenant[inv.TenantID], i)
	}
	for _, tenantID := range order {
		idx := byTenant[tenantID]
		page := make([]domain.Invoice, len(idx))
		for j, i := range idx {
			page[j] = invs[i]
		}
		facts := s.readAttentionFacts(ctx, tenantID, page)
		var tenantLoc *time.Location // read once per tenant, only if a row needs it
		for j, i := range idx {
			invs[i] = s.decorateInvoice(ctx, page[j], facts, &tenantLoc)
		}
	}
	return invs
}

// queuedWithNoCard is the precondition of the classifier's no-card notice:
// finalized, payment pending, queued for the automatic charge, and no ready
// payment method. The charge runs once a card is added.
func queuedWithNoCard(inv domain.Invoice, ready bool) bool {
	return !ready && inv.AutoChargePending && inv.Status == domain.InvoiceFinalized && inv.PaymentStatus == domain.PaymentPending
}

// readAttentionFacts reads one tenant's attention facts for a page of
// invoices. Every read is display-only: a read error leaves its fact false
// for the page, the same safe direction a per-row error took before.
func (s *Service) readAttentionFacts(ctx context.Context, tenantID string, page []domain.Invoice) attentionFacts {
	f := attentionFacts{}

	if tenantID != "" {
		// Livemode comes off ctx (auth middleware set it) — invoice
		// rows don't carry the column on the domain struct since the
		// DB trigger derives it from app.livemode at insert time. The
		// request that's reading the invoice is already mode-scoped,
		// so the ctx value matches the row's stored mode under RLS.
		// Tenant- and mode-wide, so one read covers the page.
		live, err := postgres.Livemode(ctx)
		if err == nil {
			f.stripeKey, err = s.stripeChecker.KeyStateFor(ctx, tenantID, live)
		}
		if err != nil {
			slog.Warn("invoice: attention could not read the Stripe connection", "error", err,
				"tenant_id", tenantID)
		}
	}

	if ids := distinct(page, func(inv domain.Invoice) string { return inv.CustomerID }); len(ids) > 0 {
		if ready, err := s.paymentMethods.PaymentReadyCustomers(ctx, tenantID, ids); err == nil {
			f.paymentReady = ready
		}
	}

	// Email presence drives the no_payment_method banner variant (the
	// collector's invoice email skips silently with no address, so the banner
	// must not claim it was sent). Read only for the finalized-unpaid-no-PM invoices
	// that actually reach that classifier branch. The guard is a cheap superset
	// of the classifier's no_payment_method precondition; a rare over-fetch
	// when a higher-priority reason (tax/payment failure) preempts it is
	// harmless. On a read error CustomerHasEmail stays false: the classifier's
	// false-branch copy states engine behavior rather than asserting the
	// customer's email state, so the banner is honest even when undetermined.
	if ids := distinct(page, func(inv domain.Invoice) string {
		if queuedWithNoCard(inv, f.paymentReady[inv.CustomerID]) {
			return inv.CustomerID
		}
		return ""
	}); len(ids) > 0 {
		if custs, err := s.customerReader.GetMany(ctx, tenantID, ids); err == nil {
			f.hasEmail = make(map[string]bool, len(custs))
			for _, c := range custs {
				f.hasEmail[c.ID] = c.Email != ""
			}
		}
	}

	// A refused card (#966), or a bank's request that the customer confirm
	// the payment, changes only the payment-failure notice, so only failed
	// invoices open for payment, unpaid top-ups among them, join the read. A
	// read error leaves it empty: the notice then shows the ordinary decline,
	// which still leads with Update payment method.
	if ids := distinct(page, func(inv domain.Invoice) string {
		if inv.OpenForPayment() && inv.PaymentStatus == domain.PaymentFailed {
			return inv.ID
		}
		return ""
	}); len(ids) > 0 {
		refused, err := s.cardRefusals.RetryBlockingDeclinesOnDefaultCards(ctx, tenantID, ids)
		if err != nil {
			slog.Warn("invoice: attention could not read refused cards", "error", err,
				"tenant_id", tenantID, "invoices", len(ids))
		}
		f.refusedCard = refused
	}

	// A live hosted payment page holds every Hardcount charge (ADR-068). Only an
	// unpaid invoice open for payment (domain.Invoice.OpenForPayment) can have
	// one that matters. A read error leaves it false: the banner then offers
	// Retry, which a live page refuses with a clear message.
	if ids := distinct(page, func(inv domain.Invoice) string {
		if inv.OpenForPayment() &&
			(inv.PaymentStatus == domain.PaymentPending || inv.PaymentStatus == domain.PaymentFailed) {
			return inv.ID
		}
		return ""
	}); len(ids) > 0 {
		if live, err := s.paymentPages.PaymentPagesLive(ctx, tenantID, ids); err == nil {
			f.pageLive = live
		}
	}

	// A charge hold on a failed invoice refuses its Retry (ADR-127), so only
	// failed invoices join the read. A read error leaves it false (logged):
	// the notice then offers Retry, which the server refuses with the hold's
	// message.
	if ids := distinct(page, func(inv domain.Invoice) string {
		if inv.OpenForPayment() && inv.PaymentStatus == domain.PaymentFailed {
			return inv.ID
		}
		return ""
	}); len(ids) > 0 {
		held, err := s.store.ChargesHeld(ctx, tenantID, ids)
		if err != nil {
			slog.WarnContext(ctx, "invoice: attention could not read charge holds", "error", err,
				"tenant_id", tenantID, "invoices", len(ids))
		}
		f.chargeHeld = held
	}

	// A second payment, or one on a voided invoice, keeps its notice until it
	// is refunded, so only invoices flagged with one join the read. A read
	// error leaves the map nil (logged), and the notice stays.
	if ids := distinct(page, func(inv domain.Invoice) string {
		if inv.HasPaymentToReturn() {
			return inv.ID
		}
		return ""
	}); len(ids) > 0 {
		toRefund, err := s.store.PaymentsToRefund(ctx, tenantID, ids)
		if err != nil {
			slog.Log(ctx, logging.ErrorLevel(ctx, err), "invoice: attention could not read payments to refund", "error", err,
				"tenant_id", tenantID, "invoices", len(ids))
		}
		f.toRefund = toRefund
	}

	// A lost dispute (#979), or a chargeback open on a top-up, can sit on any
	// invoice that took a payment, and a paid invoice is where it usually
	// does, so every non-draft row joins the read: one indexed query for the
	// page. A read error leaves the map empty and the notice off (logged);
	// the dispute itself stays on the invoice's timeline and in its disputes
	// list.
	if ids := distinct(page, func(inv domain.Invoice) string {
		if inv.Status != domain.InvoiceDraft {
			return inv.ID
		}
		return ""
	}); len(ids) > 0 {
		disputes, err := s.disputes.NoticeDisputesByInvoices(ctx, tenantID, ids)
		if err != nil {
			slog.Log(ctx, logging.ErrorLevel(ctx, err), "invoice: attention could not read disputes", "error", err,
				"tenant_id", tenantID, "invoices", len(ids))
		}
		f.dispute = disputes
	}

	// A refund made in Stripe that Hardcount flagged (ADR-134) sits on a paid
	// invoice, so every non-draft row joins the read: one indexed query for
	// the page. A read error leaves the notice off (logged); the refund stays
	// on the invoice's timeline and in its stripe-refunds list.
	if ids := distinct(page, func(inv domain.Invoice) string {
		if inv.Status != domain.InvoiceDraft {
			return inv.ID
		}
		return ""
	}); len(ids) > 0 {
		review, err := s.stripeRefunds.StripeRefundsNeedingReview(ctx, tenantID, ids)
		if err != nil {
			slog.Log(ctx, logging.ErrorLevel(ctx, err), "invoice: attention could not read refunds made in Stripe", "error", err,
				"tenant_id", tenantID, "invoices", len(ids))
		}
		f.refundReview = review
	}

	return f
}

// distinct collects the non-empty keys key returns over the page, each once,
// in first-seen order.
func distinct(page []domain.Invoice, key func(domain.Invoice) string) []string {
	seen := make(map[string]bool, len(page))
	var out []string
	for _, inv := range page {
		k := key(inv)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}

// readTopupDisputeFigures reads what a dispute notice on a top-up's own
// payment states: the loss's note, what its payment has left to return while the
// loss has none, or the unused credit while a chargeback is open. Only
// top-ups with a dispute on their own payment pay for the reads, almost none.
// A read error leaves the figure out (logged): the notice is display-only.
func (s *Service) readTopupDisputeFigures(ctx context.Context, inv domain.Invoice, atc *attentionContext) {
	lost, open := atc.LostDispute, atc.OpenChargeback
	onTopup := func(d *domain.InvoiceDispute) bool { return d != nil && d.OnTopupPayment(inv) }
	if !onTopup(lost) && !onTopup(open) {
		return
	}
	switch {
	case lost != nil && lost.CreditNoteID != "":
		notes, err := s.topupCredit.ListIssuedForInvoice(ctx, inv.TenantID, inv.ID)
		if err != nil {
			slog.WarnContext(ctx, "invoice: the lost notice could not read the top-up's credit notes", "invoice_id", inv.ID, "error", err)
		}
		atc.TopupNotes = notes
	case lost != nil && lost.LossTakesCredit(inv):
		leftToReturn, err := s.topupCredit.ReadAmountLeftToReturn(ctx, inv.TenantID, inv)
		if err != nil {
			slog.WarnContext(ctx, "invoice: the lost notice could not read what the top-up's payment has left to return", "invoice_id", inv.ID, "error", err)
		} else {
			atc.LeftToReturnCents = &leftToReturn
		}
	case open != nil:
		unused, err := s.topupCredit.UnusedCredit(ctx, inv.TenantID, inv.ID, s.clock.Now(ctx))
		if err != nil {
			slog.WarnContext(ctx, "invoice: the chargeback notice could not read the top-up's unused credit", "invoice_id", inv.ID, "error", err)
		} else {
			atc.UnusedCreditCents = &unused
		}
	}
}

// decorateInvoice sets one invoice's Attention and BillingPeriodDisplay
// from its row and the page's facts. tenantLoc caches
// the tenant's zone across the page.
func (s *Service) decorateInvoice(ctx context.Context, inv domain.Invoice, f attentionFacts, tenantLoc **time.Location) domain.Invoice {
	atc := attentionContext{HasPaymentMethod: inv.CustomerID != "" && f.paymentReady[inv.CustomerID]}
	if queuedWithNoCard(inv, atc.HasPaymentMethod) {
		atc.CustomerHasEmail = f.hasEmail[inv.CustomerID]
	}
	atc.PaymentPageOpen = f.pageLive[inv.ID]
	atc.OfferExpired = inv.TopupTooOld(s.clock.Now(ctx))
	atc.ChargeHeld = f.chargeHeld[inv.ID]
	atc.RetryBlockingDeclineCode = f.refusedCard[inv.ID]
	atc.AnomalyReturned = inv.HasPaymentToReturn() && f.toRefund != nil && !f.toRefund[inv.ID]
	if d, ok := f.dispute[inv.ID]; ok {
		if d.Status == domain.DisputeLost {
			atc.LostDispute = &d
		} else {
			atc.OpenChargeback = &d
		}
	}
	if r, ok := f.refundReview[inv.ID]; ok {
		atc.StripeRefundReview, atc.StripeRefundsFlagged = &r.Shown, r.Count
	}
	s.readTopupDisputeFigures(ctx, inv, &atc)
	atc.Location = s.displayZone(ctx, inv, tenantLoc)
	atc.StripeConnected = f.stripeKey == domain.StripeKeyConnected || f.stripeKey == domain.StripeKeyRefused
	atc.StripeKeyRefused = f.stripeKey == domain.StripeKeyRefused
	atc.InvoiceEmailOff = s.invoiceEmailOff
	atc.HostedPayOff = s.hostedPayOff
	atc.SetupLinkCopyOff = s.setupLinkCopyOff
	inv.Attention = classifyInvoiceAttention(inv, atc)

	inv.BillingPeriodDisplay = s.periodDisplay(ctx, inv, tenantLoc)
	return inv
}

// periodDisplay is the invoice's inclusive billing period ("Jun 1 – Jun 30",
// ADR-058 follow-up), computed on the read path. Storage stays half-open;
// this is the single backend-authored value every render surface (PDF,
// hosted, dashboard, list) shows, so the inclusive end can't drift across
// runtimes. It is anchored in the invoice's OWN billing TZ (denormalized onto
// the invoice at creation), not the live tenant TZ, so its days stay the same
// after the tenant changes its timezone; an invoice with none uses the
// tenant's, cached in tenantLoc.
func (s *Service) periodDisplay(ctx context.Context, inv domain.Invoice, tenantLoc **time.Location) string {
	return domain.FormatInclusivePeriod(inv.BillingPeriodStart, inv.BillingPeriodEnd, s.displayZone(ctx, inv, tenantLoc))
}

// invoiceZone is the zone a stored date of the invoice is worked out in: its
// own (ADR-077), else the tenant's for a row from before invoices carried
// one. Unlike the display zone, a failed tenant read is returned.
func (s *Service) invoiceZone(ctx context.Context, inv domain.Invoice) (*time.Location, error) {
	if inv.BillingTimezone != "" {
		return domain.LoadLocationOrUTC(inv.BillingTimezone), nil
	}
	return s.tenantZone(ctx, inv.TenantID)
}

// displayZone is the zone an invoice's dates are shown in: its own (ADR-077),
// else the tenant's, for a row from before invoices carried one. It reads the
// tenant's zone at most once into *tenantLoc, so a list page pays one settings
// read, not one per row.
//
// A failed read is shown in UTC: the display is worked out on every read and
// never stored, so the next read shows the tenant's zone again. invoiceZone,
// for a date that is stored, returns the error instead.
func (s *Service) displayZone(ctx context.Context, inv domain.Invoice, tenantLoc **time.Location) *time.Location {
	if inv.BillingTimezone != "" {
		return domain.LoadLocationOrUTC(inv.BillingTimezone)
	}
	if *tenantLoc == nil {
		loc, err := s.tenantZone(ctx, inv.TenantID)
		if err != nil {
			loc = time.UTC
		}
		*tenantLoc = loc
	}
	return *tenantLoc
}

// tenantZone is the tenant's billing timezone, UTC when it has none
// configured — matching ADR-058 / engine.tenantLocation. A failed read is
// returned, never taken as UTC: a date stored from it would be wrong.
func (s *Service) tenantZone(ctx context.Context, tenantID string) (*time.Location, error) {
	ts, err := s.settings.Get(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("read tenant settings for the billing zone: %w", err)
	}
	return domain.LoadLocationOrUTC(ts.Timezone), nil
}
