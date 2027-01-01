// Package billing turns usage into invoices. It closes billing periods, prices
// their usage, writes the invoices and collects them, and runs the hourly
// billing job. It also computes previews, live balances and tax.
package billing
