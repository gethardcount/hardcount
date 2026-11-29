// Package weblink builds the links Hardcount sends people to, such as an
// emailed link or the page Stripe returns a customer to, under an address
// an operator set.
package weblink

import "net/url"

// Build returns base with elem joined onto its path and query added to its
// query string. A trailing "/" or a query already on base stays valid: the
// link has no "//" and no second "?". An existing query is re-encoded in
// sorted key order, with the same meaning. It fails only when base does not
// parse as a URL.
func Build(base string, query url.Values, elem ...string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	u = u.JoinPath(elem...)
	q := u.Query()
	for k, vs := range query {
		q[k] = vs
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}
