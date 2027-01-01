// The colors of a notice (components/Callout), by how urgent it is:
//
// - neutral: for information
// - amber: act soon
// - red: money is at risk, or something is stopped
//
// Each has its own colors for dark mode.

export type CalloutTone = 'neutral' | 'amber' | 'red'

export const CALLOUT_TONE_CLASSES: Record<CalloutTone, { box: string; icon: string }> = {
  neutral: {
    box: 'border-border bg-muted/40',
    icon: 'text-muted-foreground',
  },
  amber: {
    box: 'border-amber-300 bg-amber-50 dark:border-amber-500/30 dark:bg-amber-500/10',
    icon: 'text-amber-600 dark:text-amber-400',
  },
  red: {
    box: 'border-red-300 bg-red-50 dark:border-red-500/30 dark:bg-red-500/10',
    icon: 'text-red-600 dark:text-red-400',
  },
}

// toneForSeverity returns the color for the server's severity. An unknown one
// is neutral.
export function toneForSeverity(severity: string | undefined): CalloutTone {
  if (severity === 'critical') return 'red'
  if (severity === 'warning') return 'amber'
  return 'neutral'
}
