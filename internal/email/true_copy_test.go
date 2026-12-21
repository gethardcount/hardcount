package email

import (
	"context"
	stdhtml "html"
	"net/mail"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// F-07: an operator can email a written-off invoice, whose hosted page has no
// Pay button (ADR-110). The email offered "View & pay invoice" and "Tap the
// button below to view or pay". It now says the invoice is closed for online
// payment and offers "View invoice", in both parts.
func TestInvoiceEmail_WrittenOffOffersViewNotPay(t *testing.T) {
	const hosted = "https://pay.example.com/i/tok"
	subject, rawHTML, ctaURL, ctaLabel := renderInvoiceHTML("Ada", "INV-0042", "$60.00", hosted, false, true, false, false)
	html := stdhtml.UnescapeString(rawHTML)
	text := invoiceTextBody("Ada", "INV-0042", "$60.00", "usd", hosted, false, true, false, false)

	if ctaURL != hosted || ctaLabel != "View invoice" {
		t.Errorf("CTA %q %q, want View invoice on the hosted page", ctaLabel, ctaURL)
	}
	if !strings.Contains(subject, "$60.00") {
		t.Errorf("subject %q, want the amount still owed", subject)
	}
	for part, body := range map[string]string{"html": html, "text": text} {
		if !strings.Contains(body, closedForOnlinePayment) {
			t.Errorf("%s part does not say it is closed for online payment:\n%s", part, body)
		}
		lower := strings.ToLower(body)
		for _, never := range []string{"pay your invoice", "view or pay", "view & pay", "is ready"} {
			if strings.Contains(lower, never) {
				t.Errorf("%s part says %q:\n%s", part, never, body)
			}
		}
	}
	// Control: an open invoice is still payable from the email.
	if _, _, _, label := renderInvoiceHTML("Ada", "INV-0042", "$60.00", hosted, false, false, false, true); label != "View & pay invoice" {
		t.Errorf("CONTROL: open invoice CTA %q, want View & pay invoice", label)
	}
}

// A usage invoice is paid from credit only, and its hosted page has no Pay
// button: the email says the next credit purchase pays it and offers "View
// invoice", in both parts, even with Stripe connected. Written off, it says
// that instead: nothing pays it any more.
func TestInvoiceEmail_UsageInvoiceSaysCreditPaysIt(t *testing.T) {
	const hosted = "https://pay.example.com/i/tok"
	for _, tc := range []struct {
		writtenOff  bool
		want, never string
	}{
		{false, paidFromCreditCopy, closedForOnlinePayment},
		{true, closedForOnlinePayment, paidFromCreditCopy},
	} {
		_, rawHTML, ctaURL, ctaLabel := renderInvoiceHTML("Ada", "INV-0042", "$60.00", hosted, false, tc.writtenOff, true, true)
		text := invoiceTextBody("Ada", "INV-0042", "$60.00", "usd", hosted, false, tc.writtenOff, true, true)
		if ctaURL != hosted || ctaLabel != "View invoice" {
			t.Errorf("written off %v: CTA %q %q, want View invoice on the hosted page", tc.writtenOff, ctaLabel, ctaURL)
		}
		for part, body := range map[string]string{"html": stdhtml.UnescapeString(rawHTML), "text": text} {
			if !strings.Contains(body, tc.want) || strings.Contains(body, tc.never) {
				t.Errorf("written off %v: %s part does not say %q alone:\n%s", tc.writtenOff, part, tc.want, body)
			}
			lower := strings.ToLower(body)
			for _, never := range []string{"pay your invoice", "view or pay", "view & pay", "as arranged"} {
				if strings.Contains(lower, never) {
					t.Errorf("written off %v: %s part says %q:\n%s", tc.writtenOff, part, never, body)
				}
			}
		}
	}
}

// A top-up's offer reads as what the customer buys, for how much with the
// tax in it, and for how long: nothing about an invoice, an amount due or a
// due date, since none exists until it is paid. Its receipt, once there is an invoice, adds
// the credit and how long it lasts.
func TestTopupEmails_SayWhatIsBought(t *testing.T) {
	const hosted = "https://pay.example.com/i/tok"
	days := 365
	credit := domain.TopupCredit{CreditCents: 10000, ValidDays: &days}
	pay := domain.TopupPay{TotalCents: 10800, TaxCents: 1800, TaxName: "VAT"}
	subject, rawHTML, ctaURL, ctaLabel := renderTopupOfferHTML("Ada", "Acme", pay, credit, "usd", hosted)
	if subject != "Buy prepaid credit from Acme" || ctaURL != hosted || ctaLabel != "Buy credit" {
		t.Errorf("offer: subject %q, CTA %q %q", subject, ctaLabel, ctaURL)
	}
	text := topupOfferTextBody("Ada", "Acme", pay, credit, "usd", hosted)
	for part, body := range map[string]string{"html": stdhtml.UnescapeString(rawHTML), "text": text} {
		for _, want := range []string{
			"Acme sent you a link to buy USD 100.00 of prepaid credit for USD 108.00 (USD 90.00 plus USD 18.00 VAT).",
			"The credit is added to your account as soon as your payment goes through. It is valid for 365 days after payment.",
			"This is not a bill: you pay only if you want the credit.",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("offer %s part does not say %q:\n%s", part, want, body)
			}
		}
		for _, never := range []string{"invoice", "amount due", "due date", "owed until"} {
			if strings.Contains(strings.ToLower(body), never) {
				t.Errorf("offer %s part says %q:\n%s", part, never, body)
			}
		}
	}
	if got := topupReceiptLines(&domain.TopupCredit{CreditCents: 10000}, "usd"); strings.Join(got, "|") != "Credit added: USD 100.00|It never expires." {
		t.Errorf("receipt credit lines %q", got)
	}
}

