import js from '@eslint/js'
import globals from 'globals'
import reactHooks from 'eslint-plugin-react-hooks'
import tseslint from 'typescript-eslint'
import { defineConfig, globalIgnores } from 'eslint/config'

// Every age and countdown takes its time from useNowFor, useNowResolver or
// wallClockNow, and not from Date.now() or new Date(). The first two give no
// time until the record has loaded, so that a page cannot show an age too early
// (src/lib/effectiveNow.ts). Where a bare date is right, such as in a date
// picker, turn the rule off for that line and say why.
const noWallClockNow = [
  'error',
  {
    selector: "CallExpression[callee.object.name='Date'][callee.property.name='now']",
    message:
      'Raw Date.now() ignores test clocks. Use useNowFor/useNowResolver (@/hooks/useNow) or wallClockNow() (@/lib/effectiveNow) for relative-time. For genuine wall-clock/calendar/infra use, add `// eslint-disable-next-line no-restricted-syntax -- <reason>`.',
  },
  {
    selector: "NewExpression[callee.name='Date'][arguments.length=0]",
    message:
      'Argless `new Date()` is wall-clock now. Use useNowFor/useNowResolver (@/hooks/useNow) or wallClockNow() (@/lib/effectiveNow) for relative-time. For calendar/date-picker/infra use, add `// eslint-disable-next-line no-restricted-syntax -- <reason>` (or keep it in lib/dates.ts).',
  },
]

// Use ScrollPane (components/ui/scroll-pane.tsx) for content that scrolls.
// macOS hides scrollbars, so a plain scrolling pane looks as if its content
// ended at the edge, and nobody notices that. ScrollPane shows a shadow there.
// Menus and dialogs are left out below.
const noRawScrollPane = {
  selector: "JSXAttribute[name.name='className'] Literal[value=/overflow-(y-)?(auto|scroll)/]",
  message:
    'A hand-rolled scroll pane gives no sign there is more content (macOS hides scrollbars until you scroll). Use <ScrollPane> from @/components/ui/scroll-pane, which fades the edge that has more. If this genuinely is a menu/vendored primitive, add `// eslint-disable-next-line no-restricted-syntax -- <reason>`.',
}

// Read an invoice's payment_status and amount_due_cents only through the
// helpers in src/lib (invoiceTerminal, statusLabels, status). What these two
// fields mean depends on the invoice's status: a voided invoice keeps its
// amount due and its last payment status. Shown as they are, it would look as
// if the customer still owed the money.
//
// The selectors find inv.field, inv['field'] and destructuring. Sending the
// field in an object is allowed.
const rawInvoiceMoneyMessage =
  'Read an invoice\'s payment_status or amount_due_cents through a helper in src/lib (invoiceTerminal: invoiceDueCents, invoiceRowAmount, invoiceCanCollect…; statusLabels: invoiceStatus, invoicePaymentChip). Raw, a voided or written-off invoice reads as owed.'
const noRawInvoiceMoneyRead = [
  "MemberExpression[property.name=/^(payment_status|amount_due_cents)$/]",
  "MemberExpression[computed=true][property.value=/^(payment_status|amount_due_cents)$/]",
  "ObjectPattern > Property[key.name=/^(payment_status|amount_due_cents)$/]",
].map(selector => ({ selector, message: rawInvoiceMoneyMessage }))

export default defineConfig([
  globalIgnores(['dist']),
  {
    files: ['**/*.{ts,tsx}'],
    extends: [
      js.configs.recommended,
      tseslint.configs.recommended,
      reactHooks.configs.flat.recommended,
    ],
    languageOptions: {
      ecmaVersion: 2020,
      globals: globals.browser,
    },
    rules: {
      'no-restricted-syntax': [...noWallClockNow, noRawScrollPane, ...noRawInvoiceMoneyRead],
    },
  },
  {
    // Menus and dialogs may scroll without ScrollPane. People expect a menu to
    // scroll, and the keyboard reaches the rest. A dialog scrolls as a whole,
    // with its close button, and the shadow would cover that.
    //
    // Never add Layout.tsx here. It holds every page, so a plain scrolling pane
    // in it would go unnoticed. Turn the rule off for a single line instead,
    // with the reason.
    files: [
      'src/components/ui/dropdown-menu.tsx',
      'src/components/ui/select.tsx',
      'src/components/ui/command.tsx',
      'src/components/ui/dialog.tsx',
      'src/components/ui/scroll-pane.tsx',
      'src/components/Combobox.tsx',
    ],
    rules: {
      'no-restricted-syntax': [...noWallClockNow, ...noRawInvoiceMoneyRead],
    },
  },
  {
    // src/lib has the helpers, which must read these fields.
    files: ['src/lib/**/*.{ts,tsx}'],
    rules: {
      'no-restricted-syntax': [...noWallClockNow, noRawScrollPane],
    },
  },
  {
    // These build on the plain date functions, and tests may use any.
    files: ['src/lib/dates.ts', 'src/components/ui/date-picker.tsx', '**/*.test.{ts,tsx}'],
    rules: {
      'no-restricted-syntax': 'off',
    },
  },
  {
    // The end-to-end tests run in Node. They use real dates, and Playwright's
    // use argument is not a React hook.
    files: ['e2e/**/*.ts', 'playwright.config.ts'],
    languageOptions: { globals: globals.node },
    rules: {
      'no-restricted-syntax': 'off',
      'react-hooks/rules-of-hooks': 'off',
    },
  },
])
