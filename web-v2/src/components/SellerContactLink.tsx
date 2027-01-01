import type { SellerContact } from '@/lib/sellerContact'

// SellerContactLink names the company on a page that customers see. It links to
// the support page or email if the account has one.
export function SellerContactLink({ contact }: { contact: SellerContact }) {
  if (!contact.href) return <>{contact.name}</>
  const external = !contact.href.startsWith('mailto:')
  return (
    <a
      href={contact.href}
      className="underline underline-offset-2 text-foreground hover:text-primary"
      {...(external ? { target: '_blank', rel: 'noopener noreferrer' } : {})}
    >
      {contact.name}
    </a>
  )
}
