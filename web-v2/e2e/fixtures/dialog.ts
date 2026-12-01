import { expect, type Locator, type Page } from '@playwright/test'

// openedDialog is the dialog once it has taken focus. A dialog moves focus to
// its first field once, just before it is first drawn. A person cannot type
// before that; a test can, and the move then takes what it types next to the
// first field.
export async function openedDialog(page: Page, name: string | RegExp, role: 'dialog' | 'alertdialog' = 'dialog'): Promise<Locator> {
  const dialog = page.getByRole(role, { name })
  await expect(dialog.locator(':focus'), 'the dialog has taken focus').toHaveCount(1)
  return dialog
}
