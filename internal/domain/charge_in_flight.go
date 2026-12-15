package domain

// A charge of an open invoice is in flight while its payment's result is not
// known yet (unknown or processing), while a charge attempt holds it (a live
// charge hold), or while the customer may be paying it on the
// hosted page. Every charge claim refuses such an invoice. One definition, so
// the claims cannot drift apart: each condition below holds when its reason
// does NOT apply. alias names the
// invoices row in the query, "invoices" when the table has no alias; it is
// never empty, since the hosted-page condition's subquery has an id of its
// own that a bare id would mean.

// PaymentNotInFlightSQL holds unless the payment's result is not known yet.
func PaymentNotInFlightSQL(alias string) string {
	return column(alias, "payment_status") + " NOT IN ('unknown', 'processing')"
}

// ChargeHoldFreeSQL holds when the invoice has no live charge hold: none is
// set, or it has ended on the database clock. Why an ended hold is free: see
// charge_hold.go.
func ChargeHoldFreeSQL(alias string) string {
	c := column(alias, "auto_charge_claimed_until")
	return "(" + c + " IS NULL OR " + c + " <= now())"
}

// ChargeHoldLiveSQL holds when a charge hold is set and has not ended on the
// database clock: the exact complement of ChargeHoldFreeSQL, never NULL.
func ChargeHoldLiveSQL(alias string) string {
	return "NOT " + ChargeHoldFreeSQL(alias)
}

// NoLiveHostedPageSQL holds unless the customer may be paying on the hosted
// page (HostedCheckoutLiveSQL): one payer at a time.
func NoLiveHostedPageSQL(alias string) string {
	return "NOT " + HostedCheckoutLiveSQL(column(alias, "id"))
}

func column(alias, name string) string { return alias + "." + name }
