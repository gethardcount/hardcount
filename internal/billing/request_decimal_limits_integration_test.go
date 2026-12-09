package billing_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/usage"
)

// Request decimals are validated with one helper and their limits are
// documented. These cases send rates at the edges of those limits through the
// public price edit route, store them in
// Postgres, and bill them at the real
// period close: each invoice line must come out to the cents worked out by
// hand below. The same amounts billed before the limits existed, so valid
// rates bill as they did.
func TestRequestRates_ValidEdgesBillAsBefore(t *testing.T) {
	cases := []struct {
		name string
		// rule is the body fragment of the fixture's price, edited to it.
		rule      string
		qty       []string
		wantCents int64
		// want is the rate as Postgres must hold it, read back from the store.
		want string
	}{
		{
			// 2.5e14 × 1e-12 = 250 cents.
			name:      "per_unit, smallest rate",
			rule:      `"unit_amount_cents":"0.000000000001"`,
			qty:       []string{"150000000000000", "100000000000000"},
			wantCents: 250,
			want:      "0.000000000001",
		},
		{
			// 2 × 99999999.999999999999 = 199999999.999999999998, rounds to
			// 200000000.
			name:      "per_unit, large rate with 12 places",
			rule:      `"unit_amount_cents":"99999999.999999999999"`,
			qty:       []string{"2"},
			wantCents: 200000000,
			want:      "99999999.999999999999",
		},
		{
			// 0.500000000001 rounds to 1. With the 12th place dropped it
			// would be 0.5, which rounds half to even: 0.
			name:      "per_unit, a rate with 12 places",
			rule:      `"unit_amount_cents":"0.500000000001"`,
			qty:       []string{"1"},
			wantCents: 1,
			want:      "0.500000000001",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lf := newLiveFixture(t, "Request Rates "+tc.name, 0)
			ctx := lf.ctx
			h := pricing.NewHandler(lf.pricingSvc)
			send := func(routes http.Handler, method, path, body string, want int) []byte {
				t.Helper()
				req := httptest.NewRequest(method, path, strings.NewReader(body)).
					WithContext(auth.WithTenantID(ctx, lf.tenantID))
				rr := httptest.NewRecorder()
				routes.ServeHTTP(rr, req)
				if rr.Code != want {
					t.Fatalf("%s %s %s: status %d, want %d; body %s", method, path, body, rr.Code, want, rr.Body.String())
				}
				return rr.Body.Bytes()
			}

			// The fixture's price, edited through the API to the case's
			// rate, in force from before the period opened.
			send(h.PlanRoutes(), http.MethodPatch, "/"+lf.planID+"/prices/"+lf.priceID, `{`+tc.rule+`}`, http.StatusOK)
			backdateLatestVersion(t, lf.db, ctx, lf.priceID, lf.cycleStart.Add(-2*time.Hour))
			listed, err := lf.pricingSvc.ListPlanPrices(ctx, lf.tenantID, lf.planID)
			if err != nil || len(listed) != 1 {
				t.Fatalf("read price: %v (%d prices)", err, len(listed))
			}
			stored := listed[0]
			if got := stored.UnitAmountCents.String(); got != tc.want {
				t.Errorf("stored rate %s, want %s", got, tc.want)
			}

			for i, q := range tc.qty {
				ts := lf.cycleStart.Add(time.Duration(i+1) * time.Minute)
				if _, err := lf.usageSvc.Ingest(ctx, lf.tenantID, usage.IngestInput{
					CustomerID: lf.customerID, MeterID: lf.meterID, Quantity: decimal.RequireFromString(q), Timestamp: &ts,
				}); err != nil {
					t.Fatalf("ingest %s: %v", q, err)
				}
			}
			if n := lf.closeEveryPeriod(t); n != 1 {
				t.Fatalf("period close made %d invoices, want 1", n)
			}
			invs := lf.listInvoices(t, ctx)
			if len(invs) != 1 {
				t.Fatalf("%d invoices, want 1", len(invs))
			}
			lines, err := lf.invStore.ListLineItems(ctx, lf.tenantID, invs[0].ID)
			if err != nil {
				t.Fatalf("list lines: %v", err)
			}
			var usageCents int64
			for _, l := range lines {
				if l.LineType == domain.LineTypeUsage {
					usageCents += l.AmountCents
				}
			}
			if usageCents != tc.wantCents {
				t.Errorf("usage billed %d cents, want %d", usageCents, tc.wantCents)
			}
		})
	}
}
