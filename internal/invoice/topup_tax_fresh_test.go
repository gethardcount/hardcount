package invoice

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A top-up's tax is current for a charge while its calculation outlives
// topupTaxLifeForCharge and nothing that prices it was saved after it, or
// within topupTaxSaveLead before it. For a
// recorded payment only the calculation's age counts, against
// topupTaxLifeForRecord.
func TestTopupTaxAge_Current(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	calculated := at(-time.Hour)
	day := 24 * time.Hour
	for _, tc := range []struct {
		name           string
		age            TopupTaxAge
		charge, record bool
	}{
		{name: "no calculation, account charges no tax", age: TopupTaxAge{}, charge: true, record: true},
		{name: "no calculation, account charges tax", age: TopupTaxAge{AccountChargesTax: true}},
		{name: "a calculation that does not expire", age: TopupTaxAge{CalculatedAt: calculated}, charge: true, record: true},
		{name: "usable for 15 more days", age: TopupTaxAge{CalculatedAt: calculated, UsableUntil: at(15 * day)}, charge: true, record: true},
		{name: "usable for 13 more days", age: TopupTaxAge{CalculatedAt: calculated, UsableUntil: at(13 * day)}, record: true},
		{name: "usable for 2 more days", age: TopupTaxAge{CalculatedAt: calculated, UsableUntil: at(2 * day)}},
		{name: "expired", age: TopupTaxAge{CalculatedAt: calculated, UsableUntil: at(-time.Minute)}},
		{name: "profile saved after it", age: TopupTaxAge{CalculatedAt: calculated, ProfileSavedAt: at(-time.Minute)}, record: true},
		{name: "settings saved after it", age: TopupTaxAge{CalculatedAt: calculated, SettingsSavedAt: at(-time.Minute)}, record: true},
		{name: "profile saved a minute before it", age: TopupTaxAge{CalculatedAt: calculated, ProfileSavedAt: at(-61 * time.Minute)}, record: true},
		{name: "profile and settings saved before it", age: TopupTaxAge{CalculatedAt: calculated, ProfileSavedAt: at(-2 * time.Hour), SettingsSavedAt: at(-2 * time.Hour)}, charge: true, record: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.age.current(now, forCharge); got != tc.charge {
				t.Errorf("current for a charge = %v, want %v", got, tc.charge)
			}
			if got := tc.age.current(now, forRecord); got != tc.record {
				t.Errorf("current for a recorded payment = %v, want %v", got, tc.record)
			}
		})
	}
}

// staleTaxStore answers that a top-up's tax is not current.
type staleTaxStore struct{ *answersStore }

func (staleTaxStore) TopupTaxAge(context.Context, string, string) (TopupTaxAge, error) {
	return TopupTaxAge{AccountChargesTax: true}, nil
}

// retaxedTo works a top-up's tax out again at a new total.
type retaxedTo struct {
	TopupTaxer
	store *memStore
	total int64
}

func (r retaxedTo) RetaxTopup(_ context.Context, _, invoiceID string) (domain.Invoice, error) {
	inv := r.store.invoices[invoiceID]
	inv.TotalAmountCents, inv.AmountDueCents = r.total, r.total
	r.store.invoices[invoiceID] = inv
	return inv, nil
}

// Collect works a top-up's stale tax out again before it claims the charge,
// and a changed total is refused with the new total: the card is never
// charged a total the operator has not seen.
func TestCollect_TopupWithAChangedTotalIsRefusedBeforeTheClaim(t *testing.T) {
	mem := newMemStore()
	inv, err := mem.Create(context.Background(), "t1", domain.Invoice{
		Status: domain.InvoiceDraft, BillingReason: domain.BillingReasonTopup, TaxStatus: domain.InvoiceTaxOK,
		PaymentStatus: domain.PaymentPending, TotalAmountCents: 9900, AmountDueCents: 9900, CustomerID: "cus_1", Currency: "USD",
	})
	if err != nil {
		t.Fatal(err)
	}
	store := &answersStore{memStore: mem}
	svc := NewService(staleTaxStore{store}, nil, newMemNumberer())
	svc.SetTopupTaxer(retaxedTo{store: mem, total: 10800})
	charger := &fakeCharger{}
	h := &Handler{svc: svc, charger: charger, paymentSetups: &fakePaymentSetups{setup: readyCard}}

	rr := collectOnce(t, h, inv.ID)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), `"code":"topup_total_changed"`) ||
		!strings.Contains(rr.Body.String(), "from 99.00 USD to 108.00 USD") {
		t.Errorf("%d %s, want 409 topup_total_changed naming both totals", rr.Code, rr.Body.String())
	}
	if store.claimed || charger.called {
		t.Errorf("claimed %v, charged %v: want neither", store.claimed, charger.called)
	}
}
