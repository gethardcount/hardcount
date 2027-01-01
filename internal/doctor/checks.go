// This file holds the doctor's checks.
//
// Before you add one, look for a row that is allowed to break it: rows from
// older versions, states that are meant, and values that are written a little
// later. A rule that the database enforces itself needs no check here, except
// where a comment says why.
//
// A check that compares a time with now() - interval waits that long for a
// worker, a retry or a late write. Keep the interval.

package doctor

import "github.com/gethardcount/hardcount/internal/domain"

// Checks are the checks that run, grouped by domain.
var Checks = []Check{
	{
		Name:   "invoice_total_identity",
		Domain: "invoices",
		Why:    "total must equal subtotal + tax - discount (the negative-clamp excluded); drift means a rated amount nobody computed",
		SQL:    `SELECT id, tenant_id, status, subtotal_cents, discount_cents, tax_amount_cents, total_amount_cents FROM invoices WHERE total_amount_cents <> subtotal_cents + tax_amount_cents - discount_cents AND NOT (total_amount_cents = 0 AND subtotal_cents + tax_amount_cents - discount_cents < 0)`,
	},
	{
		Name:   "invoice_lines_sum_to_subtotal",
		Domain: "invoices",
		Why:    "an issued invoice's lines must add up to its subtotal; a difference means the customer is asked for an amount the lines do not explain. Invoices with tax included in their prices are left out",
		// With tax included, an operator's invoice keeps the prices entered on
		// its lines and the net in its subtotal (billing.keepEnteredAmounts).
		SQL: `SELECT i.id, i.tenant_id, i.invoice_number, i.status, i.subtotal_cents, l.lines_cents
FROM invoices i
CROSS JOIN LATERAL (
  SELECT COALESCE(SUM(amount_cents), 0) AS lines_cents FROM invoice_line_items WHERE invoice_id = i.id) l
WHERE i.status <> 'draft' AND NOT i.tax_inclusive AND i.subtotal_cents <> l.lines_cents`,
	},
	{
		Name:   "invoice_due_conservation",
		Domain: "invoices",
		Why:    "an invoice's total is accounted for exactly once: amount_due = total - paid - credits_applied - the part of issued credit notes that reduced it (a note's total minus its refund/credit/out-of-band channels), and those three never exceed the total. Drift means money owed and money booked disagree. A row that is over its total was relieved twice (before 2026-10-12 a credit note issued after customer credits were applied clamped amount_due at zero and kept the credits); the customer is owed the excess as a manual credit grant",
		SQL:    `SELECT i.id, i.tenant_id, i.status, i.payment_status, i.total_amount_cents, i.amount_paid_cents, i.credits_applied_cents, COALESCE(cn.reduced, 0) AS credit_notes_reduced_cents, i.amount_due_cents FROM invoices i LEFT JOIN LATERAL (SELECT SUM(total_cents - refund_amount_cents - credit_amount_cents - out_of_band_amount_cents) AS reduced FROM credit_notes WHERE invoice_id = i.id AND status = 'issued') cn ON true WHERE i.amount_due_cents <> GREATEST(i.total_amount_cents - i.amount_paid_cents - i.credits_applied_cents - COALESCE(cn.reduced, 0), 0) OR i.amount_paid_cents + i.credits_applied_cents + COALESCE(cn.reduced, 0) > i.total_amount_cents`,
	},
	{
		Name:   "invoice_paid_settled_coherence",
		Domain: "invoices",
		Why:    "a paid/succeeded invoice must carry paid_at and zero due — the single settle writer stamps all three atomically",
		SQL:    `SELECT id, tenant_id, status, payment_status, paid_at, amount_due_cents, amount_paid_cents FROM invoices WHERE status = 'paid' AND payment_status = 'succeeded' AND (paid_at IS NULL OR amount_due_cents <> 0)`,
	},
	{
		Name:   "invoice_terminal_timestamp_coherence",
		Domain: "invoices",
		Why:    "voided=>voided_at, finalized=>issued_at, and uncollectible_at never on draft/finalized — the status machine stamps these in the same UPDATE",
		SQL:    `SELECT id, tenant_id, status, issued_at, voided_at, uncollectible_at FROM invoices WHERE (status = 'voided' AND voided_at IS NULL) OR (status = 'finalized' AND issued_at IS NULL) OR (uncollectible_at IS NOT NULL AND status IN ('draft','finalized'))`,
	},
	{
		Name:   "ledger_row_structural_bounds",
		Domain: "credit-ledger",
		Why:    "a credit block can never be over-consumed, and non-block rows carry no consumption",
		SQL: `SELECT id, tenant_id, customer_id, entry_type, amount_cents, consumed_cents, revoked_cents, grant_kind, invoice_id, created_at,
  CASE
    WHEN amount_cents > 0 AND consumed_cents > amount_cents THEN 'consumed exceeds block amount'
    WHEN amount_cents <= 0 AND consumed_cents <> 0 THEN 'consumed_cents set on non-block row'
    WHEN revoked_cents < 0 OR revoked_cents > consumed_cents THEN 'revoked_cents outside [0, consumed]'
    WHEN revoked_cents <> 0 AND grant_kind IS DISTINCT FROM 'commit' THEN 'revoked_cents on non-commit row'
    WHEN entry_type = 'grant' AND amount_cents <= 0 THEN 'non-positive grant'
    WHEN entry_type = 'usage' AND amount_cents >= 0 THEN 'non-negative usage'
    WHEN entry_type = 'expiry' AND amount_cents >= 0 THEN 'non-negative expiry'
    WHEN entry_type = 'usage' AND COALESCE(invoice_id, '') = '' THEN 'usage without invoice link'
    WHEN amount_cents = 0 THEN 'zero-amount entry'
  END AS violation
FROM customer_credit_ledger
WHERE (amount_cents > 0 AND consumed_cents > amount_cents)
   OR (amount_cents <= 0 AND consumed_cents <> 0)
   OR revoked_cents < 0 OR revoked_cents > consumed_cents
   OR (revoked_cents <> 0 AND grant_kind IS DISTINCT FROM 'commit')
   OR (entry_type = 'grant' AND amount_cents <= 0)
   OR (entry_type = 'usage' AND (amount_cents >= 0 OR COALESCE(invoice_id, '') = ''))
   OR (entry_type = 'expiry' AND amount_cents >= 0)
   OR amount_cents = 0;`,
	},
	{
		Name:   "balance_matches_block_capacity",
		Domain: "credit-ledger",
		Why:    "a customer's balance in a currency is what their credit blocks in that currency have left (ADR-129: a credit pays only in its own currency, so blocks in one cannot cover another). A balance above it is credit no invoice can draw; a balance below it is a block that still offers credit the ledger says is gone",
		// The two must always be equal. Whatever lowers the balance takes the
		// same amount from a grant in one transaction, and a voided invoice
		// gives both back. A grant that has expired but is not swept yet
		// counts on both sides.
		SQL: `SELECT tenant_id, customer_id, currency, balance_cents, block_remaining_cents
FROM (
  SELECT tenant_id, customer_id, currency,
         SUM(amount_cents) AS balance_cents,
         SUM(CASE WHEN amount_cents > 0 THEN amount_cents - consumed_cents ELSE 0 END) AS block_remaining_cents
  FROM customer_credit_ledger
  GROUP BY tenant_id, customer_id, currency) b
WHERE balance_cents <> block_remaining_cents`,
	},
	{
		Name:   "invoice_credits_match_ledger",
		Domain: "credit-ledger",
		Why:    "the credit an invoice says paid it is what the ledger says it drew. A difference means the customer's balance and the invoice disagree about the same money",
		// A void does not change credits_applied_cents, so the credit it gave
		// back is not counted. In versions before v0.13.0, a credit note on an
		// unpaid invoice took its credit back off the invoice. One on a paid
		// invoice did not, and only that one has a credit_amount_cents.
		SQL: `SELECT i.id, i.tenant_id, i.invoice_number, i.status, i.credits_applied_cents, l.drawn_cents
FROM invoices i
CROSS JOIN LATERAL (
  SELECT COALESCE(-SUM(e.amount_cents), 0) AS drawn_cents
  FROM customer_credit_ledger e
  LEFT JOIN credit_notes cn ON cn.id = e.source_credit_note_id
  WHERE e.tenant_id = i.tenant_id AND e.customer_id = i.customer_id AND e.invoice_id = i.id
    AND (e.entry_type = 'usage' OR cn.credit_amount_cents = 0)) l
WHERE i.credits_applied_cents <> l.drawn_cents`,
	},
	{
		Name:   "ledger_currency_matches_invoice",
		Domain: "credit-ledger",
		Why:    "a ledger row tied to an invoice (usage, a credit-note grant or a void reversal by invoice_id; a commit grant by source_invoice_id) carries that invoice's currency (ADR-129). A mismatch is credit that moved across currencies",
		SQL: `SELECT l.id, l.tenant_id, l.customer_id, l.entry_type, l.currency, i.id AS invoice_id, i.currency AS invoice_currency
FROM customer_credit_ledger l
JOIN invoices i ON i.id = COALESCE(l.invoice_id, l.source_invoice_id) AND i.tenant_id = l.tenant_id
WHERE l.currency <> UPPER(i.currency);`,
	},
	{
		Name:   "drained_block_currency_matches",
		Domain: "credit-ledger",
		Why:    "every block a drain names (metadata drained_blocks) has the draining entry's currency (ADR-129): the drain filters blocks by currency, so a mismatch is a block drained for another currency's invoice",
		SQL: `SELECT e.id, e.tenant_id, e.customer_id, e.entry_type, e.currency, b.id AS block_id, b.currency AS block_currency
FROM customer_credit_ledger e
CROSS JOIN LATERAL jsonb_array_elements(
  CASE WHEN jsonb_typeof(e.metadata->'drained_blocks') = 'array' THEN e.metadata->'drained_blocks' ELSE '[]'::jsonb END) AS d(value)
JOIN customer_credit_ledger b ON b.id = d.value->>'block_id' AND b.tenant_id = e.tenant_id
WHERE b.currency <> e.currency;`,
	},
	{
		Name:   "expired_grant_headroom_reopened",
		Domain: "credit-ledger",
		Why:    "an expired grant must stay fully consumed-or-expired; reopened headroom is money reappearing after expiry",
		SQL: `SELECT g.id, g.tenant_id, g.customer_id, g.amount_cents, g.consumed_cents,
       g.amount_cents - g.consumed_cents AS reopened_headroom_cents, g.expires_at,
       e.id AS expiry_entry_id, e.amount_cents AS expiry_amount_cents, e.created_at AS expired_at
FROM customer_credit_ledger g
JOIN customer_credit_ledger e
  ON e.tenant_id = g.tenant_id AND e.customer_id = g.customer_id
 AND e.entry_type = 'expiry' AND e.description = 'Expired grant ' || g.id
WHERE g.entry_type = 'grant' AND g.consumed_cents < g.amount_cents;`,
	},
	{
		Name:   "cn_total_identity",
		Domain: "credit-notes",
		Why:    "credit-note total must equal subtotal + tax",
		SQL:    `SELECT id, tenant_id, credit_note_number, status, subtotal_cents, tax_amount_cents, total_cents FROM credit_notes WHERE subtotal_cents + tax_amount_cents <> total_cents;`,
	},
	{
		Name:   "cn_lines_sum_to_gross_total",
		Domain: "credit-notes",
		Why:    "credit-note lines are GROSS and must sum to the note total",
		SQL:    `SELECT cn.id, cn.tenant_id, cn.credit_note_number, cn.status, cn.total_cents, COALESCE(SUM(li.amount_cents), 0) AS line_sum_cents, COUNT(li.id) AS line_count FROM credit_notes cn LEFT JOIN credit_note_line_items li ON li.credit_note_id = cn.id GROUP BY cn.id HAVING COALESCE(SUM(li.amount_cents), 0) <> cn.total_cents;`,
	},
	{
		Name:   "cn_allocation_split_all_or_nothing",
		Domain: "credit-notes",
		Why:    "an issued note's refund/out-of-band/credit/revoked split must exactly cover its total",
		SQL:    `SELECT id, tenant_id, credit_note_number, status, total_cents, refund_amount_cents, credit_amount_cents, out_of_band_amount_cents, revoked_credit_cents FROM credit_notes WHERE refund_amount_cents < 0 OR credit_amount_cents < 0 OR out_of_band_amount_cents < 0 OR (refund_amount_cents + credit_amount_cents + out_of_band_amount_cents) NOT IN (0, total_cents);`,
	},
	{
		Name:   "cn_credit_has_its_grant",
		Domain: "credit-notes",
		Why:    "an issued credit note that says it added credit to the customer's balance has a grant of that amount. Only releases before v0.13.0 wrote such notes, each with its grant; a row here is a customer who was promised credit and does not have it",
		SQL: `SELECT cn.id, cn.tenant_id, cn.credit_note_number, cn.credit_amount_cents, g.granted_cents
FROM credit_notes cn
CROSS JOIN LATERAL (
  SELECT COALESCE(SUM(amount_cents), 0) AS granted_cents FROM customer_credit_ledger
  WHERE tenant_id = cn.tenant_id AND source_credit_note_id = cn.id AND entry_type = 'grant') g
WHERE cn.status = 'issued' AND cn.credit_amount_cents > 0 AND cn.credit_amount_cents <> g.granted_cents`,
	},
	{
		Name:   "cn_status_timestamp_coherence",
		Domain: "credit-notes",
		Why:    "issued=>issued_at, voided=>voided_at on credit notes",
		SQL:    `SELECT id, tenant_id, credit_note_number, status, issued_at, voided_at, created_at, recorded_at FROM credit_notes WHERE (status = 'draft' AND (issued_at IS NOT NULL OR voided_at IS NOT NULL)) OR (status = 'issued' AND issued_at IS NULL) OR (status = 'voided' AND voided_at IS NULL) OR (issued_at IS NOT NULL AND voided_at IS NOT NULL AND recorded_at IS NOT NULL);`,
	},
	{
		Name:   "canceled_status_iff_canceled_at",
		Domain: "subscriptions",
		Why:    "canceled status and canceled_at imply each other",
		SQL:    `SELECT id, tenant_id, display_name, status, canceled_at, updated_at FROM subscriptions WHERE (status = 'canceled') <> (canceled_at IS NOT NULL);`,
	},
	{
		Name:   "cycle_invoice_unique_per_subscription_period",
		Domain: "invoices",
		Why:    "each closed billing period bills exactly once per subscription; a second live cycle invoice for the same period is a double charge (a manual invoice for the period is not a cycle invoice, #1331)",
		// The index idx_invoices_billing_period_dedup enforces this already,
		// but it can fail without an error. It can be missing after a restore,
		// dropped by a migration, or left invalid by a CREATE INDEX
		// CONCURRENTLY that failed. A change to its condition can also leave
		// some invoices out. Then only the duplicate rows show it.
		SQL: `SELECT i.id, i.tenant_id, i.subscription_id, i.billing_period_start, i.billing_period_end, i.status, i.total_amount_cents FROM invoices i WHERE i.subscription_id IS NOT NULL AND i.status <> 'voided' AND i.billing_reason IS DISTINCT FROM 'subscription_update' AND i.billing_reason IS DISTINCT FROM 'manual' AND EXISTS (SELECT 1 FROM invoices d WHERE d.tenant_id = i.tenant_id AND d.subscription_id = i.subscription_id AND d.billing_period_start = i.billing_period_start AND d.billing_period_end = i.billing_period_end AND d.status <> 'voided' AND d.billing_reason IS DISTINCT FROM 'subscription_update' AND d.billing_reason IS DISTINCT FROM 'manual' AND d.id <> i.id);`,
	},
	{
		Name:   "usage_billed_once_per_customer_meter_window",
		Domain: "invoices",
		Why:    "the same usage instant of one (customer, meter, price bucket) must sit on at most one live subscription invoice; a second is a double charge the header-exact check cannot see (an earlier release's spend-threshold invoice and its period's close, a rewound period re-billed, or a subscription recreated the same day re-billing its predecessor's usage)",
		// Two invoices must not bill the same usage of a customer (ADR-012,
		// ADR-115). This finds two that both have a line for a meter with
		// overlapping times:
		//
		//   - It compares by customer, not by subscription, because usage
		//     belongs to the customer. Two subscriptions for the same time
		//     would bill the same events.
		//   - The end of a line's time is not part of it, so one line may
		//     start where another ends.
		//   - Within one subscription it compares by price, not by meter,
		//     because each price counts its own events. In older versions an
		//     invoice for a spend threshold left out a price that takes the
		//     highest or last value. The invoice at the end of the period
		//     then billed that price for the whole period (ADR-066).
		//     Across two subscriptions, any overlap on the meter is wrong.
		//   - Two lines of one invoice are not compared.
		//   - A void invoice does not count, but one that was written off does
		//     (ADR-066).
		SQL: `SELECT a.invoice_id, a.tenant_id, i.subscription_id, a.meter_id, a.price_id, a.billing_period_start, a.billing_period_end, b.invoice_id AS other_invoice_id, j.subscription_id AS other_subscription_id
		        FROM invoice_line_items a
		        JOIN invoices i ON i.id = a.invoice_id
		        JOIN invoices j ON j.customer_id = i.customer_id AND j.tenant_id = i.tenant_id AND j.id <> i.id AND j.subscription_id IS NOT NULL
		        JOIN invoice_line_items b ON b.invoice_id = j.id AND b.meter_id = a.meter_id AND b.line_type = 'usage'
		         AND (j.subscription_id <> i.subscription_id OR b.price_id IS NOT DISTINCT FROM a.price_id)
		       WHERE a.line_type = 'usage' AND i.subscription_id IS NOT NULL
		         AND i.status <> 'voided' AND j.status <> 'voided'
		         AND a.billing_period_start IS NOT NULL AND b.billing_period_start IS NOT NULL
		         AND a.billing_period_start < b.billing_period_end AND b.billing_period_start < a.billing_period_end
		         AND i.id < j.id;`,
	},
	{
		Name:   "billing_period_never_inverted",
		Domain: "subscriptions",
		Why:    "a billing period can never strictly invert (start > end)",
		SQL:    `SELECT id, tenant_id, display_name, status, current_billing_period_start, current_billing_period_end FROM subscriptions WHERE current_billing_period_start IS NOT NULL AND current_billing_period_end IS NOT NULL AND current_billing_period_start > current_billing_period_end;`,
	},
	{
		Name:   "live_sub_cycle_stamps_complete",
		Domain: "subscriptions",
		Why:    "an active subscription needs started_at and a period with both ends: the billing run never bills one without a period",
		SQL:    `SELECT id, tenant_id, display_name, status, created_at, started_at, current_billing_period_start, current_billing_period_end FROM subscriptions WHERE status = 'active' AND (current_billing_period_start IS NULL OR current_billing_period_end IS NULL OR started_at IS NULL);`,
	},
	{
		Name:   "transport_outbox_dispatched_iff_dispatched_at",
		Domain: "transport",
		Why:    "outbox dispatched status and dispatched_at imply each other, both directions",
		SQL:    `SELECT 'webhook_outbox' AS src, id, tenant_id, status, attempts, dispatched_at, created_at, COALESCE(last_error,'') AS last_error FROM webhook_outbox WHERE (status = 'dispatched') <> (dispatched_at IS NOT NULL) UNION ALL SELECT 'email_outbox' AS src, id, tenant_id, status, attempts, dispatched_at, created_at, COALESCE(last_error,'') AS last_error FROM email_outbox WHERE (status = 'dispatched') <> (dispatched_at IS NOT NULL)`,
	},
	{
		Name:   "transport_outbox_pending_past_dlq_policy",
		Domain: "transport",
		Why:    "a pending outbox row at max attempts must not sit past-due for a day — the DLQ writer should have claimed it",
		SQL:    `SELECT 'webhook_outbox' AS src, id, tenant_id, event_type AS kind, attempts, next_attempt_at, created_at, COALESCE(last_error,'') AS last_error FROM webhook_outbox WHERE status = 'pending' AND attempts >= 15 AND next_attempt_at < now() - interval '24 hours' UNION ALL SELECT 'email_outbox' AS src, id, tenant_id, email_type AS kind, attempts, next_attempt_at, created_at, COALESCE(last_error,'') AS last_error FROM email_outbox WHERE status = 'pending' AND attempts >= 15 AND next_attempt_at < now() - interval '24 hours'`,
	},
	{
		Name:   "webhook_delivery_pending_past_give_up",
		Domain: "transport",
		Why:    "the retry worker marks failed a webhook delivery still pending 50 hours 36 minutes after it was created (the whole retry schedule plus a day), at the delivery's next claim. That claim can be a retry the schedule set, up to 24 hours later. One still pending 25 hours past that age was not claimed, or its mark never lands: the webhook_delivery job is stopped, paused or far behind, or the mark fails every time. The receiver may not have the event: fix the cause, then resend the delivery",
		// The first interval is deliveryGiveUpAfter in
		// internal/webhook/service.go. The second is extra time, because the
		// worker gives up only at the next retry, which can be a little over
		// 24 hours later. With less, a row would be reported while the worker
		// still has it. A test in internal/webhook checks both.
		SQL: `SELECT id, tenant_id, livemode, webhook_endpoint_id, webhook_event_id, attempt_count, next_retry_at, created_at, COALESCE(error_message, '') AS error_message FROM webhook_deliveries WHERE status = 'pending' AND created_at < now() - interval '50 hours 36 minutes' - interval '25 hours'`,
	},
	{
		Name:   "payment_methods_detached_but_still_default",
		Domain: "transport",
		Why:    "a detached card may never remain the default — that is the charge-a-removed-card hazard",
		SQL:    `SELECT id, tenant_id, livemode, customer_id, stripe_payment_method_id, card_last4, is_default, detached_at, updated_at FROM payment_methods WHERE detached_at IS NOT NULL AND is_default = true`,
	},
	{
		Name:   "cost_dashboard_token_plaintext_at_rest",
		Domain: "customers",
		Why:    "customers.cost_dashboard_token_hash must hold a SHA-256 blind index, never the credential itself; an hc_pcd_-prefixed value means some writer stored the raw public-dashboard token and a DB read yields a replayable URL (migration 0172)",
		SQL:    `SELECT id, tenant_id, livemode, external_id, cost_dashboard_token_hash, updated_at FROM customers WHERE cost_dashboard_token_hash IS NOT NULL AND (cost_dashboard_token_hash LIKE 'hc_%' OR length(cost_dashboard_token_hash) <> 64)`,
	},
	{
		Name:   "invoice_tax_calculated_never_committed",
		Domain: "invoices",
		Why:    "an issued stripe_tax invoice with a calculation but no committed transaction has not reported the sale to Stripe Tax, with or without tax on it — its tax commit keeps failing, and Hardcount stops retrying it when the Stripe Tax calculation expires (90 days after it was made)",
		SQL: `SELECT id, tenant_id, invoice_number, status, tax_amount_cents, tax_calculation_id, issued_at
		FROM invoices
		WHERE tax_provider = 'stripe_tax'
		  AND COALESCE(tax_calculation_id, '') <> ''
		  AND COALESCE(tax_transaction_id, '') = ''
		  AND status IN ('finalized','paid','voided','uncollectible')
		  AND (status <> 'voided' OR bill_to_snapshot IS NOT NULL)
		  AND updated_at < now() - interval '48 hours'`,
	},
	{
		Name:   "paid_commit_invoice_without_grant",
		Domain: "invoices",
		Why:    "a paid invoice with a commit line sold prepaid credit and must have its commit grant, so a row here is a bug: the customer paid and holds no credit for it. Give the customer the credit now with a grant by hand (POST /v1/credits/grant), and report the bug; the row stays listed, because a hand grant is not the commit grant of this invoice",
		SQL: `SELECT i.id, i.tenant_id, i.invoice_number, i.billing_reason, i.paid_at, li.commit_granted_cents
		FROM invoices i
		JOIN invoice_line_items li ON li.invoice_id = i.id AND li.commit_granted_cents IS NOT NULL
		WHERE i.status = 'paid'
		  AND NOT EXISTS (
		    SELECT 1 FROM customer_credit_ledger g
		    WHERE g.tenant_id = i.tenant_id AND g.source_invoice_id = i.id AND g.grant_kind = 'commit')`,
	},
	{
		Name:   "card_refunds_exceed_paid",
		Domain: "credit-notes",
		Why:    "an invoice's card refunds add up to more than the card paid: the card refunds of its credit notes not voided (failed ones too, since a retry may send them), plus the refunds made in Stripe of the same payment that moved or may move money and that no note holds. Either the customer was refunded twice, or a retry would refund them twice: compare the refunds of the payment in Stripe with the invoice's credit notes, and attach a refund made in Stripe to the note whose refund it replaced",
		SQL: `SELECT i.id, i.tenant_id, i.invoice_number, i.amount_paid_cents, c.notes_cents, c.stripe_cents
		FROM invoices i
		CROSS JOIN LATERAL (SELECT ` + domain.CardRefundsSQL("i", "NULL") + `) c
		WHERE COALESCE(i.stripe_payment_intent_id, '') <> ''
		  AND c.notes_cents + c.stripe_cents > i.amount_paid_cents`,
	},
}