// An unused credit refund's note refunds money for credit taken back, and its
// email says both. "Amount credited" would tell the customer they hold credit
// they no longer have. The refund is named without a tense: the email is sent
// at any time after the note is issued, whatever its card refund's state, and
// the attached PDF says that state. An ordinary note's email is unchanged.
func TestCreditNoteEmail_UnusedCreditRefundSaysRefundAndCreditTakenBack(t *testing.T) {
	_, rawHTML := renderCreditNoteHTML("Ada", "CN-0007", "INV-0042", 5400, 6000, false, "usd", "Acme")
	text := creditNoteTextBody("Ada", "CN-0007", "INV-0042", 5400, 6000, false, "usd")
	if !strings.Contains(text, "Refund: USD 54.00\nCredit taken back: USD 60.00\n") {
		t.Errorf("refund text part:\n%s", text)
	}
	html := stdhtml.UnescapeString(rawHTML)
	for _, want := range []string{">Refund<", ">USD 54.00<", ">Credit taken back<", ">USD 60.00<"} {
		if !strings.Contains(html, want) {
			t.Errorf("refund HTML part has no %q:\n%s", want, html)
		}
	}
	for part, body := range map[string]string{"html": html, "text": text} {
		for _, never := range []string{"Amount credited", "Refunded"} {
			if strings.Contains(body, never) {
				t.Errorf("refund %s part says %q:\n%s", part, never, body)
			}
		}
	}
	if text := creditNoteTextBody("Ada", "CN-0008", "INV-0042", 5000, 0, false, "usd"); !strings.Contains(text, "Amount credited: USD 50.00\n") || strings.Contains(text, "taken back") {
		t.Errorf("ordinary text part:\n%s", text)
	}
}

// The note of a dispute the customer's bank won says the bank returned the
// money, and the credit taken back: never a refund, nor an amount credited.
func TestCreditNoteEmail_ALostDisputeSaysTheBankReturnedIt(t *testing.T) {
	text := creditNoteTextBody("Ada", "CN-0009", "INV-0042", 9000, 7000, true, "usd")
	if !strings.Contains(text, "Returned by your bank in a dispute: USD 90.00\nCredit taken back: USD 70.00\n") || strings.Contains(text, "Refund") || strings.Contains(text, "credited") {
		t.Errorf("lost dispute text part:\n%s", text)
	}
}

// The same, through the real sender and an SMTP exchange: the HTML part a
// customer sees carries the "View invoice" button, never "View & pay".
func TestSendInvoice_WrittenOffHTMLPartOffersViewNotPay(t *testing.T) {
	srv := newScriptedSMTP(t)
	s := newCCTestSender(t, srv)
	s.hostedInvoiceBaseURL = "https://pay.example.com"
	// Stripe is connected: the open invoice's control arm offers to pay.
	s.SetStripeReadiness(&stripeCheck{connected: true})
	ctx := postgres.WithLivemode(context.Background(), false)
	for _, tc := range []struct {
		writtenOff bool
		want, not  string
	}{
		{true, "View invoice", "View &amp; pay invoice"},
		{false, "View &amp; pay invoice", closedForOnlinePayment},
	} {
		if err := s.SendInvoice(ctx, "t1", "ap@acme.test", nil, "Ada", "INV-0042", 6000, "usd", []byte("%PDF"), "tok_abc", tc.writtenOff, false, false); err != nil {
			t.Fatalf("send: %v", err)
		}
		msg, err := mail.ReadMessage(strings.NewReader(srv.lastData()))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		texts := map[string]string{}
		walkParts(t, msg.Header, msg.Body, texts)
		html := texts["text/html"]
		if !strings.Contains(html, tc.want) || strings.Contains(html, tc.not) {
			t.Errorf("writtenOff=%v: HTML part wants %q and not %q:\n%s", tc.writtenOff, tc.want, tc.not, html)
		}
	}
}

// flagsDeliverer records the flags each invoice send carried: written off,
// paid from credit, then below Stripe's minimum.
type flagsDeliverer struct {
	recordingDeliverer
	flags [][3]bool
}

func (w *flagsDeliverer) SendInvoice(_ context.Context, _, _ string, _ []string, _, _ string, _ int64, _ string, _ []byte, _ string, writtenOff, paidFromCredit, belowMinimum bool) error {
	w.flags = append(w.flags, [3]bool{writtenOff, paidFromCredit, belowMinimum})
	return nil
}

// The queued invoice email carries the written-off, paid-from-credit and
// below-minimum flags to the sender, and a row an older binary queued (no
// flag) sends the ordinary copy.
func TestDispatcher_InvoiceEmailCarriesItsFlags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload map[string]any
		want    [3]bool
	}{
		{"written off", map[string]any{"invoice_written_off": true}, [3]bool{true, false, false}},
		{"paid from credit", map[string]any{"invoice_paid_from_credit": true}, [3]bool{false, true, false}},
		{"below Stripe's minimum", map[string]any{"invoice_below_minimum": true}, [3]bool{false, false, true}},
		{"open, or queued by the older binary", map[string]any{}, [3]bool{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := &flagsDeliverer{}
			d := NewDispatcher(nil, sender, DispatcherConfig{}, leader.AlwaysLead{})
			row := rowOf(TypeInvoice)
			for k, v := range tc.payload {
				row.Payload[k] = v
			}
			if err := d.handle(context.Background(), row); err != nil {
				t.Fatalf("handle: %v", err)
			}
			if len(sender.flags) != 1 || sender.flags[0] != tc.want {
				t.Errorf("sent with flags %v, want [%v]", sender.flags, tc.want)
			}
		})
	}
}
