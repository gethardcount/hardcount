// Package wired checks at start-up that the server's parts have each other.
package wired

import (
	"fmt"
	"reflect"
	"strings"
)

// Must panics unless every interface field of every component is set, and
// names all the missing ones. api.wire calls it once, after its last setter,
// so the server refuses to start instead of failing at the first request that
// needs the missing part. The components use their fields without a nil check.
//
// The check is here and not in the constructors because the parts need each
// other: the invoice service needs the billing engine for tax, and the engine
// needs the invoice service to collect. So setters join them after both are
// built.
//
// It reads the fields by reflection, so a new one is covered without a change
// here. Each component is a pointer to a struct. A field that is not an
// interface is not checked, and a nil pointer stored in one is not found.
func Must(components ...any) {
	var missing []string
	for _, c := range components {
		v := reflect.ValueOf(c).Elem()
		for i := range v.NumField() {
			if f := v.Type().Field(i); f.Type.Kind() == reflect.Interface && v.Field(i).IsNil() {
				missing = append(missing, fmt.Sprintf("%T.%s", c, f.Name))
			}
		}
	}
	if len(missing) > 0 {
		panic("the server is missing parts it needs: " + strings.Join(missing, ", ") + " (set them in internal/api/wire.go)")
	}
}
