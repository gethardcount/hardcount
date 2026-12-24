package wired

import (
	"fmt"
	"io"
	"os"
	"testing"
)

type part struct {
	reader io.Reader
	writer io.Writer
	count  int
	file   *os.File
}

// Must names every missing interface field of every component, and says
// nothing about a field that is set or is not an interface.
func TestMust(t *testing.T) {
	missing := func(components ...any) (msg string) {
		defer func() {
			if r := recover(); r != nil {
				msg = fmt.Sprint(r)
			}
		}()
		Must(components...)
		return ""
	}
	// count and file stay zero: Must does not check them.
	whole := &part{reader: os.Stdin, writer: os.Stdout, count: 0, file: nil}
	if got := missing(whole, whole); got != "" {
		t.Errorf("every part set: panicked with %q", got)
	}
	want := "the server is missing parts it needs: *wired.part.writer, *wired.part.reader, *wired.part.writer (set them in internal/api/wire.go)"
	if got := missing(whole, &part{reader: os.Stdin}, &part{}); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}
