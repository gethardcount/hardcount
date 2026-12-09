package invoice

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// topupTaxLifeForCharge is how long a top-up's provider calculation must
// still be usable when a payment for it starts. The payment issues the
// top-up, and the tax commit after it must find the calculation usable.
// Payments are card only (domain/payment_method.go): the hosted page lives an
// hour, and the payment reconciler asks Stripe until a charge settles. 14
// days also covers a bank debit, which can take up to two weeks, if one is
// ever offered.
const topupTaxLifeForCharge = 14 * 24 * time.Hour

// topupTaxLifeForRecord is the same for a recorded payment: the money has
// come, so only the tax commit must still find the calculation usable. The
// commit sweep tries again within hours of a failure (nextTaxWorkAttempt);
// three days leave room for a provider outage.
const topupTaxLifeForRecord = 3 * 24 * time.Hour

// topupTaxSaveLead widens "saved after the calculation". The database stamps
// the calculation row after the provider answers; the app stamps a profile or
// settings save. A save up to this long before the row may have come after
// the inputs were read, so it counts as after it, at the cost of one more
// calculation. It covers a Stripe call with its retries (30 s each) and a
// small difference between the two clocks.
const topupTaxSaveLead = 5 * time.Minute

// TopupTaxAge is what decides whether an unpaid top-up's tax is current
// (PostgresStore.TopupTaxAge reads it).
type TopupTaxAge struct {
	// CalculatedAt is the newest calculation linked to the top-up; nil when
	// it has none, such as a top-up an earlier release created.
	CalculatedAt *time.Time
	// UsableUntil is when the provider calculation the top-up names stops
	// being usable for the tax commit; nil when it names none (the manual
	// and none providers, which commit nothing).
	UsableUntil *time.Time
	// ProfileSavedAt and SettingsSavedAt are the last saves of the
	// customer's billing profile and the account's settings; nil: never.
	ProfileSavedAt  *time.Time
	SettingsSavedAt *time.Time
	// AccountChargesTax is false on the none provider and on the manual one
	// at 0%.
	AccountChargesTax bool
}

// paymentUse is the payment a top-up's tax must be current for.
type paymentUse int

const (
	// forCharge: Collect payment and the hosted page's Pay. The tax is
	// worked out again when its calculation ends within
	// topupTaxLifeForCharge, or when the customer's billing profile or the
	// account's settings were saved after it (topupTaxSaveLead).
	forCharge paymentUse = iota
	// forRecord: Record a payment. Only the calculation's age counts: the
	// money has come, and it was asked for at the total the top-up shows.
	forRecord
)

// current reports whether the tax can be used for the payment as it is. A
// top-up with no calculation is current only when the account charges no
// tax.
func (a TopupTaxAge) current(now time.Time, use paymentUse) bool {
	if a.CalculatedAt == nil {
		return !a.AccountChargesTax
	}
	life := topupTaxLifeForRecord
	if use == forCharge {
		if savedAfter(a.ProfileSavedAt, *a.CalculatedAt) || savedAfter(a.SettingsSavedAt, *a.CalculatedAt) {
			return false
		}
		life = topupTaxLifeForCharge
	}
	return a.UsableUntil == nil || a.UsableUntil.After(now.Add(life))
}

func savedAfter(saved *time.Time, calculated time.Time) bool {
	return saved != nil && saved.After(calculated.Add(-topupTaxSaveLead))
}

// RefreshTopupTax makes an unpaid top-up's tax current for a charge, or
// refuses: Collect payment and the hosted page's Pay call it before they
// claim the charge, which reads the top-up again. Any other invoice passes.
// See refreshTopupTax.
func (s *Service) RefreshTopupTax(ctx context.Context, inv domain.Invoice) error {
	return s.refreshTopupTax(ctx, inv, forCharge)
}

// refreshTopupTax works an unpaid top-up's tax out again when it is not
// current for the payment (TopupTaxAge.current). A top-up paid on a
// calculation that has ended would be issued, and its tax never committed:
// the commit sweep skips such a calculation.
//
// While a payment may be in flight the tax is not worked out again
// (UpdateTaxAtomic's payment_in_flight). A charge goes on, and its claim
// refuses it or reuses that payment's page, whose total was current when it
// opened. A recorded payment is refused: its calculation is too old to
// commit.
//
// It refuses, and nothing is charged or recorded:
//   - 409 topup_total_changed when the new tax changed the total. The top-up
//     keeps the new total, which the operator or customer sees before paying.
//   - 409 payment_in_flight, for a recorded payment only.
//   - 503 or 422 when the tax provider cannot answer (billing.taxRefusal),
//     and 503 topup_tax_unavailable when the check itself fails.
func (s *Service) refreshTopupTax(ctx context.Context, inv domain.Invoice, use paymentUse) error {
	if !inv.UnpaidTopup() {
		return nil
	}
	age, err := s.store.TopupTaxAge(ctx, inv.TenantID, inv.ID)
	if err != nil {
		return topupTaxUnavailable(err)
	}
	if age.current(s.clock.Now(ctx), use) {
		return nil
	}
	if s.topupTaxer == nil {
		return topupTaxUnavailable(errors.New("invoice: top-up taxer not wired (SetTopupTaxer)"))
	}
	taxed, err := s.topupTaxer.RetaxTopup(ctx, inv.TenantID, inv.ID)
	if use == forCharge && errs.Code(err) == "payment_in_flight" {
		return nil
	}
	if err != nil {
		return topupTaxUnavailable(err)
	}
	if taxed.TotalAmountCents != inv.TotalAmountCents {
		return errs.InvalidState(fmt.Sprintf(
			"This top-up's tax was worked out again, and its total changed from %s to %s. No payment was taken or recorded. Check the new total, then try again.",
			domain.FormatMoneyMinor(inv.TotalAmountCents, inv.Currency), domain.FormatMoneyMinor(taxed.TotalAmountCents, taxed.Currency))).
			WithCode(TopupTotalChangedCode)
	}
	return nil
}

// TopupTotalChangedCode is refreshTopupTax's 409 code: the top-up's total
// changed when its tax was worked out again. The hosted page shows the new
// total on it.
const TopupTotalChangedCode = "topup_total_changed"

// topupTaxUnavailable keeps a refusal's own answer and turns any other error
// into a 503 the caller can retry: nothing was charged or recorded.
func topupTaxUnavailable(err error) error {
	if _, ok := errors.AsType[*errs.DomainError](err); ok || errors.Is(err, errs.ErrNotFound) {
		return err
	}
	return errs.Unavailable("topup_tax_unavailable", "Could not check this top-up's tax. No payment was taken or recorded. Try again.", err)
}
