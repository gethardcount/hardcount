// The places where the dashboard depends on the server being able to send
// email: Forgot password, and the actions that email a customer. Each
// has two versions, email set up or not; both live here so a test covers each
// one.
//
// Dependency-free so the unit tests can load it.

import type { CalloutTone } from './calloutTone'

export interface EmailNotice {
  tone: CalloutTone
  title: string
  body: string
  // The off version carries a Details line for whoever runs Hardcount (env var
  // names live there, never in the sentence).
  operatorDetails: boolean
}

// What the Forgot password page shows after submit. not_configured means SMTP
// or the dashboard address is missing (user handler), so "can't send email"
// would be untrue when only the address is; the sentence says "reset links".
//
// The other version stays conditional on purpose: the reply is the same
// whether or not the address has an account, and whether or not the
// 3-per-hour cap skipped the send (internal/user/handler.go), so it can't be
// used to find out who has an account.
export function resetSentNotice(emailDelivery: string | undefined, email: string): EmailNotice {
  if (emailDelivery === 'not_configured') {
    return {
      tone: 'amber',
      title: 'Password reset email is off',
      body: "This server isn't set up to send reset links, so none was sent. Ask whoever runs Hardcount for a password link.",
      operatorDetails: true,
    }
  }
  return {
    tone: 'neutral',
    title: 'Check your email',
    body: `If an account exists for ${email}, a reset link is on its way. It works for 1 hour, and we send at most 3 an hour.`,
    operatorDetails: false,
  }
}

// The note under an email action that is disabled because the server has no
// SMTP.
export const EMAIL_OFF_NOTE = "Email isn't set up on this server."

// Disable an email action, with EMAIL_OFF_NOTE, while the server has no SMTP
// (whoami.smtp_configured); the send would answer 409 email_not_configured.
// Unknown (whoami loading) counts as available.
export function emailActionState(canSendEmail: boolean | undefined): { disabled: boolean; note?: string } {
  return canSendEmail === false ? { disabled: true, note: EMAIL_OFF_NOTE } : { disabled: false }
}
