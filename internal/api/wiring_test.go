package api

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// The server does not start when a part is missing. Without this, some of
// these parts would fail only when a rare event arrives, such as a dispute.
// Others would skip the work without a word: no audit row, no webhook event.
func TestServer_DoesNotStartWithAPartMissing(t *testing.T) {
	for _, part := range []string{
		"payment.Stripe.refundUpdater",
		"payment.Stripe.externalRefunds",
		"payment.Stripe.disputes",
		"payment.Stripe.anomalies",
		"payment.Stripe.auditLogger",
		"invoice.PostgresStore.outbox",
		"creditnote.Service.auditLogger",
		"customer.Handler.auditLogger",
		"payment.PaymentPage.auditLogger",
		"tenant.BootstrapDeps.AuditLogger",
		"billing.Engine.taxProviders",
		"customer.Handler.purchases",
		"customer.Handler.purchaseLimit",
		"paymentmethods.Handler.customers",
		"paymentmethods.Handler.emailer",
	} {
		t.Run(part, func(t *testing.T) {
			s := wire(&postgres.DB{}, nil)
			if !emptyPart(reflect.ValueOf(s), part, map[any]bool{}) {
				t.Fatalf("the server leads to no %s: was it renamed?", part)
			}
			defer func() {
				if msg := fmt.Sprint(recover()); !strings.Contains(msg, part) {
					t.Errorf("starting the server: %s; want a panic that names %s", msg, part)
				}
			}()
			s.finish()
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
