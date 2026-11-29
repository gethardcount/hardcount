package paymentmethods_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/paymentmethods"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestNonCardMethod_NeverTheDefault: a payment method Hardcount can't charge
// never becomes the customer's default, the method every charge uses. Not as
// the customer's first method, not when a setup link asks for it, not by Set
// as default, and not when the default card is removed.
func TestNonCardMethod_NeverTheDefault(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 30*time.Second)
	defer cancel()
	tenantID := testutil.CreateTestTenant(t, db, "Non-card default")
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_noncard", DisplayName: "Non-card", Email: "noncard@example.test",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	store := paymentmethods.NewPostgresStore(db)
	save := func(pm paymentmethods.PaymentMethod, makeDefault bool) paymentmethods.PaymentMethod {
		t.Helper()
		pm.CustomerID = cust.ID
		out, _, err := store.Upsert(ctx, tenantID, pm, makeDefault, "", nil)
		if err != nil {
			t.Fatalf("save %s: %v", pm.StripePaymentMethodID, err)
		}
		return out
	}

	link := save(paymentmethods.PaymentMethod{StripePaymentMethodID: "pm_link", Type: "link"}, true)
	if link.IsDefault {
		t.Error("a Link method saved first, by a setup link, became the default")
	}
	card := save(paymentmethods.PaymentMethod{
		StripePaymentMethodID: "pm_card", Type: "card", CardBrand: "visa", CardLast4: "4242", CardFingerprint: "fp_card",
	}, false)
	if !card.IsDefault {
		t.Error("the customer's first card did not become the default beside a Link method")
	}

	if _, err := store.SetDefault(ctx, tenantID, cust.ID, link.ID); !errors.Is(err, errs.ErrInvalidState) {
		t.Errorf("set the Link method as default: err %v, want an invalid-state refusal", err)
	}
	if _, err := store.SetDefault(ctx, tenantID, cust.ID, card.ID); err != nil {
		t.Fatalf("set the card as default: %v", err)
	}
	if _, newDefault, err := store.DetachAndRebalance(ctx, tenantID, cust.ID, card.ID); err != nil {
		t.Fatalf("remove the default card: %v", err)
	} else if newDefault != nil {
		t.Errorf("removing the default card promoted %s (%s), want no default", newDefault.StripePaymentMethodID, newDefault.Type)
	}
}
