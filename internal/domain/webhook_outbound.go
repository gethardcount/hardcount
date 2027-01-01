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
	// SecondarySecret is the old signing key after a rotation with a grace
	// period, and SecondarySecretExpiresAt is 72 hours later. Until then
	// events are signed with both keys (two v1= entries in
	// Hardcount-Signature), so receivers have time to change theirs. After
	// that the fields are ignored.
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
	// ReplayOfEventID is set when an operator sent an earlier event again with
	// "Replay". It is always the original's ID, also when they replayed a
	// replay, so the original and its replays make one timeline.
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
	// EndpointURL and EndpointDescription name the receiver in a list of
	// deliveries. Only that list's query fills them. It finds a deleted
	// endpoint too, because deleting keeps the row.
	EndpointURL         string `json:"endpoint_url,omitempty"`
	EndpointDescription string `json:"endpoint_description,omitempty"`
	// EventType and EventReplayOfID say what each delivery in an endpoint's
	// list was about. Only that list's query fills them.
	EventType       string `json:"event_type,omitempty"`
	EventReplayOfID string `json:"event_replay_of_id,omitempty"`
}

// Well-known event types emitted by Hardcount.
const (
	EventInvoiceFinalized = "invoice.finalized"
	EventInvoicePaid      = "invoice.paid"
	EventInvoiceVoided    = "invoice.voided"
	// EventInvoicePaymentRecorded is sent when an operator records a payment
	// made outside Hardcount. invoice.paid is sent as well, as for every paid
	// invoice.
	EventInvoicePaymentRecorded = "invoice.payment_recorded"
	EventPaymentSucceeded       = "payment.succeeded"
	EventPaymentFailed          = "payment.failed"
	// EventPaymentMethodAttached is sent when a customer saves a card on
	// Stripe's setup page (setup_intent.succeeded) and that changes what is
	// stored. Their waiting invoices can now be charged. Data: the card
	// (PaymentMethodView) and stripe_payment_method_id.
	EventPaymentMethodAttached = "payment_method.attached"
	// EventPaymentMethodUpdated is sent when a payment page saves or changes
	// the customer's card. Data: the card (PaymentMethodView) and
	// stripe_customer_id.
	EventPaymentMethodUpdated = "payment_method.updated"
	// EventPaymentDuplicateCharge is sent when a second payment succeeds on an
	// invoice that is paid, as from two devices. The customer has paid twice.
	// Nothing refunds it until the operator does (ADR-068).
	EventPaymentDuplicateCharge = "payment.duplicate_charge"
	// EventPaymentAmountMismatch is sent when a payment differs from the
	// amount due. payment.SettleSucceeded says when that can happen. Nothing
	// is corrected; the operator decides (ADR-068).
	EventPaymentAmountMismatch = "payment.amount_mismatch"
	// EventPaymentCurrencyMismatch is sent when Stripe says that a payment was
	// in another currency than the invoice. Hardcount charges in the
	// invoice's, so the invoice was changed or the charge was made elsewhere.
	// Only the webhook can notice it. Nothing is corrected (ADR-100).
	EventPaymentCurrencyMismatch = "payment.currency_mismatch"
	// EventPaymentReceivedOnVoidedInvoice is sent when a payment comes in for
	// a void invoice, or another that cannot be paid. The payment page could
	// not be closed in time. The customer must get the money back.
	EventPaymentReceivedOnVoidedInvoice = "payment.received_on_voided_invoice"
	// EventPaymentDisputeOpened is sent once for each dispute, when Hardcount
	// first records it, in the same transaction. The invoice stays paid and no
	// money moves.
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
	// credit.balance_depleted and credit.balance_recovered are sent when a
	// customer's balance in one currency crosses zero (ADR-078, ADR-129).
	// Every write of the ledger compares the balance before and after, and
	// queues the event in its own transaction. Writes for one customer wait
	// for each other, so the events are in order.

	// EventCreditBalanceLow is sent when what the customer has left, less the
	// usage not invoiced yet, falls under the tenant's level
	// (tenant_settings.credit_balance_low_threshold_cents). It is sent once
	// each time that happens, and never without a level. gate.Warner checks
	// once a minute. The level applies to each currency in its own units.
	EventCreditBalanceLow = "credit.balance_low"
	// EventCreditBalanceDepleted is sent when the balance falls to zero or
	// below. It comes late for credit that expires: the balance has it until
	// the next run writes it off, some minutes later.
	EventCreditBalanceDepleted = "credit.balance_depleted"
	// EventCreditBalanceRecovered is sent when the balance rises above zero
	// again, so that a receiver knows that depleted is over.
	EventCreditBalanceRecovered = "credit.balance_recovered"
	// EventCreditRevoked is sent when a credit note takes back credit that a
	// top-up bought (ADR-080). It is queued in the transaction that does it.
	EventCreditRevoked = "credit.revoked"
	// EventUsageUnpriced reports usage that no price bills, once an hour for
	// each account and mode (usage.UnpricedReporter). It is sent again while
	// such usage comes in, and stops when a price bills it.
	EventUsageUnpriced = "usage.unpriced"
)

// KnownWebhookEventTypes has every event type Hardcount sends. An endpoint can
// subscribe only to these: a subscription to a wrong name, such as
// "invoice.payment_failed", would never get anything. Change it together with
// the constants above, EVENT_GROUPS in web-v2/src/pages/Webhooks.tsx and
// docs/api/webhook-events.md; tests compare them.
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
	EventCreditRevoked:                  true,
	EventUsageUnpriced:                  true,
}

// CreditBalanceReason says why a balance fell, on credit.balance_low and
// credit.balance_depleted. On depleted it is what the write did. On low it is
// the first that happened since the last check, in this order: a refund,
// usage, an expiry, an adjustment; and usage when there was none
// (credit.PostgresStore.BalanceLowDataTx).
//
// A receiver that buys credit by itself should act on usage only. After a
// refund it must not, because the customer has just got that money back.
type CreditBalanceReason string

const (
	// CreditBalanceUsage: usage used the credit. On depleted, an invoice did.
	CreditBalanceUsage CreditBalanceReason = "usage"
	// CreditBalanceExpiry: a grant expired, or credit was returned to one that
	// had.
	CreditBalanceExpiry CreditBalanceReason = "expiry"
	// CreditBalanceAdjustment: an operator adjusted the balance.
	CreditBalanceAdjustment CreditBalanceReason = "adjustment"
	// CreditBalanceRefund: a credit note took back credit that a top-up
	// bought, for a refund or a lost dispute.
	CreditBalanceRefund CreditBalanceReason = "refund"
)
