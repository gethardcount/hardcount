package domain

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestPaymentBlocksAction_Matrix makes the whole rule visible in one place, so a
// change to any cell is a deliberate edit rather than a side effect discovered
// later on a customer's invoice.
func TestPaymentBlocksAction_Matrix(t *testing.T) {
	settled := Invoice{PaymentStatus: PaymentPending}
	resolving := Invoice{PaymentStatus: PaymentProcessing, StripePaymentIntentID: "pi_1"}
	unknownWithPI := Invoice{PaymentStatus: PaymentUnknown, StripePaymentIntentID: "pi_1"}

	every := []InvoiceAction{
		ActionVoid, ActionRecordOfflinePayment,
		ActionIssueCreditNote, ActionCollectPayment, ActionEmailInvoice,
	}

	t.Run("a settled payment blocks nothing", func(t *testing.T) {
		for _, a := range every {
			if got := PaymentBlocksAction(settled, a); got.Blocked {
				t.Errorf("%s blocked on a not-in-flight invoice: %s", a, got.Message)
			}
		}
	})

	t.Run("an unpaid top-up in flight refuses everything", func(t *testing.T) {
		topup := Invoice{Status: InvoiceDraft, BillingReason: BillingReasonTopup, PaymentStatus: PaymentUnknown, StripePaymentIntentID: "pi_1"}
		for _, a := range every {
			got := PaymentBlocksAction(topup, a)
			if !got.Blocked || !strings.Contains(got.Message, "checking this top-up's charge with Stripe") {
				t.Errorf("%s on an unpaid top-up in flight: %+v; want blocked, saying Stripe is being asked", a, got)
			}
		}
	})

	// The exits for a charge Stripe cannot be asked about, or a customer who
	// paid another way (ADR-137). A processing charge allows neither.
	exit := map[InvoiceAction]bool{ActionVoid: true, ActionRecordOfflinePayment: true}

	t.Run("a resolving charge says wait, except void and offline payment of an unclear one", func(t *testing.T) {
		for _, inv := range []Invoice{resolving, unknownWithPI} {
			for _, a := range every {
				if inv.PaymentStatus == PaymentUnknown && exit[a] {
					if got := PaymentBlocksAction(inv, a); got.Blocked {
						t.Errorf("%s refused on an unclear charge: %s", a, got.Message)
					}
					continue
				}
				got := PaymentBlocksAction(inv, a)
				if !got.Blocked {
					t.Errorf("%s allowed while a charge is being confirmed", a)
					continue
				}
				if got.Code != "payment_in_flight" {
					t.Errorf("%s code = %q, want payment_in_flight", a, got.Code)
				}
			}
		}
	})
}

