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

// attachAttention adds the notice and the displayed dates to one invoice, as
// attachAttentionAll does for a page. Call it where a person reads the
// invoice. Code that only works on the invoice skips it.
func (s *Service) attachAttention(ctx context.Context, inv domain.Invoice) domain.Invoice {
	return s.attachAttentionAll(ctx, []domain.Invoice{inv})[0]
}

// attentionFacts is what the notices of a page of invoices depend on beside
// the invoices themselves. Each fact is read once for the whole page, for the
// invoices that need it.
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

// attachAttentionAll adds the notice and the displayed dates to every invoice
// of a page. The facts are read once per tenant.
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

// queuedWithNoCard reports whether an invoice can get the notice about a
// missing card: it is finalized, unpaid and queued for the automatic charge,
// and the customer has no card that is ready.
func queuedWithNoCard(inv domain.Invoice, ready bool) bool {
	return !ready && inv.AutoChargePending && inv.Status == domain.InvoiceFinalized && inv.PaymentStatus == domain.PaymentPending
}

// readAttentionFacts reads what a page of one tenant's invoices needs. A
// failed read is logged and leaves its fact empty, because these facts are
// only shown. attentionContext says what each empty fact leads to.
func (s *Service) readAttentionFacts(ctx context.Context, tenantID string, page []domain.Invoice) attentionFacts {
	f := attentionFacts{}

	if tenantID != "" {
		// The mode comes from ctx. The invoices are of the same mode, because
		// row-level security reads only that one.
		livemode, err := postgres.Livemode(ctx)
		if err == nil {
			f.stripeKey, err = s.stripeReadiness.KeyStateFor(ctx, tenantID, livemode)
		}
		if err != nil {
			slog.WarnContext(ctx, "invoice: attention could not read the Stripe connection", "error", err,
				"tenant_id", tenantID)
		}
	}

	f.paymentReady = readFact(ctx, tenantID, page, "saved cards", warnLevel,
		func(inv domain.Invoice) string { return inv.CustomerID },
		s.paymentMethods.PaymentReadyCustomers)

	// Whether the customer has an email address changes the notice about a
	// missing card. Read it for the invoices that can get that notice.
	customers := readFact(ctx, tenantID, page, "customer emails", warnLevel,
		func(inv domain.Invoice) string {
			if queuedWithNoCard(inv, f.paymentReady[inv.CustomerID]) {
				return inv.CustomerID
			}
			return ""
		}, s.customerReader.GetMany)
	f.hasEmail = make(map[string]bool, len(customers))
	for _, c := range customers {
		f.hasEmail[c.ID] = c.Email != ""
	}

	// A card the bank refused, or a payment the customer must confirm, changes
	// only the notice of a failed payment. So read it for failed invoices that
	// can still be paid. When the read fails, the notice is the ordinary one
	// for a decline.
	f.refusedCard = readFact(ctx, tenantID, page, "refused cards", warnLevel,
		failedAndOpen, s.cardRefusals.RetryBlockingDeclinesOnDefaultCards)

	// While a payment page is open, Hardcount does not charge (ADR-068). That
	// matters for an invoice open for payment. When the read fails, the notice
	// may offer Retry, which the server refuses.
	f.pageLive = readFact(ctx, tenantID, page, "open payment pages", warnLevel,
		func(inv domain.Invoice) string {
			if inv.OpenForPayment() &&
				(inv.PaymentStatus == domain.PaymentPending || inv.PaymentStatus == domain.PaymentFailed) {
				return inv.ID
			}
			return ""
		}, s.paymentPages.PaymentPagesLive)

	// A charge hold on a failed invoice refuses Retry (ADR-127). When the read
	// fails, the notice offers Retry, and the server refuses it.
	f.chargeHeld = readFact(ctx, tenantID, page, "charge holds", warnLevel,
		failedAndOpen, s.store.ChargesHeld)

	// A payment that had to be returned keeps its notice until it is refunded.
	// When the read fails, the notice stays.
	f.toRefund = readFact(ctx, tenantID, page, "payments to refund", logging.ErrorLevel,
		func(inv domain.Invoice) string {
			if inv.HasPaymentToReturn() {
				return inv.ID
			}
			return ""
		}, s.store.PaymentsToRefund)

	// Any invoice that was paid can have a dispute, so read them for every
	// invoice that is not a draft. When the read fails there is no notice, but
	// the dispute is still on the timeline and in the invoice's list of
	// disputes.
	f.dispute = readFact(ctx, tenantID, page, "disputes", logging.ErrorLevel,
		notDraft, s.disputes.NoticeDisputesByInvoices)

	// A paid invoice can have a refund made in Stripe (ADR-134), so read those
	// too for every invoice that is not a draft. When the read fails there is
	// no notice, but the refund is still on the timeline and in the invoice's
	// list of them.
	f.refundReview = readFact(ctx, tenantID, page, "refunds made in Stripe", logging.ErrorLevel,
		notDraft, s.stripeRefunds.StripeRefundsNeedingReview)

	return f
}

