// Package pricelist holds the built-in price lists. A list makes a plan with
// a price for each AI model and kind of token, and later updates that plan to
// the list's new rates (ADR-085, and ADR-130 section 15).
package pricelist

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
)

// listFS holds the price lists' YAML files. Load checks them all at boot, so
// a bad file stops the server from starting.
//
//go:embed lists/*.yaml
var listFS embed.FS

// Registry holds the price lists by key. It never changes after Load, so
// requests read it without a lock.
type Registry struct {
	byKey map[string]domain.PriceList
}

// Load reads and checks every built-in list. A bad file is an error, and the
// caller must not start the server.
func Load() (*Registry, error) {
	return load(listFS, "lists")
}

// load is Load on any file system, so tests can give it bad files.
func load(fsys fs.FS, dir string) (*Registry, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("price list: read embedded dir: %w", err)
	}

	reg := &Registry{byKey: make(map[string]domain.PriceList, len(entries))}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".yaml") {
			continue
		}
		data, err := fs.ReadFile(fsys, dir+"/"+ent.Name())
		if err != nil {
			return nil, fmt.Errorf("price list: read %s: %w", ent.Name(), err)
		}
		list, err := parseList(data)
		if err != nil {
			return nil, fmt.Errorf("price list: parse %s: %w", ent.Name(), err)
		}
		if existing, dup := reg.byKey[list.Key]; dup {
			return nil, fmt.Errorf("price list: duplicate key %q in %s and earlier file (version %s)", list.Key, ent.Name(), existing.Version)
		}
		reg.byKey[list.Key] = list
	}
	return reg, nil
}

// Get returns the price list with the given key, or false if not found.
func (r *Registry) Get(key string) (domain.PriceList, bool) {
	list, ok := r.byKey[key]
	return list, ok
}

// List returns every price list, sorted by key. The caller must not change
// them.
func (r *Registry) List() []domain.PriceList {
	out := make([]domain.PriceList, 0, len(r.byKey))
	for _, list := range r.byKey {
		out = append(out, list)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Keys returns the keys, sorted.
func (r *Registry) Keys() []string {
	keys := make([]string, 0, len(r.byKey))
	for k := range r.byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
