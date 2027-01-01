import { Activity, Shield, type LucideIcon } from 'lucide-react'
import type { APIKeyKeyType } from '@/lib/gen/schemas/aPIKeyKeyType'

/** The key types, in the order of the create dialog. */
export const KEY_TYPES: readonly { value: APIKeyKeyType; label: string; noun: string; hint: string; icon: LucideIcon }[] = [
  { value: 'secret', label: 'Secret', noun: 'secret key', hint: 'Full access. Keep it on your server.', icon: Shield },
  { value: 'ingest', label: 'Usage only', noun: 'usage-only key', hint: 'Can only send usage events, read live credit balances and ask whether to serve a customer. Use it in LiteLLM or another gateway.', icon: Activity },
]

/**
 * The name of a key type in the list. An unknown one is shown as the server
 * sent it.
 */
export function keyTypeLabel(type: string): string {
  return KEY_TYPES.find(t => t.value === type)?.label ?? type
}

/** The name of a key type inside a sentence, such as "a new usage-only key". */
export function keyTypeNoun(type: string): string {
  return KEY_TYPES.find(t => t.value === type)?.noun ?? `${type} key`
}
