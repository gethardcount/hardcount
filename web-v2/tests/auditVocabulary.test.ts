// Guards the frontend half of the ADR-090 audit vocabulary contract.
//
// The backend's action wire-strings are frozen; AuditLog.tsx mirrors them. The
// mirror had drifted: every ADR-081 membership event and every dashboard auth
// event fell through describeAction's default arm and rendered as a raw dotted
// string ("member.joined sagar@example.com"), and member.removed — which strips
// a person's access and revokes their sessions — carried no destructive styling.
//
// AUDIT_ACTIONS holds every action the server writes; a Go test keeps it so
// (TestAuditFilterLists_HoldEveryValueTheCodeWrites).
import { test } from 'vitest'
import assert from 'node:assert/strict'
import type { AuditEntry } from '../src/lib/api.ts'
import {
  auditAmount,
  describeAction,
  resourceLink,
  HIGH_SEVERITY,
  MEDIUM_SEVERITY,
  AUDIT_ACTIONS,
  EARLIER_RELEASE_SUBSCRIPTION_ACTIONS,
  EARLIER_RELEASE_SUBSCRIPTION_UPDATES,
} from '../src/lib/auditVocabulary.ts'

function entry(over: Partial<AuditEntry> = {}): AuditEntry {
  return {
    id: 'hc_aud_1',
    actor_type: 'user',
    actor_id: 'hc_usr_1',
    action: 'update',
    resource_type: 'customer',
    resource_id: 'hc_cus_1',
    created_at: '2026-07-14T10:00:00Z',
    ...over,
  }
}

// Actions only earlier releases wrote: their rows still need words.
const EARLIER_RELEASE_ACTIONS = ['retry_tax', 'refund']

test('describeAction has a real case for every action the backend emits', () => {
  for (const action of [...AUDIT_ACTIONS, ...EARLIER_RELEASE_ACTIONS]) {
    const got = describeAction(entry({ action, resource_label: '' }))
    // The default arm echoes the wire string back. A dotted action surviving
    // into the UI is the exact regression this guards.
    assert.ok(
      !got.includes(action),
      `action "${action}" fell through to the default arm and rendered as "${got}"`,
    )
    assert.ok(got.length > 0, `action "${action}" rendered empty`)
  }
})

test('membership + auth events render as operator-readable copy, not dotted strings', () => {
  assert.equal(describeAction(entry({ action: 'member.joined', resource_type: 'user', resource_label: 'sam@acme.com' })),
    'Joined the team (sam@acme.com)')
  assert.equal(describeAction(entry({ action: 'member.joined', resource_type: 'user', resource_label: 'sam@acme.com', metadata: { via: 'command', new_account: true } })),
    'Added sam@acme.com on the server')
  assert.equal(describeAction(entry({ action: 'member.invited', resource_type: 'user', resource_label: 'sam@acme.com' })),
    'Invited sam@acme.com')
  assert.equal(describeAction(entry({ action: 'member.removed', resource_type: 'user', resource_label: '' })),
    'Removed a team member')
  assert.equal(describeAction(entry({ action: 'member.invite_revoked', resource_type: 'user', resource_label: '' })),
    'Revoked a team invitation')
  assert.equal(describeAction(entry({ action: 'login', resource_type: 'user' })), 'Signed in')
  assert.equal(describeAction(entry({ action: 'logout', resource_type: 'user' })), 'Signed out')
  // mode_changed's only discriminator is metadata.livemode.
  assert.equal(describeAction(entry({ action: 'mode_changed', resource_type: 'user', metadata: { livemode: true } })),
    'Switched to live mode')
  assert.equal(describeAction(entry({ action: 'mode_changed', resource_type: 'user', metadata: { livemode: false } })),
    'Switched to test mode')
})

test('member.removed carries destructive styling; a plain invite does not', () => {
  // It signs the member out of that workspace, as consequential as revoking an API key.
  assert.ok(HIGH_SEVERITY.has('member.removed'), 'member.removed must be high severity')
  assert.ok(MEDIUM_SEVERITY.has('member.invite_revoked'))
  assert.ok(!HIGH_SEVERITY.has('member.invited') && !MEDIUM_SEVERITY.has('member.invited'),
    'inviting someone is not a destructive act')
})

test("the two webhook resends use the button's word", () => {
  assert.equal(describeAction(entry({ resource_type: 'webhook_event', metadata: { action: 'replayed' } })), 'Resent a webhook event')
  assert.equal(describeAction(entry({ resource_type: 'webhook_delivery', metadata: { action: 'replayed_to_endpoint' } })), 'Resent a webhook delivery')
})

