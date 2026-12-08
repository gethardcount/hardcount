// Package recipe implements pricing recipes. One call installs a ready-made
// catalog, meters and a plan with its prices, for an AI-platform pricing
// pattern (ADR-085, ADR-130 §15). See docs/dev/design/recipes.md.
package recipe

import (
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
)

// recipeFS holds the bundled YAML definitions. Each *.yaml file under
// recipes/ is loaded once at package init and validated. A malformed file
// fails the binary at boot, not at the first install.
//
//go:embed recipes/*.yaml
var recipeFS embed.FS

// Registry is the in-memory, immutable map from recipe key to parsed
// domain.Recipe. Load() builds it once at process start, and Service reads
// it without locks.
type Registry struct {
	byKey map[string]domain.Recipe
}

// Load reads every *.yaml under the embedded recipes/ directory, parses
// and validates each one, and returns a Registry. A parse or validation
// failure on any file is fatal. The caller is expected to pass the error
// up to main and abort.
func Load() (*Registry, error) {
	return load(recipeFS, "recipes")
}

// load is the testable form of Load. It accepts any fs.FS, so unit tests
// can feed it malformed fixtures.
func load(fsys fs.FS, dir string) (*Registry, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("recipe: read embedded dir: %w", err)
	}

	reg := &Registry{byKey: make(map[string]domain.Recipe, len(entries))}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".yaml") {
			continue
		}
		data, err := fs.ReadFile(fsys, dir+"/"+ent.Name())
		if err != nil {
			return nil, fmt.Errorf("recipe: read %s: %w", ent.Name(), err)
		}
		recipe, err := parseRecipe(data)
		if err != nil {
			return nil, fmt.Errorf("recipe: parse %s: %w", ent.Name(), err)
		}
		if existing, dup := reg.byKey[recipe.Key]; dup {
			return nil, fmt.Errorf("recipe: duplicate key %q in %s and earlier file (version %s)", recipe.Key, ent.Name(), existing.Version)
		}
		reg.byKey[recipe.Key] = recipe
	}
	// A key one list replaces names no other list, so an old install or
	// plan leads to one list.
	replacedBy := map[string]string{}
	for key, rec := range reg.byKey {
		for _, old := range rec.Replaces {
			if _, live := reg.byKey[old]; live {
				return nil, fmt.Errorf("recipe: %q replaces %q, which is still a list", key, old)
			}
			if other, dup := replacedBy[old]; dup {
				return nil, fmt.Errorf("recipe: %q and %q both replace %q", other, key, old)
			}
			replacedBy[old] = key
		}
	}
	return reg, nil
}

// Get returns the recipe with the given key, or false if not found.
func (r *Registry) Get(key string) (domain.Recipe, bool) {
	rec, ok := r.byKey[key]
	return rec, ok
}

// ListFor returns the list a plan's record names: the list of that key, or
// the list that replaced it.
func (r *Registry) ListFor(key string) (domain.Recipe, bool) {
	if rec, ok := r.byKey[key]; ok {
		return rec, true
	}
	for _, rec := range r.byKey {
		if slices.Contains(rec.Replaces, key) {
			return rec, true
		}
	}
	return domain.Recipe{}, false
}

// List returns all loaded recipes sorted alphabetically by key. The
// caller treats the slice as read-only.
func (r *Registry) List() []domain.Recipe {
	out := make([]domain.Recipe, 0, len(r.byKey))
	for _, rec := range r.byKey {
		out = append(out, rec)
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
