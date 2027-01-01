// What the dashboard says where the server has to send an email: after Forgot
// password and at the buttons that email a customer. Each has a text for a
// server without email.
//
// It imports nothing else, so that it can be tested alone.

import type { CalloutTone } from './calloutTone'

export interface EmailNotice {
  tone: CalloutTone
  title: string
  body: string
  // Whether to add Details for the person who runs the server. Names of
  // settings belong there and not in the sentence.
  operatorDetails: boolean
}

// resetSentNotice is the text after Forgot password. 'not_configured' means
// that SMTP or the dashboard's address is missing. So say "reset links" and not
// "email", because email may work.
//
// Otherwise it says only that a link was sent if the address is known. The
// server gives the same answer in every case, or anyone could find out who has
// an account.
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

// The text under a button that is disabled because the server has no SMTP.
export const EMAIL_OFF_NOTE = "Email isn't set up on this server."

// emailActionState disables a button while the server has no SMTP, because
// sending would give a 409 (email_not_configured). While that is not known, the
// button works.
export function emailActionState(canSendEmail: boolean | undefined): { disabled: boolean; note?: string } {
  return canSendEmail === false ? { disabled: true, note: EMAIL_OFF_NOTE } : { disabled: false }
}
