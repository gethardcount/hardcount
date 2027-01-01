import type { FieldValues, Path, UseFormReturn } from 'react-hook-form'
import { toast } from 'sonner'
import { ApiError } from './api'
import { errorToast, type ErrorToast } from './errorCopy'

/**
 * applyApiError shows a server's error in a form. If it names a field of this
 * form, the message goes to that field, which gets the focus. Any other error
 * is shown as a message (showApiError), so that it is never lost.
 *
 * fields has the names of the form's fields, or maps the server's names to
 * them if they differ.
 *
 * @example
 * applyApiError(form, err, ['external_id', 'display_name', 'email'])
 *
 * @example
 * applyApiError(form, err, {
 *   external_id: 'externalId',
 *   display_name: 'displayName',
 * })
 */
export function applyApiError<T extends FieldValues>(
  form: UseFormReturn<T>,
  err: unknown,
  fields: readonly string[] | Record<string, string>,
  opts?: { toastTitle?: string },
): void {
  if (!(err instanceof ApiError)) {
    showErrorToast(errorToast(err, opts?.toastTitle))
    return
  }

  const formField = resolveFormField(err.field, fields)
  if (formField) {
    form.setError(formField as Path<T>, {
      type: 'server',
      message: err.message,
    })
    form.setFocus(formField as Path<T>)
    return
  }

  showErrorToast(errorToast(err, opts?.toastTitle))
}

/**
 * showApiError shows the message for an action that failed. title says what
 * failed ("Couldn't attach meter"), and below it is a sentence from
 * lib/errorCopy. For a fault of the server there is a button to copy the ID,
 * for support. A 401 shows nothing, because the dashboard goes to the sign-in.
 *
 * Use it after every action, and never toast.error(err.message).
 */
export function showApiError(err: unknown, title: string): void {
  showErrorToast(errorToast(err, title))
}

function showErrorToast(t: ErrorToast): void {
  if (!t.show) return
  const copyId = t.copyId
  const show = t.tone === 'warning' ? toast.warning : toast.error
  show(t.title, {
    description: t.description,
    action: copyId
      ? {
          label: 'Copy ID',
          onClick: () => {
            void navigator.clipboard.writeText(copyId)
          },
        }
      : undefined,
  })
}

function resolveFormField(
  serverField: string | undefined,
  fields: readonly string[] | Record<string, string>,
): string | undefined {
  if (!serverField) return undefined
  if (Array.isArray(fields)) {
    return fields.includes(serverField) ? serverField : undefined
  }
  return (fields as Record<string, string>)[serverField]
}
