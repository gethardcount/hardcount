package domain

// Three things stop a new charge of an open invoice: a payment whose result is
// not known, another charge's live hold, and a customer who may be paying on
// the payment page. Each condition below is true when its own one does not
// apply. Every charge uses these, so all follow the same rule.
//
// alias names the invoices row in the query, or is "invoices" when the table
// has no alias. Never pass an empty one: a bare id would mean the id of the
// payment-page condition's own subquery.

// PaymentNotInFlightSQL is false while the payment's result is not known.
func PaymentNotInFlightSQL(alias string) string {
	return column(alias, "payment_status") + " <> 'unknown'"
}

// ChargeHoldFreeSQL is true when no charge holds the invoice: no hold is set,
// or it has ended by the database clock. charge_hold.go says why an ended hold
// is free.
func ChargeHoldFreeSQL(alias string) string {
	c := column(alias, "auto_charge_claimed_until")
	return "(" + c + " IS NULL OR " + c + " <= now())"
}

// ChargeHoldLiveSQL is the opposite of ChargeHoldFreeSQL. It is never NULL.
func ChargeHoldLiveSQL(alias string) string {
	return "NOT " + ChargeHoldFreeSQL(alias)
}

// NoLiveHostedPageSQL is false while the customer may be paying on the payment
// page (HostedCheckoutLiveSQL).
func NoLiveHostedPageSQL(alias string) string {
	return "NOT " + HostedCheckoutLiveSQL(column(alias, "id"))
}

func column(alias, name string) string { return alias + "." + name }
