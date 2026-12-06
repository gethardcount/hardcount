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
// The wire strings are frozen: audit rows already written carry them.

// Audit actions of subscription rows, besides the generic AuditActionCreate,
// AuditActionCancel and AuditActionUpdate. AuditActionActivate has no writer:
// only rows written by earlier releases carry it.
const (
	// AuditActionSubscriptionPlanChange: a plan change was scheduled
	// (metadata "action" SubAuditPlanChangeScheduled). Stored rows keep the
	// wire string, and rows earlier releases wrote under it can also record a
	// plan or quantity changed at once.
	AuditActionSubscriptionPlanChange = "subscription.item_updated"
	// AuditActionSubscriptionPendingChangeApplied: a scheduled plan change
	// took effect at the period boundary.
	AuditActionSubscriptionPendingChangeApplied = "subscription.pending_change_applied"
	// AuditActionSubscriptionThresholdCrossed: an earlier release issued an
	// invoice early because spend crossed the subscription's threshold.
	// Nothing writes it now. Rows that earlier versions wrote still render.
	AuditActionSubscriptionThresholdCrossed = "subscription.threshold_crossed"
	// AuditActionSubscriptionThresholdDeferred: an earlier release found
	// spend over the threshold, but the price billed on peak usage, so the
	// usage was billed at the period's close. Nothing writes it now. Rows
	// that earlier versions wrote still render.
	AuditActionSubscriptionThresholdDeferred = "subscription.threshold_deferred"
	// AuditActionSubscriptionProrationFailed: an item change was made, but
	// its prorated charge or credit was not. Nothing writes it now. Rows
	// that earlier versions wrote still render.
	AuditActionSubscriptionProrationFailed = "subscription.proration_failed"
	// AuditActionSubscriptionNetNegativeUsage: usage below zero after
	// corrections was billed as zero (#1193).
	AuditActionSubscriptionNetNegativeUsage = "subscription.net_negative_usage"
)

// Values of a subscription audit row's metadata "action", which says what an
// AuditActionUpdate, AuditActionCancel or AuditActionSubscriptionPlanChange
// row did.
const (
	SubAuditBillingRetried = "billing_retried"
	// SubAuditCancelScheduled and SubAuditCancelCleared ride rows an earlier
	// release wrote when a cancel at the period's end was scheduled or
	// cleared. Nothing writes them now.
	SubAuditCancelScheduled = "cancel_scheduled"
	SubAuditCancelCleared   = "cancel_cleared"
	// SubAuditThresholdsSet and SubAuditThresholdsCleared ride rows an
	// earlier release wrote when a spend threshold was set or removed.
	// Nothing writes them now.
	SubAuditThresholdsSet             = "billing_thresholds_set"
	SubAuditThresholdsCleared         = "billing_thresholds_cleared"
	SubAuditPendingPlanChangeCanceled = "cancel_pending_item_plan_change"
	// SubAuditPlanChangeScheduled rides an AuditActionSubscriptionPlanChange
	// row.
	SubAuditPlanChangeScheduled = "item_plan_changed"
)
