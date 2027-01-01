import { useEffect } from 'react'
import { useBlocker } from 'react-router-dom'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog'

// How many forms on screen have unsaved changes. The mode switch needs it: it
// builds the page anew without going to another, so the router does not see it.
let dirtyGuards = 0

/** True while a page form on screen has unsaved changes. */
export function hasUnsavedChanges(): boolean {
  return dirtyGuards > 0
}

/**
 * Asks "Discard changes?" before the operator leaves a page with unsaved
 * changes. For a reload or a closed tab, the browser asks. Use it for forms on
 * a page, not in a dialog.
 *
 * It does not ask when only the query changes, such as a tab of Settings,
 * because the page stays. It does not ask on the way to sign-in either: the
 * form could no longer be saved.
 */
export function UnsavedChangesGuard({ dirty }: { dirty: boolean }) {
  const blocker = useBlocker(({ currentLocation, nextLocation }) =>
    dirty
    && nextLocation.pathname !== currentLocation.pathname
    && nextLocation.pathname !== '/login')

  useEffect(() => {
    if (!dirty) return
    dirtyGuards++
    const onBeforeUnload = (e: BeforeUnloadEvent) => { e.preventDefault(); e.returnValue = '' }
    window.addEventListener('beforeunload', onBeforeUnload)
    return () => {
      dirtyGuards--
      window.removeEventListener('beforeunload', onBeforeUnload)
    }
  }, [dirty])

  return (
    <DiscardChangesDialog
      open={blocker.state === 'blocked'}
      onKeep={() => blocker.reset?.()}
      onDiscard={() => blocker.proceed?.()}
    />
  )
}

/** The question, for the guard and for the mode switch. */
export function DiscardChangesDialog({ open, onKeep, onDiscard, why = 'If you leave now, they are lost.' }: {
  open: boolean
  onKeep: () => void
  onDiscard: () => void
  why?: string
}) {
  return (
    <AlertDialog open={open} onOpenChange={o => { if (!o) onKeep() }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>Discard changes?</AlertDialogTitle>
          <AlertDialogDescription>
            You have unsaved changes on this page. {why}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Keep editing</AlertDialogCancel>
          <AlertDialogAction onClick={onDiscard}>Discard changes</AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )
}
