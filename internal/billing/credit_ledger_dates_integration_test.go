package billing_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// TestCreditLedger_TheCloseEntryIsDatedWhenWritten: the March period ends at
// 00:00 on 1 April and its close runs at 01:00, on the engine's clock (not
// the machine's). The ledger, as GET /v1/credits/ledger lists it, dates the
// close's usage entry 01:00, names the period it pays for, and every running
// balance is one the customer held. An expiry keeps the instant the credit
// expired: at 00:30 the balance still holds the $49.00 kept for March's
// invoice. The invoice is paid as of the period end in every case.
//
// Mutation: date the usage entry at the period end; it lands before the close
// ran (just after the top-up, or at 00:00).
func TestCreditLedger_TheCloseEntryIsDatedWhenWritten(t *testing.T) {
	type grant struct {
		at      time.Duration // from the period end; negative is before it
		cents   int64
		expires time.Duration // from the period end; 0 is none
	}
	for _, tc := range []struct {
		name   string
		grants []grant
		want   []string // date (minutes from the period end), type, amount, balance after
	}{
		{"credit bought after the period end",
			[]grant{{-17 * 24 * time.Hour, 1000, 0}, {20 * time.Minute, 10000, 0}},
			[]string{"-24480m grant 1000 1000", "20m grant 10000 11000", "60m usage -4900 6100"}},
		{"credit that expired after the period end",
			[]grant{{-17 * 24 * time.Hour, 1000, 0}, {-12 * 24 * time.Hour, 10000, 30 * time.Minute}},
			[]string{"-24480m grant 1000 1000", "-17280m grant 10000 11000", "30m expiry -5100 5900", "60m usage -4900 1000"}},
		{"both",
			[]grant{{-12 * 24 * time.Hour, 10000, 30 * time.Minute}, {20 * time.Minute, 10000, 0}},
			[]string{"-17280m grant 10000 10000", "20m grant 10000 20000", "30m expiry -5100 14900", "60m usage -4900 10000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newExpiryEnv(t, "Ledger dates "+tc.name)
			sub := x.dueSub(t, "sub-dates", x.planOK, x.periodEnd)
			for _, g := range tc.grants {
				in := credit.GrantInput{Currency: "USD", CustomerID: sub.CustomerID, AmountCents: g.cents, Description: "grant"}
				if g.expires != 0 {
					exp := x.periodEnd.Add(g.expires)
					in.ExpiresAt = &exp
				}
				if _, err := x.credits.Grant(clock.WithEffectiveNow(x.ctx, x.periodEnd.Add(g.at)), x.tenantID, in); err != nil {
					t.Fatalf("grant: %v", err)
				}
			}

			x.clock.Set(x.periodEnd.Add(time.Hour))
			x.eng.RunCycle(x.ctx, 50, nil)
			x.expire(t)

			inv := x.periodInvoice(t, sub.ID)
			if inv.CreditsAppliedCents != 4900 || inv.PaidAt == nil || !inv.PaidAt.Equal(x.periodEnd) {
				t.Fatalf("invoice credits %d paid_at %v, want 4900 at the period end %v", inv.CreditsAppliedCents, inv.PaidAt, x.periodEnd)
			}
			rows, err := x.credits.ListEntries(x.ctx, credit.ListFilter{TenantID: x.tenantID, CustomerID: sub.CustomerID, Sort: "created_at", SortDir: "asc", Limit: 50})
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			var got []string
			for _, r := range rows {
				got = append(got, fmt.Sprintf("%.0fm %s %d %d", r.CreatedAt.Sub(x.periodEnd).Minutes(), r.EntryType, r.AmountCents, r.BalanceAfter))
				if r.EntryType == "usage" && r.Description != "Applied to invoice "+inv.InvoiceNumber+" for Mar 1, 2026 – Mar 31, 2026" {
					t.Errorf("usage entry text = %q, want the invoice and the period it pays for", r.Description)
				}
			}
			if strings.Join(got, "; ") != strings.Join(tc.want, "; ") {
				t.Errorf("ledger\n got: %s\nwant: %s", strings.Join(got, "; "), strings.Join(tc.want, "; "))
			}
		})
	}
}
