package domain

import (
	"slices"
	"testing"
	"time"
)

// storedDisputeStatuses are the ten statuses Stripe documents for a Dispute.
var storedDisputeStatuses = []DisputeStatus{
	DisputeWarningNeedsResponse, DisputeWarningUnderReview, DisputeWarningClosed,
	DisputeNeedsResponse, DisputeUnderReview, DisputeAppealNeedsResponse, DisputeAppealUnderReview,
	DisputeWon, DisputeLost, DisputePrevented,
}

// TestDisputeStatus_ValidAndClosed: the ten statuses Stripe documents for a
// Dispute are the ten Hardcount stores (the column's CHECK lists the same), and
// exactly won, lost, warning_closed and prevented are closed.
func TestDisputeStatus_ValidAndClosed(t *testing.T) {
	closed := map[DisputeStatus]bool{DisputeWarningClosed: true, DisputeWon: true, DisputeLost: true, DisputePrevented: true}
	for _, s := range storedDisputeStatuses {
		if !s.Valid() {
			t.Errorf("%s: not valid", s)
		}
		if s.Closed() != closed[s] {
			t.Errorf("%s: closed = %v, want %v", s, s.Closed(), closed[s])
		}
	}
	for _, s := range []DisputeStatus{"", "charge_refunded", "under_arbitration"} {
		if s.Valid() || s.Closed() {
			t.Errorf("%q: valid=%v closed=%v, want neither", s, s.Valid(), s.Closed())
		}
	}
}

// TestInvoiceDispute_SupersededBy is the ordering rule that makes the record
// insensitive to delivery order: a later event replaces the row, an earlier
// one never does, the same event never does (a redelivery), and within one
// second the later stage of the dispute's life wins.
func TestInvoiceDispute_SupersededBy(t *testing.T) {
	at := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	row := InvoiceDispute{Status: DisputeUnderReview, LastEventAt: at, LastStripeEventID: "evt_row"}
	snap := func(id string, s DisputeStatus, when time.Time) DisputeSnapshot {
		return DisputeSnapshot{StripeEventID: id, Status: s, EventAt: when}
	}
	cases := []struct {
		name string
		s    DisputeSnapshot
		want bool
	}{
		{"later event", snap("evt_b", DisputeNeedsResponse, at.Add(time.Second)), true},
		{"earlier event", snap("evt_b", DisputeLost, at.Add(-time.Second)), false},
		{"same event redelivered, even if its time were later", snap("evt_row", DisputeLost, at.Add(time.Hour)), false},
		{"same second, later stage", snap("evt_b", DisputeLost, at), true},
		{"same second, earlier stage", snap("evt_b", DisputeNeedsResponse, at), false},
		{"same second, same stage", snap("evt_b", DisputeUnderReview, at), false},
	}
	for _, tc := range cases {
		if got := row.SupersededBy(tc.s); got != tc.want {
			t.Errorf("%s: SupersededBy = %v, want %v", tc.name, got, tc.want)
		}
	}
	// A late win: lost, then won days later.
	lost := InvoiceDispute{Status: DisputeLost, LastEventAt: at, LastStripeEventID: "evt_lost"}
	if !lost.SupersededBy(snap("evt_won", DisputeWon, at.Add(72*time.Hour))) {
		t.Error("a later won must replace lost (Stripe's late win)")
	}
	// Two closes in one second do not order each other: the first one stays.
	if lost.SupersededBy(snap("evt_won", DisputeWon, at)) {
		t.Error("won in the same second as lost must not replace it")
	}

	// Stripe's appeal: under_review, then appeal_needs_response once the
	// response is rejected, appeal_under_review once the appeal is sent, then
	// won or lost. Within one second a close beats an appeal in either order,
	// so a closed dispute never reads as open.
	appeal := InvoiceDispute{Status: DisputeAppealUnderReview, LastEventAt: at, LastStripeEventID: "evt_appeal"}
	for _, tc := range []struct {
		name string
		row  InvoiceDispute
		s    DisputeSnapshot
		want bool
	}{
		{"appeal a second after the review", row, snap("evt_a", DisputeAppealNeedsResponse, at.Add(time.Second)), true},
		{"won a second after the appeal", appeal, snap("evt_w", DisputeWon, at.Add(time.Second)), true},
		{"appeal response, then its review", InvoiceDispute{Status: DisputeAppealNeedsResponse, LastEventAt: at}, snap("evt_r", DisputeAppealUnderReview, at), true},
		{"same second: won after an appeal row", appeal, snap("evt_w", DisputeWon, at), true},
		{"same second: appeal after a lost row", lost, snap("evt_a", DisputeAppealNeedsResponse, at), false},
		{"same second: appeal after the first review", row, snap("evt_a", DisputeAppealNeedsResponse, at), true},
	} {
		if got := tc.row.SupersededBy(tc.s); got != tc.want {
			t.Errorf("%s: SupersededBy = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestOpenChargebackStatuses_NeitherInquiryNorClosed: the statuses the
// notices and the invoice list's dispute_open filter query are exactly those
// of a dispute that is neither an inquiry nor closed.
func TestOpenChargebackStatuses_NeitherInquiryNorClosed(t *testing.T) {
	var want []DisputeStatus
	for _, s := range storedDisputeStatuses {
		if !s.Inquiry() && !s.Closed() {
			want = append(want, s)
		}
	}
	got := slices.Sorted(slices.Values(OpenChargebackStatuses()))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("OpenChargebackStatuses() = %v, want %v", got, want)
	}
}
