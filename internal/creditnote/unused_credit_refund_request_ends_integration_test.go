package creditnote_test

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// ledgerGranter is the production bridge from the refund to the real credit
// ledger (api.creditGrantAdapter), restated here because that adapter is
// unexported.
type ledgerGranter struct{ svc *credit.Service }

func (g ledgerGranter) TopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (creditnote.TopupGrant, int64, bool, error) {
	grant, spendable, found, err := g.svc.TopupGrantAndBalanceTx(ctx, tx, tenantID, invoiceID, at)
	return creditnote.TopupGrant(grant), spendable, found, err
}
func (g ledgerGranter) LockTopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (creditnote.TopupGrant, int64, bool, error) {
	grant, spendable, found, err := g.svc.LockTopupGrantAndBalanceTx(ctx, tx, tenantID, invoiceID, at)
	return creditnote.TopupGrant(grant), spendable, found, err
}
func (g ledgerGranter) TakeBackForTopupNoteTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID, cnID, cnNumber string, slice, refundedGross, grossPaid int64, lostDispute bool) (int64, error) {
	res, err := g.svc.TakeBackForTopupNoteTx(ctx, tx, tenantID, invoiceID, cnID, cnNumber, slice, refundedGross, grossPaid, lostDispute)
	return res.RemainingAfterCents, err
}

