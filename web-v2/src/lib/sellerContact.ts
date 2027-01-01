// Whom to contact, for pages that a customer sees. Customers know the company
// that they pay, and not Hardcount.

export interface SellerBranding {
  company_name?: string
  company_email?: string
  support_url?: string
}

export interface SellerContact {
  // The company's name, or a general word without one.
  name: string
  // The support page or, without one, the company's email. Undefined if neither
  // is set.
  href?: string
}

export const UNNAMED_SELLER = 'the company that sent you this link'

export function sellerContact(branding: SellerBranding | undefined | null): SellerContact {
  const name = branding?.company_name?.trim() || UNNAMED_SELLER
  const url = branding?.support_url?.trim()
  if (url) return { name, href: url }
  const email = branding?.company_email?.trim()
  if (email) return { name, href: `mailto:${email}` }
  return { name }
}
