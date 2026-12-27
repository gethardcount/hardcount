package wired

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"testing"
)

type engine struct {
	first  inner // at the engine's own address
	log    io.Writer
	server *server // the way back: the walk must end
}

type cipher struct{}

type server struct {
	engine *engine
	reader io.Reader
	inner  inner
	same   *inner // the engine's first field
	cipher *cipher
	file   *os.File
	hook   func()
}

type inner struct{ log io.Writer }

func TestMust(t *testing.T) {
	whole := func() *server {
		s := &server{engine: &engine{first: inner{log: os.Stdout}, log: os.Stdout}, reader: os.Stdin, inner: inner{log: os.Stdout}}
		s.engine.server, s.same = s, &s.engine.first
		s.cipher, s.file, s.hook = nil, nil, nil // an optional part, and two that are not parts
		return s
	}
	for _, c := range []struct {
		name    string
		empty   func(*server)
		missing string
	}{
		{"every part set", func(*server) {}, ""},
		{"an interface", func(s *server) { s.reader = nil }, "wired.server.reader"},
		{"a pointer to our struct", func(s *server) { s.engine = nil }, "wired.server.engine"},
		{"a part of a part", func(s *server) { s.engine.log = nil }, "wired.engine.log"},
		{"a part of a struct held by value", func(s *server) { s.inner.log = nil }, "wired.inner.log"},
		{"a nil pointer in an interface", func(s *server) { s.reader = (*bytes.Buffer)(nil) }, "wired.server.reader"},
		{"a struct at an address already followed", func(s *server) { s.same.log = nil }, "wired.inner.log"},
		{"two parts", func(s *server) { s.reader, s.engine.log = nil, nil }, "wired.engine.log, wired.server.reader"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := whole()
			c.empty(s)
			want := ""
			if c.missing != "" {
				want = "the server is missing parts it needs: " + c.missing + " (set them in internal/api/wire.go or cmd/hardcount/main.go)"
			}
			if got := panicOf(func() { Must(s, (*cipher)(nil)) }); got != want {
				t.Errorf("got  %q\nwant %q", got, want)
			}
		})
	}
}

func panicOf(f func()) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			msg = fmt.Sprint(r)
		}
	}()
	f()
	return ""
}