// TestNoHandWrittenPaymentInFlightRefusals is the mechanised half, and the
// reason this refactor is worth more than better wording.
//
// This rule was previously re-expressed by hand in eight places. When
// payment_status='unknown' changed meaning, all eight went wrong independently
// and two of them had already drifted apart from each other ("wait for it to
// settle or cancel it" vs "settle or cancel first, or wait for charge
// reconciliation" — same rule, two authors, both naming actions the product
// does not offer).
//
// Nothing stops that recurring except a check. Any new hand-written refusal
// that talks about a charge being in flight fails here and gets pointed at
// PaymentBlocksAction.
func TestNoHandWrittenPaymentInFlightRefusals(t *testing.T) {
	// Phrases that only ever appear in a payment-in-flight refusal.
	banned := regexp.MustCompile(`(?i)(charge is (already )?in flight|payment is in flight|wait for it to settle|charge reconciliation)`)

	// Walk the repo root, not just internal/ — see the scope note below.
	root := "../.."
	var offenders []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		// SCOPE IS THE GUARANTEE. This scanner was .go-only, so the dashboard —
		// named in this package's own doc comment as one of the places the rule
		// had been hand-written — was structurally invisible to it. It kept
		// hand-writing `payment_status !== 'succeeded' && !== 'processing'`,
		// omitting 'unknown', which rendered a green "Collect Payment" button on
		// an invoice whose charge was unresolved. A green scanner reported
		// success the whole time. Widen before trusting.
		isGo := strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go")
		isWeb := strings.HasSuffix(path, ".tsx") || strings.HasSuffix(path, ".ts")
		if !isGo && !isWeb {
			return nil
		}
		if strings.Contains(path, "node_modules") || strings.Contains(path, "/dist/") {
			return nil
		}
		// The single source is allowed to say it; that is its job.
		if strings.HasSuffix(path, "invoice_payment_gate.go") {
			return nil
		}
		src, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		// Scope the scan to REFUSAL constructs. A banner that DESCRIBES an
		// in-flight payment ("Hardcount confirms it automatically") is legitimate
		// and true for a resolving charge — it is only the hand-written
		// refusals that must derive from the single source. The constructor and
		// its message often sit on different lines, so look ahead a little.
		refusal := regexp.MustCompile(`(errs\.InvalidState\(|respond\.Validation\(|respond\.Error\()`)
		if isWeb {
			// Frontend copy has no refusal constructor — any occurrence of the
			// banned phrasing is operator- or customer-facing text, which is
			// exactly what must not restate the rule.
			for i, line := range strings.Split(string(src), "\n") {
				if banned.MatchString(line) {
					offenders = append(offenders, path+":"+itoa(i+1)+"  "+strings.TrimSpace(line))
				}
			}
			return nil
		}
		lines := strings.Split(string(src), "\n")
		for i, line := range lines {
			if !refusal.MatchString(line) {
				continue
			}
			window := strings.Join(lines[i:min(i+3, len(lines))], " ")
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if banned.MatchString(window) {
				offenders = append(offenders, path+":"+itoa(i+1)+"  "+strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if len(offenders) > 0 {
		t.Errorf("hand-written payment-in-flight refusal(s) — derive them from domain.PaymentBlocksAction instead, "+
			"so the next change to what a payment state MEANS cannot leave stale copies behind:\n  %s",
			strings.Join(offenders, "\n  "))
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// TestEmailActionsRefuseAnUnresolvedPayment pins the customer-facing half. Both
// invoice emails carry a pay call-to-action, so sending either while a payment
// is unresolved asks a customer to pay something we may already have taken.
func TestEmailActionsRefuseAnUnresolvedPayment(t *testing.T) {
	for _, tc := range []struct {
		name string
		inv  Invoice
	}{
		{"unknown", Invoice{PaymentStatus: PaymentUnknown, StripePaymentIntentID: "pi_1"}},
		{"resolving", Invoice{PaymentStatus: PaymentProcessing, StripePaymentIntentID: "pi_1"}},
	} {
		if got := PaymentBlocksAction(tc.inv, ActionEmailInvoice); !got.Blocked {
			t.Errorf("%s: allowed — this email asks the customer to pay an invoice whose payment is unresolved", tc.name)
		}
	}

	// Negative control: a normal unpaid invoice must still be emailable, or
	// this guard would break ordinary collections.
	if PaymentBlocksAction(Invoice{PaymentStatus: PaymentPending}, ActionEmailInvoice).Blocked {
		t.Error("the invoice email is blocked on an ordinary unpaid invoice — that is the normal collections path")
	}
}

// TestPaymentBlocksActionHeld_Matrix (#975, ADR-127): on a pending or failed
// invoice a live or stale hold refuses both actions. An 'unknown' invoice
// consults the hold only while it is live (ADR-127 amendment 2026-10-29): a
// request for it may still reach Stripe; once the hold has ended, void and
// offline payment are the exits. 'processing' keeps its own refusal.
func TestPaymentBlocksActionHeld_Matrix(t *testing.T) {
	actions := []InvoiceAction{ActionVoid, ActionRecordOfflinePayment}
	cases := []struct {
		name     string
		ps       InvoicePaymentStatus
		pi       string
		hold     ChargeHoldState
		action   InvoiceAction
		wantCode string // "" = allowed
	}{
		{"pending live", PaymentPending, "", ChargeHoldLive, "", "payment_in_flight"},
		{"failed live", PaymentFailed, "pi_1", ChargeHoldLive, "", "payment_in_flight"},
		{"pending stale", PaymentPending, "", ChargeHoldStale, "", "payment_in_flight"},
		{"failed stale", PaymentFailed, "pi_1", ChargeHoldStale, "", "payment_in_flight"},
		{"pending free", PaymentPending, "", ChargeHoldNone, "", ""},
		{"failed free", PaymentFailed, "pi_1", ChargeHoldNone, "", ""},
		{"processing free", PaymentProcessing, "pi_1", ChargeHoldNone, "", "payment_in_flight"},
		{"unknown live", PaymentUnknown, "pi_1", ChargeHoldLive, "", "payment_in_flight"},
		{"unknown stale", PaymentUnknown, "pi_1", ChargeHoldStale, "", ""},
		{"unknown no hold", PaymentUnknown, "pi_1", ChargeHoldNone, "", ""},
	}
	for _, c := range cases {
		for _, a := range actions {
			if c.action != "" && c.action != a {
				continue
			}
			b := PaymentBlocksActionHeld(Invoice{Status: InvoiceFinalized, PaymentStatus: c.ps, StripePaymentIntentID: c.pi}, a, c.hold)
			if b.Code != c.wantCode || b.Blocked != (c.wantCode != "") {
				t.Errorf("%s / %s: got blocked=%v code=%q, want code %q", c.name, a, b.Blocked, b.Code, c.wantCode)
			}
			if b.Blocked && b.Message == "" {
				t.Errorf("%s / %s: a refusal must say what to do", c.name, a)
			}
		}
	}
}

// TestChargeHoldTiming pins the numbers that make the stale-hold sweep's
// "Stripe has nothing" final (ADR-127): the charge sends only with at least
// ChargeSendMargin left on its hold and bounds its Stripe call by
// ChargeSendBudget, so no request for an attempt can start after its hold
// ends (TTL - margin + budget <= TTL); and the sweep waits ten more minutes
// for Stripe to finish anything it received.
func TestChargeHoldTiming(t *testing.T) {
	if ChargeHoldTTL-ChargeSendMargin+ChargeSendBudget > ChargeHoldTTL {
		t.Errorf("a charge sent at the last allowed moment could still be running at Stripe after its hold ends: TTL %v, margin %v, budget %v",
			ChargeHoldTTL, ChargeSendMargin, ChargeSendBudget)
	}
	if ChargeSendMargin >= ChargeHoldTTL {
		t.Errorf("margin %v >= TTL %v: no charge could ever send", ChargeSendMargin, ChargeHoldTTL)
	}
	if StaleChargeHoldWait != 10*time.Minute {
		t.Errorf("StaleChargeHoldWait = %v, want 10m (the design's wait after a hold ends)", StaleChargeHoldWait)
	}
}

// TestRecoveryWarnsOnOfflinePayment pins the offline-recording warning. Its
// charge-blocking twin (RecoveryBlocksCharge) was removed by ADR-113; recording
// money that already arrived is never refused, only warned about. Refuse to
// create a bad money event; never refuse to record one that already happened.
func TestRecoveryWarnsOnOfflinePayment(t *testing.T) {
	writtenOff := func() Invoice {
		return Invoice{Status: InvoiceUncollectible, BillingReason: BillingReasonSubscriptionCycle}
	}
	taxReversed := func() Invoice {
		i := writtenOff()
		i.TaxProvider, i.TaxAmountCents = "stripe_tax", 725
		i.TaxReversedAt = &time.Time{}
		return i
	}

	t.Run("tax reversed warns", func(t *testing.T) {
		w := RecoveryWarnsOnOfflinePayment(taxReversed())
		if w == nil || w.Code != "tax_reversed_unrecoverable" {
			t.Fatalf("got %+v, want a tax_reversed_unrecoverable warning", w)
		}
	})

	t.Run("ordinary written-off invoice says nothing", func(t *testing.T) {
		if w := RecoveryWarnsOnOfflinePayment(writtenOff()); w != nil {
			t.Fatalf("warned on a clean recovery: %+v — a warning on every offline payment is a warning nobody reads", w)
		}
	})

	t.Run("a FINALIZED invoice never warns", func(t *testing.T) {
		i := taxReversed()
		i.Status = InvoiceFinalized
		if w := RecoveryWarnsOnOfflinePayment(i); w != nil {
			t.Fatalf("warned on an ordinary invoice: %+v", w)
		}
	})

	t.Run("tax-free written-off invoice says nothing", func(t *testing.T) {
		// Only a REVERSED provider transaction is unreconciled. An invoice with
		// no tax, or a manual-provider one, has no provider ledger to disagree
		// with — warning there would train the operator to ignore this.
		i := writtenOff()
		i.TaxProvider, i.TaxAmountCents = "stripe_tax", 0
		if w := RecoveryWarnsOnOfflinePayment(i); w != nil {
			t.Fatalf("warned with zero tax: %+v", w)
		}
		i.TaxProvider, i.TaxAmountCents = "manual", 725
		if w := RecoveryWarnsOnOfflinePayment(i); w != nil {
			t.Fatalf("warned on a manual-provider invoice: %+v — the tenant files that tax themselves", w)
		}
	})
}
