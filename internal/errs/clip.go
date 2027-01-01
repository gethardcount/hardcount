package errs

import (
	"strings"
	"unicode/utf8"
)

// Clip makes s safe to store in Postgres and cuts it to at most maxBytes
// bytes. Use it for every text that Hardcount shortens, such as an error
// message.
//
// Postgres refuses text with invalid UTF-8 or a NUL byte (SQLSTATE 22021), and
// the whole write fails. Clip replaces both with U+FFFD. It cuts between
// characters, never inside one. A maxBytes of 0 or less returns "".
func Clip(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "\x00", "\uFFFD")
	if len(s) <= maxBytes {
		return s
	}
	// s is valid UTF-8 now, so stepping back over continuation bytes finds
	// the start of the character that byte maxBytes belongs to.
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
