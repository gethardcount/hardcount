package domain

// The words a subscription's audit rows are written with (ADR-090's frozen
// vocabulary). Every writer uses these constants, never a literal, and the
// Audit log page labels a row by its token.
//
// The wire strings are frozen: audit rows already written carry them. The
// tokens of rows only earlier releases wrote have no constant, and the Audit
// log page labels each such row "Recorded in an earlier release", so none may
// be written again. TestSubscriptionAuditWriters_UseDomainConstants in
// internal/subscription holds both rules.

// AuditActionSubscriptionNetNegativeUsage is the action of the row billing
// writes when usage below zero after corrections was billed as zero (#1193).
// The other subscription rows use AuditActionCreate, AuditActionCancel and
// AuditActionUpdate.
const AuditActionSubscriptionNetNegativeUsage = "subscription.net_negative_usage"

// SubAuditBillingRetried is the metadata "action" of the AuditActionUpdate
// row written when an operator retries a subscription's billing.
const SubAuditBillingRetried = "billing_retried"
