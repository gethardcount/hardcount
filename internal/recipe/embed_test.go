package recipe

import (
	"strings"
	"testing"
	"testing/fstest"
)

// TestLoad asserts that all bundled recipes parse and validate cleanly at
// process start. A regression here is a boot-time fatal in production —
// catching it in CI keeps the binary buildable.
func TestLoad(t *testing.T) {
	reg, err := Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	keys := reg.Keys()
	if len(keys) == 0 {
		t.Fatal("registry is empty: expected at least one bundled recipe")
	}
	for _, k := range keys {
		t.Logf("loaded recipe: %s", k)
	}
}

// TestRegistryGet exercises the lookup-or-miss contract: known key returns
// (recipe, true); unknown returns (zero, false). Service.Preview/Instantiate
// rely on the bool to issue 404 cleanly.
func TestRegistryGet(t *testing.T) {
	reg, err := Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	if _, ok := reg.Get("ai_models"); !ok {
		t.Error("expected ai_models to be loaded")
	}
	if _, ok := reg.Get("nonsense_key"); ok {
		t.Error("expected unknown key to miss")
	}
}

// TestLoad_AReplacedKeyLeadsToOneList: a list replaces a key only when no
// list has it and no other list replaces it, so an old install or plan
// leads to one list.
func TestLoad_AReplacedKeyLeadsToOneList(t *testing.T) {
	list := func(key, replaces string) *fstest.MapFile {
		y := strings.Replace(catalogRecipe, "key: catalog_check\n", "key: "+key+"\nreplaces: ["+replaces+"]\n", 1)
		return &fstest.MapFile{Data: []byte(y)}
	}
	if _, err := load(fstest.MapFS{"r/a.yaml": list("a", "old"), "r/b.yaml": list("b", "older")}, "r"); err != nil {
		t.Fatalf("two lists replacing two keys: %v", err)
	}
	for name, fsys := range map[string]fstest.MapFS{
		"a key that is still a list": {"r/a.yaml": list("a", "b"), "r/b.yaml": list("b", "older")},
		"a key two lists replace":    {"r/a.yaml": list("a", "old"), "r/b.yaml": list("b", "old")},
	} {
		if _, err := load(fsys, "r"); err == nil {
			t.Errorf("%s: loaded, want a refusal", name)
		}
	}
}
