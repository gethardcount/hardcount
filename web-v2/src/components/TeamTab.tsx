import { useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { Users } from 'lucide-react'
import { membersApi, type MemberView } from '@/lib/members'
import { formatDate } from '@/lib/api'
import { DOCS_BASE } from '@/lib/apiOrigin'
import { showApiError } from '@/lib/formErrors'
import { useAuth } from '@/contexts/AuthContext'
import { Card, CardContent } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { LoadError } from '@/components/LoadError'
import { Badge } from '@/components/ui/badge'
import { CardListSkeleton } from '@/components/ui/TableSkeleton'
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

// TeamTab is the Settings → Team surface: who can sign in to this
// workspace, and Remove. Minimal by design — no RBAC yet; every member has
// full access. Roles show as informational badges only.
export function TeamTab() {
  const { user } = useAuth()
  const queryClient = useQueryClient()
  const [removeTarget, setRemoveTarget] = useState<MemberView | null>(null)
  const [removing, setRemoving] = useState(false)

  const { data, isLoading, error, refetch } = useQuery({
    queryKey: ['members'],
    queryFn: () => membersApi.list(),
  })

  const members = data?.members ?? []

  const handleRemove = async () => {
    if (!removeTarget || removing) return
    setRemoving(true)
    try {
      await membersApi.removeMember(removeTarget.user_id)
      toast.success(`${removeTarget.email} removed from the workspace`)
      setRemoveTarget(null)
      queryClient.invalidateQueries({ queryKey: ['members'] })
    } catch (err) {
      showApiError(err, 'Failed to remove member')
    } finally {
      setRemoving(false)
    }
  }

  return (
    <div className="space-y-6">
      {error ? (
        <Card>
          <CardContent className="p-0">
            <LoadError what="team members" error={error} onRetry={() => refetch()} />
          </CardContent>
        </Card>
      ) : isLoading ? (
        <CardListSkeleton rows={2} />
      ) : (
        <Card>
          <CardContent className="px-6 py-5">
            <div className="flex items-center gap-2 mb-1">
              <Users size={15} className="text-muted-foreground" />
              <h3 className="text-sm font-medium text-foreground">
                Members <span className="text-muted-foreground font-normal">({members.length})</span>
              </h3>
            </div>
            <p className="text-xs text-muted-foreground mb-4">
              To add a person, run <code className="font-mono whitespace-nowrap">hardcount password-link --add EMAIL</code> on the server
              and send them the link it prints (<a href={`${DOCS_BASE}/ops/email-setup.md#add-a-person-to-the-team`} target="_blank" rel="noreferrer" className="text-primary underline-offset-2 hover:underline">with Docker Compose</a>).
              Every member has full access.
            </p>
            <div className="divide-y divide-border">
              {members.map(m => (
                <div key={m.user_id} className="flex items-center justify-between gap-3 py-3 first:pt-0 last:pb-0">
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <p className="text-sm text-foreground break-all">{m.email}</p>
                      {m.user_id === user?.user_id && <Badge variant="outline">You</Badge>}
                      <Badge variant="secondary">{m.role}</Badge>
                    </div>
                    <p className="text-xs text-muted-foreground mt-0.5">Joined {formatDate(m.joined_at)}</p>
                  </div>
                  {m.user_id !== user?.user_id && (
                    <Button
                      variant="outline"
                      size="sm"
                      className="text-destructive hover:text-destructive"
                      onClick={() => setRemoveTarget(m)}
                    >
                      Remove
                    </Button>
                  )}
                </div>
              ))}
            </div>
          </CardContent>
        </Card>
      )}

      <AlertDialog open={!!removeTarget} onOpenChange={(open) => { if (!open) setRemoveTarget(null) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Remove member</AlertDialogTitle>
            <AlertDialogDescription>
              {removeTarget
                ? `Remove ${removeTarget.email} from this workspace? They are signed out of it at once and can no longer sign in to it. API keys stay as they are: rotate any key they may have copied. You can add them back later.`
                : ''}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel onClick={() => setRemoveTarget(null)}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              onClick={handleRemove}
              disabled={removing}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {removing ? 'Removing…' : 'Remove member'}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
