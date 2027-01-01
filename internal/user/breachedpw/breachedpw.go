// Package breachedpw holds a list of leaked passwords, which
// user.ValidatePassword refuses (ADR-095). The list is part of the program, so
// it needs no network.
//
// It comes from ignis-1M.txt, the one million most common passwords in about a
// billion leaked ones, at https://github.com/ignis-sec/Pwdb-Public, commit
// 9b53917431ed5cd57cd6cbec8c3a19cf9a5cd8dd (wordlists/ignis-1M.txt, SHA-256
// e9a88f67aafe65496682dc374559ee714e978bee50314767494c3e37a18c9fc8). The
// licence is MIT, copyright 2020 Ata Hakçıl; its text is in LICENSE.
//
// passwords.txt keeps only what a user could still choose: valid UTF-8 of at
// least MinLength bytes. A few entries chosen by hand are added (see gen). It
// is in lower case, sorted and without duplicates, as the binary search needs.
// It has 29,983 entries in 427,514 bytes.
//
// To update the list, download a new file and rebuild:
//
//	curl -sSfLo /tmp/ignis-1M.txt https://raw.githubusercontent.com/ignis-sec/Pwdb-Public/<commit>/wordlists/ignis-1M.txt
//	go run ./internal/user/breachedpw/gen -src /tmp/ignis-1M.txt
//
// Then change the commit, the SHA-256 and the counts above.
package breachedpw

import (
	_ "embed"
	"slices"
	"strings"
	"sync"
)

// MinLength is the shortest entry in the list. It must equal
// user.MinPasswordLength, which a test in package user checks. After a change,
// rebuild the list.
const MinLength = 12

//go:embed passwords.txt
var list string

// entries returns the list. It is split once, when it is first needed.
var entries = sync.OnceValue(func() []string {
	return strings.Split(strings.TrimSuffix(list, "\n"), "\n")
})

// Normalize returns a password in the form that the list holds.
func Normalize(password string) string {
	return strings.ToLower(password)
}

// Contains reports whether the password is on the list, in any case.
func Contains(password string) bool {
	_, found := slices.BinarySearch(entries(), Normalize(password))
	return found
}
