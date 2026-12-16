package domain

import "errors"

// ErrCardOfAnotherCustomer marks an attach refused because the card is saved
// under another customer. Nothing was written. Hardcount saves a card under
// the customer whose Stripe customer holds it, so only a Stripe object made
// outside Hardcount, carrying Hardcount's metadata, can name another customer
// for it.
var ErrCardOfAnotherCustomer = errors.New("the card is saved under another customer")
