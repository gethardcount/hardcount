// Keeps "there is no profile" apart from "we could not find out". Without a
// profile, the page offers an empty form. Saving that over a profile that does
// exist would clear the tax ID and change the tax of later invoices.

// profileOrAbsent returns null only after a 404, which means that there is
// none. It throws every other error.
export async function profileOrAbsent<T>(
  fetchProfile: () => Promise<T>,
  isNotFound: (err: unknown) => boolean,
): Promise<T | null> {
  try {
    return await fetchProfile()
  } catch (err) {
    if (isNotFound(err)) return null
    throw err
  }
}

export type BillingProfileCard = 'profile' | 'absent' | 'loading' | 'error'

// billingProfileCard chooses what the card shows. Only 'profile' and 'absent'
// have a button. An error counts more than older data, because after a save
// that is out of date.
export function billingProfileCard(q: { data: unknown; isError: boolean }): BillingProfileCard {
  if (q.isError) return 'error'
  if (q.data === undefined) return 'loading'
  return q.data === null ? 'absent' : 'profile'
}
