package domain

// NotifyOutcome says what a customer-notification effect did. Effect
// interfaces return it instead of a bare nil, so the caller can tell a policy
// skip (for example, "the customer has no email, so there is nothing to
// send") from a successful send. The rule: returning nil for a skipped effect
// is forbidden, because no surface may claim an effect whose outcome it
// cannot read: a silent skip let a "has been emailed" banner claim a send
// that never happened (#403). The rule applies to new effect interfaces.
type NotifyOutcome string

const (
	// NotifySent: the notification was handed to the delivery layer (the
	// email outbox). Delivery itself is asynchronous, so "sent" here means
	// queued to be sent. The outbox and the timeline are the delivery record.
	NotifySent NotifyOutcome = "sent"
	// NotifySkippedNoEmail: a policy skip. The customer has no email address
	// on file, so there is nothing to send to. It is not an error, and
	// callers branch on it. The collector logs it and leaves the invoice
	// unstamped, so its next visit tries again.
	NotifySkippedNoEmail NotifyOutcome = "skipped_no_email"
)
