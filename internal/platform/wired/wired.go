// Package wired checks at start-up that every part of the server has been set.
package wired

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
)

const ourPackages = "github.com/gethardcount/hardcount/"

// Must panics when a part is not set, and names every such field, such as
// payment.Stripe.disputes. root is a pointer to a struct. Must checks its
// fields, then the fields of every Hardcount struct they lead to, so a new
// part or field is covered without a change here.
//
// A field counts as a part when its type is an interface or a pointer to a
// Hardcount struct. A nil pointer stored in an interface counts as not set.
// Any other field is not checked: a function, a map, a slice, an array, a
// struct with no name, a pointer to another package's type. Nor does Must see
// what a function value captured. optional lists the pointer types that may
// stay unset, each as a nil pointer: (*crypto.Encryptor)(nil).
//
// Without this check, a forgotten setter would still build and start. Some
// parts then fail at the first request that needs them. Others skip the work
// without a word: no audit row, no webhook event. The constructors cannot check this,
// because the parts need each other: the invoice service needs the billing
// engine for tax, and the engine needs the invoice service to collect.
func Must(root any, optional ...any) {
	w := walk{seen: map[any]bool{}}
	for _, o := range optional {
		w.optional = append(w.optional, reflect.TypeOf(o))
	}
	w.follow(reflect.ValueOf(root))
	if len(w.missing) > 0 {
		panic("the server is missing parts it needs: " + strings.Join(w.missing, ", ") + " (set them in internal/api/wire.go or cmd/hardcount/main.go)")
	}
}

type walk struct {
	optional []reflect.Type
	seen     map[any]bool // the pointers already followed: parts lead back to each other
	missing  []string
}

// follow checks the fields of the Hardcount struct v is or leads to, if any.
func (w *walk) follow(v reflect.Value) {
	for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		if v.Kind() == reflect.Pointer {
			// The type is in the key because a struct and its first field have
			// one address.
			key := [2]any{v.Pointer(), v.Type()}
			if w.seen[key] {
				return
			}
			w.seen[key] = true
		}
		v = v.Elem()
	}
	if !isOurs(v) {
		return
	}
	for i := range v.NumField() {
		if w.unset(v.Field(i)) {
			name := fmt.Sprintf("%s.%s", v.Type(), v.Type().Field(i).Name)
			if !slices.Contains(w.missing, name) {
				w.missing = append(w.missing, name)
			}
			continue
		}
		w.follow(v.Field(i))
	}
}

// unset reports whether the field f is a part and has no value.
func (w *walk) unset(f reflect.Value) bool {
	if f.Kind() == reflect.Interface {
		return f.IsNil() || (f.Elem().Kind() == reflect.Pointer && f.Elem().IsNil())
	}
	return f.Kind() == reflect.Pointer && f.IsNil() &&
		isOurs(reflect.Zero(f.Type().Elem())) && !slices.Contains(w.optional, f.Type())
}

func isOurs(v reflect.Value) bool {
	return v.Kind() == reflect.Struct && strings.HasPrefix(v.Type().PkgPath(), ourPackages)
}
