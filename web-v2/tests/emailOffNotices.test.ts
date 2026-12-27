// Forgot password has two versions: email set up or not. The off version
// must never promise an email; the on version must not show a warning.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { emailActionState, resetSentNotice } from '../src/lib/emailOffNotices.ts'

test('reset with email off: says none was sent, Details for the operator', () => {
  const n = resetSentNotice('not_configured', 'a@b.co')
  assert.equal(n.tone, 'amber')
  assert.equal(n.title, 'Password reset email is off')
  assert.match(n.body, /none was sent\. Ask whoever runs Hardcount for a password link/)
  assert.doesNotMatch(n.body, /a@b\.co|on its way|SMTP/)
  assert.equal(n.operatorDetails, true)
})

test('reset with email on: conditional, names the address, the 1-hour life and the 3-an-hour cap', () => {
  const n = resetSentNotice('ok', 'a@b.co')
  assert.equal(n.tone, 'neutral')
  assert.equal(n.title, 'Check your email')
  assert.match(n.body, /^If an account exists for a@b\.co, a reset link is on its way\./)
  assert.match(n.body, /1 hour/)
  assert.match(n.body, /at most 3 an hour/)
  assert.equal(n.operatorDetails, false)
})

test('reset with an older server that sends no email_delivery reads as sent', () => {
  assert.equal(resetSentNotice(undefined, 'x@y.z').title, 'Check your email')
})

test('an email action is disabled, with the reason, while email is off', () => {
  assert.deepEqual(emailActionState(false), { disabled: true, note: "Email isn't set up on this server." })
  assert.deepEqual(emailActionState(true), { disabled: false })
  assert.deepEqual(emailActionState(undefined), { disabled: false })
})
