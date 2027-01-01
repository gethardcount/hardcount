package domain

// NotifyOutcome says whether an email to a customer was queued or left out on
// purpose. Never return nil alone for one that was left out: the dashboard
// would then say that the customer was emailed.
type NotifyOutcome string

const (
	// NotifySent: the email is in the outbox. That is not yet delivered; the
	// outbox records that.
	NotifySent NotifyOutcome = "sent"
	// NotifySkippedNoEmail: the customer has no email address. That is no
	// error. The invoice is not marked as emailed, so the next billing run
	// tries again.
	NotifySkippedNoEmail NotifyOutcome = "skipped_no_email"
)