test('rows deep-link to their detail page', () => {
  assert.equal(resourceLink(entry({ resource_type: 'invoice', resource_id: 'hc_inv_1' })), '/invoices/hc_inv_1')
  assert.equal(resourceLink(entry({ resource_type: 'customer', resource_id: 'hc_cus_1' })), '/customers/hc_cus_1')
  // A subscription opens its customer's page, which shows the plan.
  assert.equal(resourceLink(entry({ resource_type: 'subscription', resource_id: 'hc_sub_1', metadata: { customer_id: 'hc_cus_1' } })), '/customers/hc_cus_1')
  assert.equal(resourceLink(entry({ resource_type: 'subscription', resource_id: 'hc_sub_1' })), null)
  // No detail route → no "View" link (rendering one lands on a blank page).
  assert.equal(resourceLink(entry({ resource_type: 'user', resource_id: 'hc_usr_1' })), null)
  // Empty resource_id is guarded even for a mapped type.
  assert.equal(resourceLink(entry({ resource_type: 'invoice', resource_id: '' })), null)
})

test('a payment-setup-link row names the action, not a generic "Updated <customer>"', () => {
  // Operator-driven send (paymentmethods.Handler). No recipient address is on
  // the row by design — customer PII must not enter the append-only log.
  assert.equal(
    describeAction(entry({
      resource_type: 'customer', action: 'update', resource_label: 'Acme Corp',
      metadata: { action: 'setup_link_sent', session_id: 'cs_1' },
    })),
    'Sent a payment-method setup link to Acme Corp',
  )
  // Engine-fired at finalize when no card is on file — a distinct cause.
  assert.equal(
    describeAction(entry({
      resource_type: 'customer', action: 'update', resource_label: 'Acme Corp',
      metadata: { action: 'setup_link_sent', trigger: 'finalize_no_pm', invoice_id: 'hc_inv_1' },
    })),
    'Emailed a payment-method setup link to Acme Corp (invoice finalized with no card on file)',
  )
})

test("a top-up's send reads as its link and its void as withdrawing it; an invoice keeps its words", () => {
  const topup = { resource_type: 'invoice', resource_label: '', metadata: { billing_reason: 'topup', customer_id: 'hc_cus_1' } }
  assert.equal(describeAction(entry({ ...topup, action: 'send' })), 'Emailed a top-up link')
  assert.equal(describeAction(entry({ ...topup, action: 'void' })), 'Withdrew a top-up')
  const invoice = { resource_type: 'invoice', resource_label: 'HC-000042', metadata: { customer_id: 'hc_cus_1' } }
  assert.equal(describeAction(entry({ ...invoice, action: 'send' })), 'Emailed HC-000042')
  assert.equal(describeAction(entry({ ...invoice, action: 'void' })), 'Voided HC-000042')
})

// The audit log printed every *_cents value with the workspace symbol, so a
// EUR invoice's total read "$". A row that records its currency is shown in
// it (credit rows record theirs since ADR-129); a row that records none is
// shown without a symbol rather than with a guessed one.
// A subscription row only an earlier release wrote reads as one label. A
// current update row keeps its own.
test('a subscription row only an earlier release wrote reads as one label', () => {
  const row = (action: string, metadata: Record<string, unknown>) =>
    describeAction(entry({ action, resource_type: 'subscription', resource_label: 'acme-pro', metadata }))
  for (const action of EARLIER_RELEASE_SUBSCRIPTION_ACTIONS) {
    assert.equal(row(action, { action: 'item_plan_changed', immediate: true }), 'Recorded in an earlier release for acme-pro')
  }
  for (const action of EARLIER_RELEASE_SUBSCRIPTION_UPDATES) {
    assert.equal(row('update', { action }), 'Recorded in an earlier release for acme-pro')
  }
  assert.equal(row('update', {}), 'Updated acme-pro')
})

test('audit amounts use the currency the row recorded, and no symbol when it recorded none', () => {
  assert.equal(auditAmount(2000, 'EUR'), '€20.00')
  assert.equal(auditAmount('0.0003', 'GBP'), '£0.000003')
  assert.equal(auditAmount(2000, undefined), '20.00')
  assert.equal(auditAmount('0.0003', ''), '0.000003')
})

// A subscription's label is its plan's name, so its rows must not read as if
// the plan itself was created or ended for everyone.
test('a customer starting or ending a plan does not read as the plan being created or ended', () => {
  const sub = { resource_type: 'subscription', resource_label: 'Acme Pro' }
  assert.equal(describeAction(entry({ ...sub, action: 'create' })), "Started a customer's plan: Acme Pro")
  assert.equal(describeAction(entry({ ...sub, action: 'cancel' })), "Ended a customer's plan: Acme Pro")
  assert.equal(describeAction(entry({ action: 'create', resource_type: 'plan', resource_label: 'Acme Pro' })), 'Created Acme Pro')
})
