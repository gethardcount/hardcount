// Package testparts fills the parts of a service that a test does not set.
// The server sets every part (wired.Must), so the services use them without a
// nil check, and a test that is about one part should not have to name the
// others.
package testparts

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"time"
	"unsafe"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/tax"
)

// Fill sets every nil interface field of the struct c points to that None
// implements, and returns c. A field None does not implement stays nil,
// such as the webhook outbox and the email sender: a test that reaches one sets
// it. A Set method called after Fill replaces what it filled in.
func Fill[T any](c *T) *T {
	none := reflect.ValueOf(None{})
	v := reflect.ValueOf(c).Elem()
	for i := range v.NumField() {
		f := v.Field(i)
		if f.Kind() == reflect.Interface && f.IsNil() && none.Type().Implements(f.Type()) {
			// The fields are unexported, so reflect alone cannot set them.
			reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Set(none)
		}
	}
	return c
}

// errNone is the error of a call that has no empty answer, such as a tax
// reversal.
var errNone = errors.New("testparts: this test set no part for this")

// None is every part of a workspace where nothing has happened: no card, no
// Stripe answer, no credit, no tax, no dispute, no refund. Writes do nothing.
// A call with no empty answer returns errNone.
type None struct{}

// Audit.

func (None) Log(context.Context, string, string, string, string, string, map[string]any) error {
	return nil
}
func (None) LogInTx(context.Context, *sql.Tx, audit.Entry) error { return nil }
func (None) ListByResource(context.Context, string, string, string) ([]domain.AuditEntry, error) {
	return nil, nil
}

// Tax: none is charged, so an invoice keeps the amounts it has.

func (None) CommitTax(context.Context, string, string, string) error { return nil }
func (None) ReverseTax(context.Context, string, tax.ReversalRequest) (*tax.ReversalResult, error) {
	return nil, errNone
}
func (None) TaxInvoice(_ context.Context, _ string, inv domain.Invoice, lines []domain.InvoiceLineItem) (domain.InvoiceTax, error) {
	t := NoTax(inv)
	t.Lines = lines
	return t, nil
}
func (None) TaxTopup(_ context.Context, _, _, _ string, _ domain.InvoiceLineItem) (domain.TopupTax, error) {
	return domain.TopupTax{}, errNone
}

// NoTax is the tax that leaves inv as it is, for a test that finalizes a draft
// on the store itself.
func NoTax(inv domain.Invoice) domain.InvoiceTax {
	return domain.InvoiceTax{TaxFacts: inv.TaxFacts, SubtotalCents: inv.SubtotalCents, DiscountCents: inv.DiscountCents, TotalAmountCents: inv.TotalAmountCents}
}

// Customers and subscriptions.

func (None) Get(_ context.Context, tenantID, id string) (domain.Customer, error) {
	return domain.Customer{ID: id, TenantID: tenantID}, nil
}
func (None) GetMany(context.Context, string, []string) ([]domain.Customer, error) { return nil, nil }
func (None) GetBillingProfile(context.Context, string, string) (domain.CustomerBillingProfile, error) {
	return domain.CustomerBillingProfile{}, errs.ErrNotFound
}
func (None) SearchIDsByNameOrEmail(context.Context, string, string) ([]string, error) {
	return nil, nil
}
func (None) CustomerCurrencyFacts(context.Context, string, string) (profile, plan string, err error) {
	return "", "", nil
}
func (None) TenantLocation(context.Context, string) (*time.Location, error) { return time.UTC, nil }

// NewCustomerPlan starts no plan, as in a mode with no default plan.
func (None) NewCustomerPlan(context.Context, string) (func(tx *sql.Tx, customerID, planID string) (string, error), error) {
	return func(*sql.Tx, string, string) (string, error) { return "", nil }, nil
}
func (None) SubscriptionLabel(context.Context, string, string) (string, error) {
	return "", errs.ErrNotFound
}

// Stripe and payments.

func (None) KeyStateFor(context.Context, string, bool) (domain.StripeKeyState, error) { return "", nil }
func (None) PaymentReadyCustomers(context.Context, string, []string) (map[string]bool, error) {
	return nil, nil
}
func (None) PaymentPagesLive(context.Context, string, []string) (map[string]bool, error) {
	return nil, nil
}
func (None) RetryBlockingDeclinesOnDefaultCards(context.Context, string, []string) (map[string]string, error) {
	return nil, nil
}
func (None) RetryBlockingDecline(context.Context, string, string, string) (string, error) {
	return "", nil
}
func (None) StopCollection(context.Context, string, domain.Invoice)         {}
func (None) ExpireCheckoutSessions(context.Context, string, domain.Invoice) {}
func (None) CollectInvoice(context.Context, string, string, *time.Time)     {}
func (None) ReadRefund(context.Context, string) (domain.StripeRefundFacts, error) {
	return domain.StripeRefundFacts{}, errNone
}

// Disputes, and refunds made in Stripe.

func (None) ListDisputesByInvoice(context.Context, string, string) ([]domain.InvoiceDispute, error) {
	return []domain.InvoiceDispute{}, nil
}
func (None) NoticeDisputesByInvoices(context.Context, string, []string) (map[string]domain.InvoiceDispute, error) {
	return nil, nil
}
func (None) ListStripeRefunds(context.Context, string, string) ([]domain.InvoiceStripeRefund, error) {
	return []domain.InvoiceStripeRefund{}, nil
}
func (None) StripeRefundsNeedingReview(context.Context, string, []string) (map[string]domain.FlaggedStripeRefunds, error) {
	return nil, nil
}
func (None) DismissStripeRefund(context.Context, string, string, string, string) (domain.InvoiceStripeRefund, error) {
	return domain.InvoiceStripeRefund{}, errs.ErrNotFound
}

// Credit and credit notes.

func (None) ApplyToInvoiceAt(context.Context, string, string, string, int64, time.Time, ...string) (int64, error) {
	return 0, nil
}
func (None) ReverseForInvoiceTx(context.Context, *sql.Tx, string, string, string, string) (domain.CreditReturn, error) {
	return domain.CreditReturn{}, nil
}
func (None) IssuedCreditedCents(context.Context, string, string) (int64, error) { return 0, nil }
func (None) List(context.Context, string, string) ([]domain.CreditNote, error)  { return nil, nil }
func (None) ListIssued(context.Context, string, string) ([]domain.CreditNote, error) {
	return nil, nil
}
func (None) ListIssuedForInvoice(context.Context, string, string) ([]domain.CreditNote, error) {
	return nil, errNone
}
func (None) ReadAmountLeftToReturn(context.Context, string, domain.Invoice) (int64, error) {
	return 0, errNone
}
func (None) UnusedCredit(context.Context, string, string, time.Time) (int64, error) {
	return 0, errNone
}
func (None) TopupGrant(context.Context, string, string) (cents int64, expires *time.Time, found bool, err error) {
	return 0, nil, false, nil
}
func (None) UnbilledUsage(context.Context, string, string) (map[string]int64, error) {
	return nil, nil
}
