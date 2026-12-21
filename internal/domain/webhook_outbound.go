package domain

import "time"

// WebhookEndpoint is a tenant's URL that receives the outbound webhook
// events it subscribes to, signed with its secret.
type WebhookEndpoint struct {
	ID          string   `json:"id"`
	TenantID    string   `json:"tenant_id,omitempty"`
	Livemode    bool     `json:"livemode"`
	URL         string   `json:"url"`
	Description string   `json:"description,omitempty"`
	Secret      string   `json:"-"` // Plaintext signing key. Only populated after create/rotate or after store decrypts it for dispatch.
	SecretLast4 string   `json:"secret_last4"`
	Events      []string `json:"events"`
	Active      bool     `json:"active"`
	// During a rotation with a grace period, SecondarySecret carries the
	// previous signing key, and SecondarySecretExpiresAt is set 72h in the
	// future. The dispatcher signs outbound events with both keys during the
	// window (two v1= entries in Hardcount-Signature, as Stripe does). So
	// partners can roll out a verifier update without breaking production
	// webhooks. After expiry, signing skips both fields. The row keeps them
	// as unused data until the next rotation overwrites them.
	SecondarySecret          string     `json:"-"`
	SecondarySecretLast4     string     `json:"secondary_secret_last4,omitempty"`
	SecondarySecretExpiresAt *time.Time `json:"secondary_secret_expires_at,omitempty"`
	CreatedAt                time.Time  `json:"created_at"`
	UpdatedAt                time.Time  `json:"updated_at"`
}

// WebhookEvent is one outbound event: its type and its payload. Each
// endpoint it is sent to gets its own WebhookDelivery.
type WebhookEvent struct {
	ID        string         `json:"id"`
	TenantID  string         `json:"tenant_id,omitempty"`
	Livemode  bool           `json:"livemode"`
	EventType string         `json:"event_type"`
	Payload   map[string]any `json:"payload"`
	CreatedAt time.Time      `json:"created_at"`
	// ReplayOfEventID is set when an operator produced this row by clicking
	// "Replay" on an earlier event in the dashboard. It points back to the
	// event the operator was looking at, not to the latest replay clone. So
	// the audit chain has one pivot: the original has many clones, never
	// original → A → B → …. The list-deliveries endpoint joins the original
	// and its clones into one attempt timeline.
	ReplayOfEventID *string `json:"replay_of_event_id,omitempty"`
	// ReplayOfCreatedAt is the created_at of the ReplayOfEventID event. A
	// replay goes to receivers under that event's id and this time, so a
	// receiver that skips seen ids skips it. Loaded only by GetEvent and
	// CreateReplayEvent, the two reads that feed a delivery attempt. Not
	// part of the API.
	ReplayOfCreatedAt time.Time `json:"-"`
}

// DeliveryStatus is where one delivery of an event to an endpoint stands.
type DeliveryStatus string

const (
	DeliveryPending   DeliveryStatus = "pending"
	DeliverySucceeded DeliveryStatus = "succeeded"
	DeliveryFailed    DeliveryStatus = "failed"
)

