package main

import (
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/gethardcount/hardcount/internal/domain"
)

// registerQueueDepthGauges exports how much work is waiting, for the Grafana
// dashboard and the alerts. Each metric is one query when /metrics is read,
// and ends after 3s. If a query fails, the value is -1, because a 0 would look
// healthy.
func registerQueueDepthGauges(reg prometheus.Registerer, invoiceGrace time.Duration, count func(query string) (float64, error)) {
	auto := promauto.With(reg)
	register := func(name, help, query string, labels prometheus.Labels) {
		auto.NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help, ConstLabels: labels}, func() float64 {
			n, err := count(query)
			if err != nil {
				return -1
			}
			return n
		})
	}
	gauge := func(name, help, query string) { register(name, help, query, nil) }
	// byMode registers one gauge for live and one for test. query ends with a
	// condition on the livemode column, %t: the scrape's bypass transaction
	// sets no app.livemode, so each query names the mode.
	byMode := func(name, help, query string) {
		register(name, help, fmt.Sprintf(query, true), prometheus.Labels{"mode": "live"})
		register(name, help, fmt.Sprintf(query, false), prometheus.Labels{"mode": "test"})
	}
	// Subscriptions that are due for billing, by the same rule as
	// GetDueBilling. A billing run does all that are due, so on a busy day it
	// can take hours and look stuck. It is not stuck while this count falls
	// (ADR-006).
	//
	// A subscription is due once INVOICE_GRACE_PERIOD has passed after its
	// period (ADR-120). The age counts from then, so a long grace does not
	// raise the alert.
	//
	// One whose billing failed is counted only in
	// hardcount_billing_failing_subscriptions below (ADR-119). If a run fails
	// without saving that, as when the connection is lost, the subscription
	// stays here. Its ID is in the log line "bill subscription failed".
	failing := domain.SubscriptionBillingFailingSQL("s")
	dueHelp := "Subscriptions due for billing now whose billing is not failing. A subscription is due once INVOICE_GRACE_PERIOD has passed after its period end. Spikes on busy billing days and falls as the scheduler drains it. Subscriptions with a saved billing failure are in hardcount_billing_failing_subscriptions. -1 = metric query failed."
	ageHelp := "Seconds since the oldest due subscription whose billing is not failing became due (its period end plus INVOICE_GRACE_PERIOD); 0 when there is none. Alert when it exceeds 2x the billing interval: billing is behind, or a subscription's attempts are interrupted or hit connection errors on every tick. -1 = metric query failed."
	// dueBy is now() less the grace, in whole microseconds (Postgres's
	// timestamp resolution).
	dueBy := fmt.Sprintf("(now() - interval '%d microseconds')", invoiceGrace.Microseconds())
	due := ` FROM subscriptions s WHERE s.status = 'active' AND s.current_billing_period_end <= ` + dueBy + `
		AND NOT (` + failing + `) AND s.livemode = %t`
	byMode("hardcount_billing_due_subscriptions", dueHelp, `SELECT COUNT(*)`+due)
	byMode("hardcount_billing_oldest_due_age_seconds", ageHelp,
		`SELECT COALESCE(EXTRACT(EPOCH FROM `+dueBy+` - MIN(s.current_billing_period_end)), 0)`+due)
	// Subscriptions whose billing failed. Every billing run tries them again
	// (ADR-119).
	byMode("hardcount_billing_failing_subscriptions",
		"Subscriptions with a saved billing failure on the work they have due. Each billing run tries them again, and their invoice is not issued until one succeeds. Alert when it stays above 0. -1 = metric query failed.",
		`SELECT COUNT(*) FROM subscriptions s WHERE `+failing+` AND s.livemode = %t`)
	// Invoices waiting to be charged, by the same rule as
	// ListAutoChargePending. One without a card waits until the customer adds
	// one, so the count is normally above zero. If it stays above 5,000, such
	// invoices should be kept out of the queue (ADR-116).
	byMode("hardcount_auto_charge_queued_invoices",
		"Invoices the auto-charge sweep visits each tick, including usage invoices waiting for credit and card-less ones waiting for a payment method. Sustained > 5000 is the ADR-116 amendment trigger. For charges that keep failing, watch hardcount_auto_charge_retries_total{result=\"failed\"}. -1 = metric query failed.",
		`SELECT COUNT(*) FROM invoices i
			WHERE i.auto_charge_pending AND i.payment_status = 'pending' AND i.status = 'finalized'
			  AND i.livemode = %t`)
	gauge("hardcount_email_outbox_pending",
		"Emails waiting for the outbox dispatcher (status='pending'). -1 = metric query failed.",
		`SELECT COUNT(*) FROM email_outbox WHERE status = 'pending'`)
	gauge("hardcount_webhook_outbox_pending",
		"Outbound webhook events waiting for the outbox dispatcher (status='pending'). -1 = metric query failed.",
		`SELECT COUNT(*) FROM webhook_outbox WHERE status = 'pending'`)
	// Emails and webhook events that wait too long. Raise an alert on live
	// mode only. The age of an email counts from when it was due and not from
	// when it was queued, because one that is tried again can wait for days.
	byMode("hardcount_email_outbox_oldest_due_age_seconds",
		"Seconds the longest-waiting due email has been due (next_attempt_at passed) without a dispatcher taking it; 0 when none is due. Emails waiting out a retry are not due. Grows when the email_outbox role is stalled, or when more emails come due than it sends (about 20-30 a minute on one replica). -1 = metric query failed.",
		`SELECT COALESCE(EXTRACT(EPOCH FROM now() - MIN(next_attempt_at)), 0) FROM email_outbox
					WHERE status = 'pending' AND next_attempt_at <= now() AND livemode = %t`)
	byMode("hardcount_email_outbox_failing_emails",
		"Emails still pending after 3 or more tries and queued more than 30 minutes ago: their sends keep failing and they are retrying. Usually the SMTP relay refuses the sender or the credentials. Left alone they are dead-lettered after about 52 hours. -1 = metric query failed.",
		`SELECT COUNT(*) FROM email_outbox
					WHERE status = 'pending' AND attempts >= 3 AND created_at < now() - interval '30 minutes' AND livemode = %t`)
	// Its rows are marked dispatched in the transaction that writes the
	// event and its deliveries, before any POST, so a failing endpoint
	// never keeps a row pending here.
	byMode("hardcount_webhook_outbox_oldest_pending_age_seconds",
		"Seconds since the oldest pending webhook outbox row was queued; 0 when none is pending. A row stays pending until its event and deliveries are written, so this grows when the webhook_outbox role is stalled or those writes keep failing. A failing endpoint does not show here. -1 = metric query failed.",
		`SELECT COALESCE(EXTRACT(EPOCH FROM now() - MIN(created_at)), 0) FROM webhook_outbox
					WHERE status = 'pending' AND livemode = %t`)
	gauge("hardcount_creditnote_pending_tax_reversals",
		"Issued credit notes whose upstream tax reversal is owed against the invoice's recorded tax transaction (tax_reversal_pending), including notes waiting for their next try after a failed one. A note stays counted for an hour or more after a failed try; a count above zero for 24h is one the provider keeps refusing, or a steady stream of new ones: see the runbook page \"A credit note's tax reversal keeps failing\". A marked note whose invoice has no tax transaction yet waits on the invoice's tax commit and is not counted. -1 = metric query failed.",
		`SELECT COUNT(*) FROM credit_notes cn WHERE cn.tax_reversal_pending AND cn.status = 'issued' AND EXISTS (SELECT 1 FROM invoices i WHERE i.id = cn.invoice_id AND i.tenant_id = cn.tenant_id AND COALESCE(i.tax_transaction_id, '') <> '')`)
	gauge("hardcount_invoice_pending_tax_reversals",
		"Voided stripe_tax invoices with a committed upstream tax transaction and no confirmed reversal (tax_reversed_at IS NULL) — the invoice-side owed reversals the #310 sweep re-drives. Alert on age, not presence. -1 = metric query failed.",
		`SELECT COUNT(*) FROM invoices WHERE status = 'voided' AND tax_provider = 'stripe_tax' AND COALESCE(tax_transaction_id,'') <> '' AND tax_reversed_at IS NULL`)
}
