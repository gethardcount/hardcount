package main

import "testing"

func TestSignInURL(t *testing.T) {
	for _, c := range []struct{ name, base, want string }{
		{"unset: the dashboard's default local address", "", "http://localhost:5173/login"},
		{"set", "https://billing.example.com", "https://billing.example.com/login"},
		{"set with a trailing slash", "http://localhost:5190/", "http://localhost:5190/login"},
		{"set with a path and a query", "https://billing.example.com/app?tenant=a", "https://billing.example.com/app/login?tenant=a"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got, err := signInURL(c.base); err != nil || got != c.want {
				t.Errorf("signInURL(%q) = %q, %v; want %q", c.base, got, err, c.want)
			}
		})
	}
}
