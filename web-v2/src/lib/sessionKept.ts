// Explains a sign-in that works on the server but not in the browser. In
// production the cookie is marked Secure, and over plain HTTP a browser does
// not keep it, except on localhost. Without this, the sign-in page would just
// open again and say nothing.

export class SessionNotKeptError extends Error {
  constructor() {
    super('session not kept')
    this.name = 'SessionNotKeptError'
  }
}

// confirmSessionKept asks the server who is signed in, right after the sign-in.
// Only a 401 means that the cookie was not kept. After any other error the
// sign-in still counts.
export async function confirmSessionKept(
  whoami: () => Promise<unknown>,
  isUnauthorized: (err: unknown) => boolean,
): Promise<void> {
  try {
    await whoami()
  } catch (err) {
    if (isUnauthorized(err)) throw new SessionNotKeptError()
  }
}

// For a page that has neither HTTPS nor localhost. There, the browser leaves
// out the Sec-Fetch-Site header, so the server refuses the request with a 403.
// If it did not, the browser would still not keep the cookie.
export const plainHTTPSignInMessage =
  'Sign-in does not work at this address because it is plain HTTP. Open the dashboard over HTTPS, or at http://localhost on the server.'

// secureContext is window.isSecureContext, which is true for HTTPS and for
// localhost.
export function sessionNotKeptMessage(secureContext: boolean): string {
  if (!secureContext) return plainHTTPSignInMessage
  return 'Your password is correct, but this browser did not keep you signed in. Check that cookies are allowed for this site.'
}

// signInRefusedMessage explains a 403 at the sign-in. Over plain HTTP that is
// the reason. Otherwise it is something else, so show the server's message.
export function signInRefusedMessage(secureContext: boolean, serverMessage: string): string {
  return secureContext ? serverMessage : plainHTTPSignInMessage
}