// readFact reads one fact about a page of invoices in one query. id returns
// the invoice or customer ID to ask about, or "" to leave that invoice out.
// Without any ID there is no query. A failed read is logged and returns no
// facts, so the page is still shown. what names the fact in the log, and level
// gives the log's level.
func readFact[T any](
	ctx context.Context, tenantID string, page []domain.Invoice, what string,
	level func(context.Context, error) slog.Level,
	id func(domain.Invoice) string,
	read func(ctx context.Context, tenantID string, ids []string) (T, error),
) T {
	var none T
	ids := distinct(page, id)
	if len(ids) == 0 {
		return none
	}
	fact, err := read(ctx, tenantID, ids)
	if err != nil {
		slog.Log(ctx, level(ctx, err), "invoice: attention could not read "+what, "error", err,
			"tenant_id", tenantID, "ids", len(ids))
		return none
	}
	return fact
}

// warnLevel is the log level for a fact without which the notice is only less
// exact.
func warnLevel(context.Context, error) slog.Level { return slog.LevelWarn }

// failedAndOpen picks the invoices whose payment failed and that can still be
// paid.
func failedAndOpen(inv domain.Invoice) string {
	if inv.OpenForPayment() && inv.PaymentStatus == domain.PaymentFailed {
		return inv.ID
	}
	return ""
}

// notDraft picks the invoices that are not drafts.
func notDraft(inv domain.Invoice) string {
	if inv.Status != domain.InvoiceDraft {
		return inv.ID
	}
	return ""
}

// distinct returns the keys of the page's invoices, each once, in the order
// they first appear. Empty keys are left out.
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

// readTopupDisputeFigures reads the amounts in the notice of a dispute on a
// top-up's own payment. For a lost one it is the credit note of the loss, or
// what the payment has left to return when there is no note. For an open one
// it is the unused credit. A failed read is logged and leaves the amount out.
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

// decorateInvoice sets one invoice's Attention and BillingPeriodDisplay from
// the facts of its page. tenantLoc keeps the tenant's zone for the rest of the
// page.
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
	inv.Attention = classifyInvoiceAttention(inv, atc)

	inv.BillingPeriodDisplay = s.periodDisplay(ctx, inv, tenantLoc)
	return inv
}

// periodDisplay is the invoice's period as every page and PDF shows it, such
// as "Jun 1 – Jun 30" (ADR-058). The stored end is the day after the last one.
// The days are in the invoice's own zone (displayZone), so they stay the same
// when the tenant changes its zone.
func (s *Service) periodDisplay(ctx context.Context, inv domain.Invoice, tenantLoc **time.Location) string {
	return domain.FormatInclusivePeriod(inv.BillingPeriodStart, inv.BillingPeriodEnd, s.displayZone(ctx, inv, tenantLoc))
}

// invoiceZone is the zone for working out a date that is stored on the
// invoice: its own (ADR-077), or the tenant's for an older invoice without
// one. It returns an error when the tenant's cannot be read.
func (s *Service) invoiceZone(ctx context.Context, inv domain.Invoice) (*time.Location, error) {
	if inv.BillingTimezone != "" {
		return domain.LoadLocationOrUTC(inv.BillingTimezone), nil
	}
	return s.tenantZone(ctx, inv.TenantID)
}

// displayZone is the zone in which an invoice's dates are shown: its own
// (ADR-077), or the tenant's for an older invoice without one. It reads the
// tenant's once and keeps it in *tenantLoc.
//
// When that read fails it uses UTC. This is only shown and never stored, so
// the next read is right again. For a stored date use invoiceZone.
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

// tenantZone is the tenant's billing timezone, or UTC when it has set none
// (ADR-058). A failed read is an error, because a date worked out in UTC
// instead would be wrong.
func (s *Service) tenantZone(ctx context.Context, tenantID string) (*time.Location, error) {
	ts, err := s.settings.Get(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("read tenant settings for the billing zone: %w", err)
	}
	return domain.LoadLocationOrUTC(ts.Timezone), nil
}
