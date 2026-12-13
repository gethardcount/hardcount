package domain

// The words a subscription's audit rows are written with (ADR-090's frozen
// vocabulary, and ADR-128). The subscription activity timeline reads these
// rows and words each one as an activity line, so a writer and the timeline
// must name a row the same way. Every writer uses these constants. The
// timeline's tests list them (subscriptionAuditActions and
// subscriptionAuditSubActions in internal/subscription), so a new row kind
// that has no words fails a test instead of reaching the screen as
// "Subscription changed".
//
// The wire strings are frozen: audit rows already written carry them. The
// tokens of rows only earlier releases wrote have no constant; the timeline
// reads each such row as one line (earlierReleaseActions in
// internal/subscription).

// AuditActionSubscriptionNetNegativeUsage is the action of the row billing
// writes when usage below zero after corrections was billed as zero (#1193).
// The other subscription rows use AuditActionCreate, AuditActionCancel and
// AuditActionUpdate.
const AuditActionSubscriptionNetNegativeUsage = "subscription.net_negative_usage"

// SubAuditBillingRetried is the metadata "action" of the AuditActionUpdate
// row written when an operator retries a subscription's billing.
const SubAuditBillingRetried = "billing_retried"
