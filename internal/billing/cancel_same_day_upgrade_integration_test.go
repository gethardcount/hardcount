package billing_test

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/money"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestImmediateCancel_SameDayAsUnpaidUpgrade_VoidsUpgradeInvoice: an earlier
// release raised the quantity from 1 to 2 ten days into a prepaid period and
// wrote a plan-change invoice for it; the customer has not paid that invoice
// when the subscription is canceled an hour later. Nothing of the upgrade was
// used, so its invoice is voided outright, and the paid day-1 invoice is
// credited its own unused share and no more.
//
// The earlier release left the invoice's base-fee lines with no period of
// their own (only the header is stamped), which is the shape the relief's
// "only prepaid base" check has to recognize. With that check reading line
// periods alone the upgrade invoice was never voided: it stayed finalized
// with a credit note against it.
//
// Mutation seam: make onlyPrepaidBase reject a line with no period → the
// upgrade invoice is still finalized after the cancel.
func TestImmediateCancel_SameDayAsUnpaidUpgrade_VoidsUpgradeInvoice(t *testing.T) {
	r := newCancelRig(t, "991 same-day upgrade")
	p0 := r.f.cycleStart
	changeAt := p0.AddDate(0, 0, 10)
	cancelAt := changeAt.Add(time.Hour)
	r.exec(t, `UPDATE plans SET base_bill_timing = 'in_advance' WHERE id = $1`, r.f.planID)
	day1, err := r.f.engine.BillOnCreate(r.at(p0), r.sub(t))
	if err != nil || day1.SubtotalCents != cancelFixtureBaseCents {
		t.Fatalf("day-1 invoice: %v subtotal=%dc, want %dc", err, day1.SubtotalCents, cancelFixtureBaseCents)
	}
	if _, err := r.f.invStore.MarkPaid(r.base, r.f.tenantID, day1.ID, "pi_day1", p0); err != nil {
		t.Fatalf("pay day-1 invoice: %v", err)
	}

	// The earlier release's quantity change, 1 → 2 at changeAt, and its
	// invoice: a credit for one seat's remaining days and a charge for two,
	// each base fee with no period, the header stamped from the change.
	sub := r.sub(t)
	testutil.EarlierReleaseItemChange(t, r.base, r.f.db, r.f.tenantID, r.f.itemID, changeAt, r.f.planID, 2, "quantity")
	daysLeft := int(r.f.cycleEnd.Sub(changeAt).Round(24*time.Hour) / (24 * time.Hour))
	cycleDays := domain.CyclePeriod{
		Start: p0, End: r.f.cycleEnd, BillingTime: sub.BillingTime,
		Interval: domain.BillingMonthly, Loc: time.UTC, StoredAnchor: sub.BillingAnchorDay,
	}.CycleDays()
	prorate := func(fee int64) int64 {
		v, ok := money.MulDivRoundHalfToEvenSigned(fee, int64(daysLeft), int64(cycleDays))
		if !ok {
			t.Fatalf("prorate %d over %d/%d days overflowed", fee, daysLeft, cycleDays)
		}
		return v
	}
	credit, charge := prorate(cancelFixtureBaseCents), prorate(2*cancelFixtureBaseCents)
	baseLine := func(desc string, qty, cents int64) domain.InvoiceLineItem {
		return domain.InvoiceLineItem{
			LineType: domain.LineTypeBaseFee, Description: desc, Quantity: qty,
			UnitAmountCents: cents, AmountCents: cents, TotalAmountCents: cents, Currency: "USD",
		}
	}
	upgrade, err := r.f.invStore.CreateWithLineItems(r.base, r.f.tenantID, domain.Invoice{
		CustomerID: r.f.customerID, SubscriptionID: r.f.subID, InvoiceNumber: "HC-UPGRADE-991",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending, Currency: "USD",
		BillingReason: domain.BillingReasonSubscriptionUpdate,
		SubtotalCents: charge - credit, TotalAmountCents: charge - credit, AmountDueCents: charge - credit,
		BillingPeriodStart: changeAt, BillingPeriodEnd: r.f.cycleEnd,
		IssuedAt: &changeAt, DueAt: &changeAt, CreatedAt: changeAt,
	}, []domain.InvoiceLineItem{
		baseLine("Unused time on 1 seat", 1, -credit),
		baseLine("Remaining time on 2 seats", 1, charge),
	})
	if err != nil {
		t.Fatalf("write the earlier release's upgrade invoice: %v", err)
	}

	canceled, credited, err := r.f.subSvc.Cancel(r.at(cancelAt), r.f.tenantID, r.f.subID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if canceled.Status != domain.SubscriptionCanceled {
		t.Fatalf("cancel: status=%s, want canceled", canceled.Status)
	}

	after, err := r.f.invStore.Get(r.base, r.f.tenantID, upgrade.ID)
	if err != nil {
		t.Fatalf("get upgrade invoice: %v", err)
	}
	if after.Status != domain.InvoiceVoided {
		t.Errorf("upgrade invoice status = %s, want voided: none of the upgrade was used and none of it was paid", after.Status)
	}
	// One seat's unused share comes back on the paid day-1 invoice. The voided
	// upgrade invoice was that same share for the second seat, so the two agree
	// to the rounding cent; a double relief would credit twice as much.
	bal, err := testutil.BalanceUSD(r.credit.GetBalance(r.base, r.f.tenantID, r.f.customerID))
	if err != nil {
		t.Fatalf("credit balance: %v", err)
	}
	if diff := credited - upgrade.SubtotalCents; credited <= 0 || diff < -1 || diff > 1 || bal.BalanceCents != credited {
		t.Errorf("credited=%dc balance=%dc, want both within a cent of one seat's unused share (%dc)",
			credited, bal.BalanceCents, upgrade.SubtotalCents)
	}
	if d, err := r.f.invStore.Get(r.base, r.f.tenantID, day1.ID); err != nil || d.Status == domain.InvoiceVoided || d.AmountPaidCents != cancelFixtureBaseCents {
		t.Errorf("day-1 invoice: %v status=%s amount_paid=%dc, want it live and paid %dc", err, d.Status, d.AmountPaidCents, cancelFixtureBaseCents)
	}
}