// WebhookDelivery is one event's delivery to one endpoint: its attempts,
// the receiver's last answer and when it retries next.
type WebhookDelivery struct {
	ID                string         `json:"id"`
	TenantID          string         `json:"tenant_id,omitempty"`
	Livemode          bool           `json:"livemode"`
	WebhookEndpointID string         `json:"webhook_endpoint_id"`
	WebhookEventID    string         `json:"webhook_event_id"`
	Status            DeliveryStatus `json:"status"`
	HTTPStatusCode    int            `json:"http_status_code,omitempty"`
	ResponseBody      string         `json:"response_body,omitempty"`
	ErrorMessage      string         `json:"error_message,omitempty"`
	AttemptCount      int            `json:"attempt_count"`
	NextRetryAt       *time.Time     `json:"next_retry_at,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
	CompletedAt       *time.Time     `json:"completed_at,omitempty"`
	// EndpointURL and EndpointDescription are filled only by the
	// delivery-listing JOIN, to name the receiver on the operator timeline.
	// A delivery must keep a human-readable receiver even after its endpoint
	// is deleted. Deletes are soft (migration 0168), so the join still finds
	// the endpoint. Writers never set these.
	EndpointURL         string `json:"endpoint_url,omitempty"`
	EndpointDescription string `json:"endpoint_description,omitempty"`
	// EventType and EventReplayOfID are filled only by the endpoint-scoped
	// delivery-listing JOIN (the endpoint drill-down). That view lists
	// deliveries across events, so each row must say which business fact it
	// carried without fetching the event per row. Writers never set these.
	EventType       string `json:"event_type,omitempty"`
	EventReplayOfID string `json:"event_replay_of_id,omitempty"`
}

// Well-known event types emitted by Hardcount.
const (
	EventInvoiceFinalized = "invoice.finalized"
	EventInvoicePaid      = "invoice.paid"
	EventInvoiceVoided    = "invoice.voided"
	// EventInvoicePaymentRecorded fires when an operator records an
	// out-of-band payment (cheque, wire, cash). It is distinct from
	// invoice.paid (collected by the engine through a PaymentIntent), so
	// analytics can tell the two apart. Stripe makes the same distinction
	// with the paid_out_of_band flag on the invoice.
	EventInvoicePaymentRecorded = "invoice.payment_recorded"
	EventPaymentSucceeded       = "payment.succeeded"
	EventPaymentFailed          = "payment.failed"
	// EventPaymentMethodAttached fires when a payment method lands on a
	// customer through a completed Checkout setup (setup_intent.succeeded)
	// and that saves or changes the card. It is the webhook-side signal that
	// charge-on-attach now proceeds for any queued invoices. Data: the card
	// (PaymentMethodView) and stripe_payment_method_id.
	EventPaymentMethodAttached = "payment_method.attached"
	// EventPaymentMethodUpdated fires when a finished Checkout session saves
	// or changes the customer's card (checkout.session.completed, or the
	// hosted sweep for a session whose webhook was lost). Data: the card
	// (PaymentMethodView) and stripe_customer_id.
	EventPaymentMethodUpdated = "payment_method.updated"
	// EventPaymentDuplicateCharge fires when a second, different
	// PaymentIntent succeeds against an already-paid invoice (two devices,
	// or an old Checkout session that is still live). Money was captured
	// twice, and the extra exists only in Stripe until the operator refunds
	// it. It is its own event for this cause, and nothing refunds it
	// automatically (ADR-068).
	EventPaymentDuplicateCharge = "payment.duplicate_charge"
	// EventPaymentAmountMismatch fires when a charge settles for an amount
	// other than the invoice's amount_due at settle time. It can happen only
	// through a hosted page a release before v0.13.0 opened (payment's
	// SettleSucceeded lists the cases). It only reports: the books show the
	// difference, and the operator reconciles it (ADR-068).
	EventPaymentAmountMismatch = "payment.amount_mismatch"
	// EventPaymentCurrencyMismatch fires when a charge settles in a currency
	// other than the invoice header's. It compares the charge currency
	// Stripe reports with Hardcount's label, case-folded, on the webhook
	// settle path, the one entry point that carries Stripe's value.
	// Hardcount creates the PaymentIntent from the header, so this event
	// means the label moved, or the charge was made out of band. It only
	// reports (ADR-100).
	EventPaymentCurrencyMismatch = "payment.currency_mismatch"
	// EventPaymentReceivedOnVoidedInvoice fires when a payment lands on a
	// voided (or otherwise non-payable) invoice. The void's step that expires
	// the Checkout session failed, and the customer paid in the window that
	// was left. It is a different cause from duplicate_charge: the money is
	// owed back, not collected twice.
	EventPaymentReceivedOnVoidedInvoice = "payment.received_on_voided_invoice"
	// EventPaymentDisputeOpened fires once per Stripe dispute, when Hardcount
	// first records it against an invoice (charge.dispute.*, #979). Queued in
	// the transaction that records it. Hardcount changes nothing else: the invoice
	// stays paid and no money moves.
	EventPaymentDisputeOpened = "payment.dispute_opened"
	// EventPaymentDisputeClosed fires when a recorded dispute reaches a closed
	// status it did not have: won, lost, warning_closed (an inquiry that never
	// became a chargeback) or prevented. A lost dispute that Stripe later
	// marks won fires it again. Queued in the transaction that records it.
	EventPaymentDisputeClosed = "payment.dispute_closed"
	// EventPaymentRefundedInStripe fires once per refund made in Stripe
	// outside Hardcount on one of the invoice's payments (ADR-134), when
	// Hardcount first sees it: recorded as a credit note, or flagged. Queued in
	// the transaction that records it. A later change to the refund (it
	// fails, say) sends nothing more; a recorded note's refund status follows
	// it as for any refund.
	EventPaymentRefundedInStripe = "payment.refunded_in_stripe"
	EventSubscriptionCreated     = "subscription.created"
	EventSubscriptionCanceled    = "subscription.canceled"
	// credit.balance_depleted and credit.balance_recovered fire when the
	// settled balance crosses zero (ADR-078). Each ledger-writing transaction
	// computes SUM(amount_cents) before and after, and enqueues the event in
	// the same transaction (transactional outbox). They are well ordered per
	// customer, because every balance writer holds the per-customer advisory
	// lock. Each is about the balance in one currency, the payload's
	// `currency` (ADR-129). depleted also carries the CreditBalanceReason the
	// writer states.

	// EventCreditBalanceLow fires when the customer's live figure (what is
	// left with usage not yet invoiced, in the currency they are invoiced in)
	// falls under the tenant's level
	// (tenant_settings.credit_balance_low_threshold_cents), once per crossing.
	// gate.Warner checks it once a minute. The level applies in each
	// currency's own units, and when it is unset the event never fires. The
	// payload carries the settled balance, the live entry (live_balance),
	// threshold_cents and the reason.
	EventCreditBalanceLow = "credit.balance_low"
	// EventCreditBalanceDepleted fires on the >0 → <=0 crossing. It has a
	// known lag: an expired block that is not swept yet keeps SUM positive
	// until the expiry sweep retires it. The sweep's expiry entry produces
	// the crossing, within minutes, which matches how expiry works.
	EventCreditBalanceDepleted = "credit.balance_depleted"
	// EventCreditBalanceRecovered fires on the <=0 → >0 crossing. It is not
	// kept for parity, since only one peer (Orb) has it. It is the
	// state-machine complement of depleted: without it, a consumer's
	// depleted state could never clear.
	EventCreditBalanceRecovered = "credit.balance_recovered"
	// EventCreditCommitRetired fires when a credit note takes back commit credit
	// (ADR-080). The payload carries customer_id, grant_id, currency,
	// funding_invoice_id, credit_note_id, retired_cents, refunded_gross_cents and
	// remaining_after_cents. It is enqueued in the credit-note coordinator's
	// transaction, so the event is stored exactly once, and only if the take-back
	// commits. Its name says "retired" for taken back: webhook endpoints store
	// event names in their list of events, so the name does not change.
	EventCreditCommitRetired = "credit.commit_retired"
	// EventUsageUnpriced reports, once an hour per account and mode, the
	// usage no price bills that arrived in the hours since the last report
	// (usage.UnpricedReporter). It carries domain.UnpricedUsageReport. It
	// repeats while that usage keeps coming and stops when a price takes it.
	EventUsageUnpriced = "usage.unpriced"
)

// KnownWebhookEventTypes is the emit catalog: every event type the engine
// dispatches, and nothing else. Endpoint create and update check
// subscriptions against it. Without the check, a subscription to a name
// Hardcount never sends (such as "invoice.payment_failed", which is
// payment.failed here) would match nothing and stay silent forever. Keep it
// in step with the constants above, the dashboard's EVENT_GROUPS picker
// (web-v2/src/pages/Webhooks.tsx) and docs/api/webhook-events.md.
// webhook_catalog_test.go and webhook_events_doc_test.go fail when they
// differ.
var KnownWebhookEventTypes = map[string]bool{
	EventInvoiceFinalized:               true,
	EventInvoicePaid:                    true,
	EventInvoiceVoided:                  true,
	EventInvoicePaymentRecorded:         true,
	EventPaymentSucceeded:               true,
	EventPaymentFailed:                  true,
	EventPaymentDuplicateCharge:         true,
	EventPaymentAmountMismatch:          true,
	EventPaymentCurrencyMismatch:        true,
	EventPaymentReceivedOnVoidedInvoice: true,
	EventPaymentDisputeOpened:           true,
	EventPaymentDisputeClosed:           true,
	EventPaymentRefundedInStripe:        true,
	EventPaymentMethodAttached:          true,
	EventPaymentMethodUpdated:           true,
	EventSubscriptionCreated:            true,
	EventSubscriptionCanceled:           true,
	EventCreditBalanceLow:               true,
	EventCreditBalanceDepleted:          true,
	EventCreditBalanceRecovered:         true,
	EventCreditCommitRetired:            true,
	EventUsageUnpriced:                  true,
}

// CreditBalanceReason says why a credit balance fell, on credit.balance_low
// and credit.balance_depleted. On depleted the writer that moves the balance
// states it. On low it is refund when a refund took credit back since the
// last check, otherwise usage when the customer sent usage, otherwise expiry,
// then adjustment, and usage when there is none
// (credit.PostgresStore.BalanceLowDataTx). A receiver that tops up automatically acts on usage
// only: never on refund, which is bought credit taken back because its money
// went back to the customer.
type CreditBalanceReason string

const (
	// CreditBalanceUsage: usage spent the credit. On depleted, an invoice
	// drew it.
	CreditBalanceUsage CreditBalanceReason = "usage"
	// CreditBalanceExpiry: a grant expired, including credit returned to a
	// grant already past its expiry, which nets as expiry.
	CreditBalanceExpiry CreditBalanceReason = "expiry"
	// CreditBalanceAdjustment: an operator adjusted the balance.
	CreditBalanceAdjustment CreditBalanceReason = "adjustment"
	// CreditBalanceRefund: a credit note took back credit a top-up bought:
	// a refund of unused credit, a refund made in Stripe, or a lost dispute.
	CreditBalanceRefund CreditBalanceReason = "refund"
)
