package domain

import "time"

// CustomerEmail is one email Hardcount queued for a customer about an
// invoice, as the invoice's Activity and the customer's Sent emails list show
// it. It is a row of email_outbox, sent or not.
type CustomerEmail struct {
	ID        string
	EmailType string
	Status    string // pending, dispatched, failed or skipped
	To        string
	// Trigger is why a payment_setup_request email was sent; empty on other
	// types. Hardcount stopped sending that type at migration 00274, and the
	// rows from before still show.
	Trigger string

	CreatedAt    time.Time
	DispatchedAt *time.Time
	// EffectiveAt is the instant of the email's action (ADR-104), the date
	// its activity line shows.
	EffectiveAt time.Time

	// LastError is a failed row's raw error. An activity line never shows it:
	// it shows SendFailure, the same error in one of the kinds a line can name
	// (activity.SendFailure*), empty when no kind fits.
	LastError   string
	SendFailure string
	// SkipReason is the state the invoice reached that made Hardcount skip a
	// queued email: paid, voided, uncollectible or gone. Empty on a row
	// skipped before migration 00187 recorded it.
	SkipReason string

	// InvoiceNumber is empty on a top-up's offer, which is sent before the
	// top-up has a number. CreditNoteNumber is set on a credit note's email.
	InvoiceNumber    string
	CreditNoteNumber string
	// InvoiceID and CreditNoteID are the ids of those two, for a link.
	// ListByCustomer fills them, and ListByInvoice leaves them empty.
	// CreditNoteID is empty when the note no longer exists.
	InvoiceID    string
	CreditNoteID string
}
