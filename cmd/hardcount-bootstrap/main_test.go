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

func TestAPICustomersURL(t *testing.T) {
	for _, c := range []struct{ name, base, port, want string }{
		{"unset: localhost at the server's port", "", "8090", "http://localhost:8090/v1/customers"},
		{"set", "https://api.example.com/", "8090", "https://api.example.com/v1/customers"},
		{"unset, a PORT that is not a number", "", "abc", "http://localhost:abc/v1/customers"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := apiCustomersURL(c.base, c.port); got != c.want {
				t.Errorf("apiCustomersURL(%q, %q) = %q; want %q", c.base, c.port, got, c.want)
			}
		})
	}
}
