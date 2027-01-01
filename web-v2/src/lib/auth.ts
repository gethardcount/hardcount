// Signing in to the dashboard, with email and password (ADR-011). The server
// sets a cookie that JavaScript cannot read, and the browser sends it with each
// request. The password is never stored. API keys cannot sign in here.

import { apiRequest } from './api'

export interface SessionInfo {
  tenant_id: string
  // user_id for someone who is signed in, key_id for an API key. Never both.
  user_id?: string
  key_id?: string
  key_type?: string
  email?: string
  livemode: boolean
  // False if the server has no SMTP, and then sends no email at all.
  smtp_configured?: boolean
}

export interface LoginResponse {
  user_id: string
  tenant_id: string
  email: string
  livemode: boolean
  expires_at: string
}

export const authApi = {
  // Checks the email and password and sets the cookie.
  login: (email: string, password: string) =>
    apiRequest<LoginResponse>('POST', '/auth/login', { email, password }),

  // Ends the session on the server and removes the cookie.
  logout: () => apiRequest<void>('POST', '/auth/logout'),

  // Returns who is signed in. Throws a 401 if nobody is, or the session has
  // ended.
  whoami: () => apiRequest<SessionInfo>('GET', '/whoami'),

  // Sends a link to set a new password. It never says whether the address is
  // known. email_delivery is about the server: 'not_configured' means that it
  // cannot send such an email.
  requestPasswordReset: (email: string) =>
    apiRequest<{ message: string; email_delivery?: 'ok' | 'not_configured' }>('POST', '/auth/password-reset/request', { email }),

  // Sets the new password. The token is from the link in the email and works
  // once.
  confirmPasswordReset: (token: string, password: string) =>
    apiRequest<{ message: string }>('POST', '/auth/password-reset/confirm', { token, password }),

  // Checks a token without using it, so that the page can say at once that a
  // link no longer works. Throws a 422 if it does not.
  checkPasswordResetToken: (token: string) =>
    apiRequest<{ valid: boolean }>('GET', `/auth/password-reset/check?token=${encodeURIComponent(token)}`),

  // Changes the mode of the session. Every later request is in the new mode.
  setMode: (livemode: boolean) =>
    apiRequest<{ livemode: boolean }>('POST', '/auth/mode', { livemode }),
}
