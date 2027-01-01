// The address of the API, for what an operator copies, such as the webhook's
// address for Stripe. VITE_API_URL is for development, where the API has
// another port. In production the API has the address of the dashboard.
export const API_ORIGIN = import.meta.env.VITE_API_URL || window.location.origin

// The guides on GitHub.
export const DOCS_BASE = 'https://github.com/gethardcount/hardcount/blob/main/docs'
