package domain

// ChargeClaimState says whether automatic collection could take an invoice's
// charge hold now, and if not, why. It is the rule of
// invoice.PostgresStore.ClaimAutoCollect, read without taking the hold
// (ChargeClaimStateOf). A run that did not charge an invoice reports it.
type ChargeClaimState int

const (
	// ChargeClaimable: the hold could be taken now.
	ChargeClaimable ChargeClaimState = iota
	// ChargeNothingToCharge: the invoice is not finalized, not pending, or
	// not in the auto-charge queue (paid, voided, declined, or gone).
	ChargeNothingToCharge
	// ChargePayingOnHostedPage: the customer may be paying it on the hosted
	// page (HostedCheckoutLiveSQL).
	ChargePayingOnHostedPage
	// ChargeHeldByAttempt: a charge attempt holds it, or the result of one is
	// not known yet (payment unknown).
	ChargeHeldByAttempt
)