// TestUnusedCreditRefund_RequestEndsAfterTheCommit_TheRefundIsStillSent: a
// refund of a top-up's unused credit commits its credit note, with the credit
// taken back, then asks Stripe for the refund. The request can end in
// between: its client hangs up (a request with no Idempotency-Key gets the
// cancel), or the route's time limit passes. The refund still reaches Stripe,
// once, and the note records it as succeeded. On the request's context, the
// Stripe credentials could not be read, nothing was sent, and the note
// recorded the refund as failed.
//
// The real Stripe refunder runs with Stripe's API stubbed. The request ends
// as the refund starts reading the credentials, its first step after the
// commit.
func TestUnusedCreditRefund_RequestEndsAfterTheCommit_TheRefundIsStillSent(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	for _, c := range []struct {
		name string
		// request returns the request's context, and what ends it once the
		// unused credit refund has committed.
		request func() (context.Context, func())
	}{
		{"the client hangs up", func() (context.Context, func()) {
			reqCtx, cancel := context.WithCancel(ctx)
			return reqCtx, cancel
		}},
		{"the route's time limit passes", func() (context.Context, func()) {
			reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			t.Cleanup(cancel)
			return reqCtx, func() { <-reqCtx.Done() }
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tenantID := testutil.CreateTestTenant(t, db, "Unused credit refund request ends "+c.name)
			if _, err := tenantstripe.NewStore(db).Upsert(auth.WithTenantID(ctx, tenantID), tenantstripe.UpsertInput{
				TenantID: tenantID, Livemode: false, SecretKey: "sk_test_unused_credit_refund_ends", PublishableKey: "pk_test_unused_credit_refund_ends",
			}); err != nil {
				t.Fatalf("store the Stripe key: %v", err)
			}
			creditStore := credit.NewPostgresStore(db)
			creditStore.SetOutboxEnqueuer(webhook.NewOutboxStore(db))
			credits := credit.NewService(creditStore)
			settings := tenant.NewSettingsStore(db)
			invStore := invoice.NewPostgresStore(db)
			invStore.SetCommitFunder(credits)
			invStore.SetInvoiceNumberer(settings)
			cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{ExternalID: "cus_unused_credit_refund_ends", DisplayName: "Unused credit refund"})
			if err != nil {
				t.Fatal(err)
			}
			grant := int64(10000)
			topups := invoice.NewService(invStore, nil, settings)
			topups.SetTopupTaxer(testutil.UntaxedTopups{})
			topup, err := topups.Create(ctx, tenantID, invoice.CreateInput{
				CustomerID: cust.ID, Currency: "usd",
				LineItems: []invoice.AddLineItemInput{{Description: "Prepaid credit", Quantity: 1, UnitAmountCents: 9000, CommitGrantedCents: &grant}},
			})
			if err != nil {
				t.Fatalf("create the top-up: %v", err)
			}
			if _, _, err := invStore.MarkPaidCardSettlementTransition(ctx, tenantID, topup.ID, "pi_unused_credit_refund_ends", time.Now().UTC(), 0, nil); err != nil {
				t.Fatalf("pay the top-up by card: %v", err)
			}

			reqCtx, endRequest := c.request()
			stripeAPI := &refundsAPI{}
			creds := &endingCreds{inner: tenantstripe.NewService(tenantstripe.NewStore(db), nil), end: endRequest}
			refunder := payment.NewStripeRefunder(payment.NewStripeClientsWithHTTPClient(creds, &http.Client{Transport: stripeAPI}))
			cnStore := creditnote.NewPostgresStore(db)
			svc := creditnote.NewService(cnStore, invStore, refunder, ledgerGranter{credits})
			svc.SetNumberGenerator(settings)
			svc.SetUnbilledUsageReader(noUnbilledUsage{})
			svc.SetStripeRefundRecording(cnStore, invStore, webhook.NewOutboxStore(db))

			route := chi.NewRouter()
			route.Post("/{id}", creditnote.NewHandler(svc, creditnote.HandlerDeps{}).RefundUnusedCredit)
			req := httptest.NewRequest(http.MethodPost, "/"+topup.ID, strings.NewReader(`{"all_unused_credit":true}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			route.ServeHTTP(rec, req.WithContext(auth.WithTenantID(reqCtx, tenantID)))

			if creds.reads.Load() < 2 {
				t.Fatalf("the refund never read the Stripe credentials: %d %s", rec.Code, rec.Body.String())
			}
			notes, err := svc.List(ctx, creditnote.ListFilter{TenantID: tenantID, InvoiceID: topup.ID})
			if err != nil || len(notes) != 1 {
				t.Fatalf("notes %v, err %v; want the one refund note", notes, err)
			}
			if rec.Code != http.StatusCreated {
				t.Errorf("refund answered %d %s, want 201", rec.Code, rec.Body.String())
			}
			keys := stripeAPI.keys()
			if len(keys) != 1 || keys[0] != "hardcount_cn_"+notes[0].ID || notes[0].RefundStatus != domain.RefundSucceeded {
				t.Errorf("Stripe got refunds keyed %q and the note's refund is %q; want one keyed hardcount_cn_%s, and succeeded", keys, notes[0].RefundStatus, notes[0].ID)
			}
		})
	}
}

// endingCreds ends the request at the second read of the Stripe credentials,
// then reads them on the context it was given. The first read is the refund's
// check that Stripe is connected, before anything changes; the second is the
// card refund's call, after the commit.
type endingCreds struct {
	inner payment.StripeCredentials
	end   func()
	reads atomic.Int32
}

func (c *endingCreds) GetPlaintext(ctx context.Context, tenantID string, livemode bool) (tenantstripe.PlaintextSecrets, error) {
	if c.reads.Add(1) == 2 {
		c.end()
	}
	return c.inner.GetPlaintext(ctx, tenantID, livemode)
}

// refundsAPI answers Stripe's create-refund call with a succeeded refund and
// keeps each call's Idempotency-Key.
type refundsAPI struct {
	mu         sync.Mutex
	refundKeys []string
}

func (a *refundsAPI) keys() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.refundKeys...)
}

func (a *refundsAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && req.URL.Path == "/v1/refunds" {
		a.mu.Lock()
		a.refundKeys = append(a.refundKeys, req.Header.Get("Idempotency-Key"))
		a.mu.Unlock()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"re_unused_credit_refund_ends","object":"refund","amount":9000,"currency":"usd","status":"succeeded"}`)),
		Request:    req,
	}, nil
}

// noUnbilledUsage is billing with no usage not invoiced yet.
type noUnbilledUsage struct{}

func (noUnbilledUsage) UnbilledUsage(context.Context, string, string) (map[string]int64, error) {
	return nil, nil
}
