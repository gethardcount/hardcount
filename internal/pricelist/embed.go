// Package pricelist holds the built-in price lists. A list makes a plan with
// a price for each AI model and kind of token, and later updates that plan to
// the list's new rates (ADR-085 and ADR-130 §15, as amended 2026-12-23).
package pricelist

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
)

// listFS holds the price lists' YAML files. Load reads and checks each one
// at boot, so a malformed file stops the binary there, not a later request.
//
//go:embed lists/*.yaml
var listFS embed.FS

// Registry is the in-memory, immutable map from list key to parsed
// domain.PriceList. Load() builds it once at process start, and Service reads
// it without locks.
type Registry struct {
	byKey map[string]domain.PriceList
}

// Load reads every *.yaml under the embedded lists/ directory, parses
// and validates each one, and returns a Registry. A parse or validation
// failure on any file is fatal. The caller is expected to pass the error
// up to main and abort.
func Load() (*Registry, error) {
	return load(listFS, "lists")
}

// load is the testable form of Load. It accepts any fs.FS, so unit tests
// can feed it malformed fixtures.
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

// List returns all loaded price lists sorted alphabetically by key. The
// caller treats the slice as read-only.
func (r *Registry) List() []domain.PriceList {
	out := make([]domain.PriceList, 0, len(r.byKey))
	for _, list := range r.byKey {
		out = append(out, list)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Keys returns only the keys, sorted. It is useful for logging at boot.
func (r *Registry) Keys() []string {
	keys := make([]string, 0, len(r.byKey))
	for k := range r.byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
