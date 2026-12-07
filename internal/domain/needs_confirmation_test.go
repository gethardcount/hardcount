package domain

import "testing"

// Which decline codes ask what of the customer: a hard decline asks for a
// different card, authentication_required for the customer's confirmation,
// and every other code for nothing beyond paying. The first two need the
// customer to act.
func TestDeclineAskOf(t *testing.T) {
	cases := []struct {
		code string
		ask  DeclineAsk
	}{
		{"lost_card", DeclineAskNewCard},
		{"incorrect_number", DeclineAskNewCard},
		{"authentication_required", DeclineAskConfirm},
		// Related, but not on Stripe Billing's no-retry list.
		{"authentication_not_handled", DeclineAskNone},
		{"insufficient_funds", DeclineAskNone},
		{"generic_decline", DeclineAskNone},
		{"", DeclineAskNone},
	}
	for _, tc := range cases {
		if got := DeclineAskOf(tc.code); got != tc.ask {
			t.Errorf("DeclineAskOf(%q) = %q, want %q", tc.code, got, tc.ask)
		}
		if got, want := NeedsCustomerAction(tc.code), tc.ask != DeclineAskNone; got != want {
			t.Errorf("NeedsCustomerAction(%q) = %v, want %v", tc.code, got, want)
		}
	}
	if IsHardDecline(AuthenticationRequiredCode) {
		t.Error("authentication_required is a hard decline: its copy would ask for a different card")
	}
}
