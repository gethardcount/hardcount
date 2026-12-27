package api

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/gethardcount/hardcount/internal/platform/wired"
)

// The server does not start when a part is missing. Each part here fails
// without a word while the server runs: a refund or a dispute made in Stripe
// is not recorded, a webhook event is not queued, an audit row is not
// written.
func TestServer_DoesNotStartWithAPartMissing(t *testing.T) {
	for _, part := range []string{
		"payment.Stripe.refundUpdater",
		"payment.Stripe.externalRefunds",
		"payment.Stripe.disputes",
		"payment.Stripe.anomalies",
		"payment.Stripe.audit",
		"invoice.PostgresStore.outbox",
		"creditnote.Service.audit",
		"customer.Handler.auditLogger",
		"api.hostedInvoiceStripeAdapter.audit",
		"tenant.BootstrapDeps.Audit",
		"billing.Engine.taxProviders",
	} {
		t.Run(part, func(t *testing.T) {
			s := newTestServer()
			if !emptyPart(reflect.ValueOf(s), part, map[any]bool{}) {
				t.Fatalf("the server leads to no %s: was it renamed?", part)
			}
			defer func() {
				if msg := fmt.Sprint(recover()); !strings.Contains(msg, part) {
					t.Errorf("wired.Must: %s; want a panic that names %s", msg, part)
				}
			}()
			wired.Must(s)
		})
	}
}

// emptyPart sets the first field called name that v leads to, such as
// payment.Stripe.disputes, to nil. It reports whether it found one.
func emptyPart(v reflect.Value, name string, seen map[any]bool) bool {
	for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return false
		}
		if v.Kind() == reflect.Pointer {
			key := [2]any{v.Pointer(), v.Type()}
			if seen[key] {
				return false
			}
			seen[key] = true
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct || !strings.Contains(v.Type().PkgPath(), "gethardcount/hardcount") {
		return false
	}
	for i := range v.NumField() {
		f := v.Field(i)
		if v.Type().String()+"."+v.Type().Field(i).Name == name && f.CanAddr() {
			reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().SetZero()
			return true
		}
		if emptyPart(f, name, seen) {
			return true
		}
	}
	return false
}
