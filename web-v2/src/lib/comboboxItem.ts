// How an option becomes an item of cmdk, which draws the list, and how it is
// searched.
interface PickerOption {
  value: string
  label: string
  keywords?: string[]
}

/**
 * comboboxItem returns the value and keywords of an item.
 *
 * The value is the option's own, in quotes. It must be different for each
 * item, because cmdk marks all items with the same value, and Enter takes the
 * first. So do not use the label, which two customers can share. The quotes
 * are for an empty value, such as "Use account default", which cmdk would
 * never mark.
 *
 * keywords has the label, the value and the option's own keywords. Only these
 * are searched.
 */
export function comboboxItem(option: PickerOption): { value: string; keywords: string[] } {
  return {
    value: JSON.stringify(option.value),
    keywords: [option.label, option.value, ...(option.keywords ?? [])],
  }
}

/**
 * comboboxFilter returns 1 if the text is in the keywords, and otherwise 0.
 * Capitals make no difference.
 */
export function comboboxFilter(_value: string, search: string, keywords?: string[]): number {
  const haystack = (keywords ?? []).join(' ').toLowerCase()
  return haystack.includes(search.toLowerCase()) ? 1 : 0
}
