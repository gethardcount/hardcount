package weblink

import (
	"net/url"
	"testing"
)

func TestBuild(t *testing.T) {
	for _, c := range []struct {
		name, base string
		query      url.Values
		elem       []string
		want       string
	}{
		{"no elements keeps the path", "https://x.test/pay/", url.Values{"token": {"t1"}}, nil,
			"https://x.test/pay/?token=t1"},
		{"a trailing / on the base", "https://x.test/", nil, []string{"invoice", "tok"},
			"https://x.test/invoice/tok"},
		{"a base with a path", "https://x.test/billing", nil, []string{"invoice", "tok"},
			"https://x.test/billing/invoice/tok"},
		{"a base with a query, re-encoded in sorted order", "https://x.test/p?z=1&flag&a=2", url.Values{"token": {"t1"}}, nil,
			"https://x.test/p?a=2&flag=&token=t1&z=1"},
		{"a query value that needs escaping", "https://x.test/p", url.Values{"next": {"/a b&c"}}, nil,
			"https://x.test/p?next=%2Fa+b%26c"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := Build(c.base, c.query, c.elem...)
			if err != nil || got != c.want {
				t.Errorf("Build(%q, %v, %q) = %q, %v; want %q", c.base, c.query, c.elem, got, err, c.want)
			}
		})
	}
	if _, err := Build("https://x.test:port", nil); err == nil {
		t.Error("Build accepted a base that does not parse")
	}
}
