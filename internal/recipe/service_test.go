package recipe

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// memStore is a non-tx in-memory fake of recipe.Store used by unit tests
// that exercise the registry-only methods (Preview, GetRecipe,
// ListRecipes). The tx-bearing path (Instantiate) is covered by
// service_integration_test.go because it needs a real *sql.Tx.
type memStore struct {
	byKey map[string]domain.RecipeInstance
}

func newMemStore() *memStore {
	return &memStore{byKey: make(map[string]domain.RecipeInstance)}
}

func (m *memStore) GetByKey(_ context.Context, _ string, recipeKey string) (domain.RecipeInstance, error) {
	inst, ok := m.byKey[recipeKey]
	if !ok {
		return domain.RecipeInstance{}, errs.ErrNotFound
	}
	return inst, nil
}

func (m *memStore) List(_ context.Context, _ string) ([]domain.RecipeInstance, error) {
	out := make([]domain.RecipeInstance, 0, len(m.byKey))
	for _, v := range m.byKey {
		out = append(out, v)
	}
	return out, nil
}

func (m *memStore) GetByKeyTx(_ context.Context, _ *sql.Tx, _ string, recipeKey string) (domain.RecipeInstance, error) {
	inst, ok := m.byKey[recipeKey]
	if !ok {
		return domain.RecipeInstance{}, errs.ErrNotFound
	}
	return inst, nil
}

func (m *memStore) CreateTx(_ context.Context, _ *sql.Tx, inst domain.RecipeInstance) (domain.RecipeInstance, error) {
	inst.ID = "hc_rci_test_" + inst.RecipeKey
	m.byKey[inst.RecipeKey] = inst
	return inst, nil
}

// CreatePlanRecordTx, UpdatePlanRecordTx and GetPlanRecordTx are never
// reached: an install and an update from the list need a real *sql.Tx.
func (m *memStore) CreatePlanRecordTx(context.Context, *sql.Tx, domain.RecipePlanRecord) error {
	return nil
}

func (m *memStore) UpdatePlanRecordTx(context.Context, *sql.Tx, domain.RecipePlanRecord) error {
	return nil
}

func (m *memStore) GetPlanRecordTx(context.Context, *sql.Tx, string) (domain.RecipePlanRecord, error) {
	return domain.RecipePlanRecord{}, errs.ErrNotFound
}

// loadRegistry loads the embedded recipes for tests that need a real
// rendered recipe graph. Failing here means the bundled YAML is broken —
// surface it as a t.Fatal rather than masking with a nil registry.
func loadRegistry(t *testing.T) *Registry {
	t.Helper()
	reg, err := Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	return reg
}

func TestService_GetRecipe(t *testing.T) {
	svc := NewService(nil, newMemStore(), loadRegistry(t), nil, nil)

	r, err := svc.GetRecipe("ai_models")
	if err != nil {
		t.Fatalf("GetRecipe: %v", err)
	}
	if r.Key != "ai_models" {
		t.Errorf("Key: got %q, want ai_models", r.Key)
	}
	if len(r.Overridable) == 0 {
		t.Error("expected overridable keys on ai_models")
	}
	if !slices.Equal(r.Providers, []string{"anthropic", "openai"}) || !slices.Equal(r.Replaces, []string{"anthropic_style", "openai_style"}) {
		t.Errorf("providers %v and replaces %v, want anthropic, openai and the two old lists", r.Providers, r.Replaces)
	}

	if _, err := svc.GetRecipe("does_not_exist"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestService_Preview_RendersTemplates(t *testing.T) {
	svc := NewService(nil, newMemStore(), loadRegistry(t), nil, nil)

	rendered, err := svc.Preview(context.Background(), "ai_models", nil, map[string]any{
		"currency":  "EUR",
		"plan_code": "ai_eur",
		"plan_name": "AI EUR",
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if rendered.Key != "ai_models" {
		t.Errorf("Key: got %q, want ai_models", rendered.Key)
	}
	if len(rendered.Objects.Plans) != 1 {
		t.Fatalf("expected 1 plan, got %d", len(rendered.Objects.Plans))
	}
	if got := rendered.Objects.Plans[0].Code; got != "ai_eur" {
		t.Errorf("plan.code: got %q, want ai_eur", got)
	}
	if got := rendered.Objects.Plans[0].Currency; got != "EUR" {
		t.Errorf("plan.currency: got %q, want EUR", got)
	}
	// A price carries no currency: it takes its plan's (ADR-130 §11).
	if len(rendered.Objects.Plans[0].Prices) != 356 {
		t.Errorf("plan prices: got %d, want the list's 356", len(rendered.Objects.Plans[0].Prices))
	}
	if rendered.Warnings == nil {
		t.Error("Warnings must be non-nil so JSON serializes as [] not null")
	}
}

func TestService_Preview_UnknownRecipe(t *testing.T) {
	svc := NewService(nil, newMemStore(), loadRegistry(t), nil, nil)
	if _, err := svc.Preview(context.Background(), "no_such_recipe", nil, nil); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestService_Preview_RejectsBadOverride(t *testing.T) {
	svc := NewService(nil, newMemStore(), loadRegistry(t), nil, nil)

	// "currency" enum is [USD, EUR, GBP]; "JPY" must fail.
	_, err := svc.Preview(context.Background(), "ai_models", nil, map[string]any{
		"currency": "JPY",
	})
	if err == nil {
		t.Fatal("expected enum-violation error")
	}
	if !errors.Is(err, errs.ErrValidation) {
		t.Errorf("expected validation error, got %T (%v)", err, err)
	}
}

// A markup outside 0 to 1000, one that is not a number, one too long to
// compare cheaply, and one whose result a price cannot hold are refused, the
// last naming the price. 1000 is taken, and 999.99: two decimal places fit
// every price the list has.
func TestService_Preview_RefusesAMarkup(t *testing.T) {
	svc := NewService(nil, newMemStore(), loadRegistry(t), nil, nil)
	for _, c := range []struct {
		markup any
		want   string
	}{
		{"-1", "must be from 0 to 1000"},
		{"1000.01", "must be from 0 to 1000"},
		{"thirty", "numeric string"},
		{30.0, "must be a number"}, // a float may not hold the number sent
		{true, "got true or false"},
		// Refused from the digits and exponent alone, before any arithmetic.
		{"1e-50000000", "decimal places"},
		{jsonNumber("1e100000000"), "too large"},
		// 0.00003125 × 1.12345 has 13 decimal places.
		{"12.345", "tokens price for model=claude-3-haiku, token_type=cache_write_5m"},
	} {
		_, err := svc.Preview(context.Background(), "ai_models", nil, map[string]any{markupKey: c.markup})
		if !errors.Is(err, errs.ErrValidation) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("markup %#v: %v, want a validation error with %q", c.markup, err, c.want)
		}
	}
	for _, take := range []struct{ key, markup string }{
		{"ai_models", "1000"}, {"ai_models", "999.99"},
	} {
		if _, err := svc.Preview(context.Background(), take.key, nil, map[string]any{markupKey: take.markup}); err != nil {
			t.Errorf("%s markup %s: %v", take.key, take.markup, err)
		}
	}
}

// An install of the list, or of a list it replaces, shows the list as
// installed; an install of a list nothing replaces (replicate_style) does
// not.
func TestService_ListRecipes_TagsInstalled(t *testing.T) {
	for key, installed := range map[string]bool{
		"ai_models": true, "anthropic_style": true, "openai_style": true, "replicate_style": false,
	} {
		store := newMemStore()
		store.byKey[key] = domain.RecipeInstance{ID: "hc_rci_" + key, TenantID: "t1", RecipeKey: key, RecipeVersion: "1.0.0"}
		items, err := NewService(nil, store, loadRegistry(t), nil, nil).ListRecipes(context.Background(), "t1")
		if err != nil {
			t.Fatalf("%s: ListRecipes: %v", key, err)
		}
		if len(items) != 1 || items[0].Key != "ai_models" {
			t.Fatalf("%s: ListRecipes = %v, want ai_models alone", key, items)
		}
		switch got := items[0].Instantiated; {
		case installed && (got == nil || got.ID != "hc_rci_"+key):
			t.Errorf("an install of %s: Instantiated = %v, want it", key, got)
		case !installed && got != nil:
			t.Errorf("an install of %s: Instantiated = %v, want none", key, got)
		}
	}
}

// The install and the preview take the providers named, in the list's
// order, or every provider when none is named. A name the list has no block
// for is refused before anything is written, naming the ones it has.
func TestService_ChoosesProviders(t *testing.T) {
	svc := NewService(nil, newMemStore(), loadRegistry(t), nil, nil)
	for _, c := range []struct {
		providers []string
		prices    int
	}{
		{nil, 356}, {[]string{"anthropic"}, 135}, {[]string{"openai"}, 221}, {[]string{"openai", "anthropic"}, 356},
	} {
		out, err := svc.Preview(context.Background(), "ai_models", c.providers, nil)
		if err != nil {
			t.Fatalf("%v: %v", c.providers, err)
		}
		prices := out.Objects.Plans[0].Prices
		if len(prices) != c.prices {
			t.Errorf("%v: %d prices, want %d", c.providers, len(prices), c.prices)
		}
		for _, p := range prices {
			if len(c.providers) > 0 && !slices.Contains(c.providers, p.Provider) {
				t.Errorf("%v: a %s price is in the preview", c.providers, p.Provider)
				break
			}
		}
	}
	_, err := svc.Preview(context.Background(), "ai_models", []string{"google"}, nil)
	if !errors.Is(err, errs.ErrValidation) || !strings.Contains(err.Error(), "it has anthropic, openai") {
		t.Errorf("preview with google: %v, want a validation error naming anthropic, openai", err)
	}
	_, err = svc.Instantiate(context.Background(), "t1", "ai_models", nil, InstantiateOptions{Providers: []string{"google"}})
	if !errors.Is(err, errs.ErrValidation) {
		t.Errorf("install with google: %v, want a validation error", err)
	}
}

func TestService_Instantiate_UnknownRecipe(t *testing.T) {
	svc := NewService(nil, newMemStore(), loadRegistry(t), nil, nil)

	_, err := svc.Instantiate(context.Background(), "t1", "no_such_recipe", nil, InstantiateOptions{})
	if !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

// TestWireShape_SnakeCase pins the JSON contract Track B's picker UI
// depends on. Drift here (e.g. dropping a json:"…" tag and falling back
// to PascalCase) breaks the dashboard at runtime, so we assert the
// snake_case field names + creates summary + preview wrapper directly.
func TestWireShape_SnakeCase(t *testing.T) {
	svc := NewService(nil, newMemStore(), loadRegistry(t), nil, nil)

	t.Run("ListRecipes", func(t *testing.T) {
		items, err := svc.ListRecipes(context.Background(), "t1")
		if err != nil {
			t.Fatalf("ListRecipes: %v", err)
		}
		blob, err := json.Marshal(items[0])
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var raw map[string]any
		if err := json.Unmarshal(blob, &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		for _, k := range []string{"key", "version", "name", "summary", "overridable", "providers", "meters", "plans", "creates"} {
			if _, ok := raw[k]; !ok {
				t.Errorf("list response missing %q key (raw=%v)", k, raw)
			}
		}
		for _, k := range []string{"Key", "Version", "Name", "Summary", "Meters", "Plans"} {
			if _, ok := raw[k]; ok {
				t.Errorf("list response should not have PascalCase key %q", k)
			}
		}
		creates, ok := raw["creates"].(map[string]any)
		if !ok {
			t.Fatalf("creates not an object: %T", raw["creates"])
		}
		if len(creates) != 3 {
			t.Errorf("creates = %v, want meters, plans and prices", creates)
		}
		for _, k := range []string{"meters", "plans", "prices"} {
			if _, ok := creates[k]; !ok {
				t.Errorf("creates missing %q", k)
			}
		}
	})

	t.Run("GetRecipe", func(t *testing.T) {
		detail, err := svc.GetRecipe("ai_models")
		if err != nil {
			t.Fatalf("GetRecipe: %v", err)
		}
		blob, err := json.Marshal(detail)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var raw map[string]any
		if err := json.Unmarshal(blob, &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		for _, k := range []string{"key", "version", "name", "summary", "description", "creates"} {
			if _, ok := raw[k]; !ok {
				t.Errorf("detail response missing %q (raw keys=%v)", k, mapKeys(raw))
			}
		}
	})

	t.Run("Preview", func(t *testing.T) {
		out, err := svc.Preview(context.Background(), "ai_models", nil, nil)
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		blob, err := json.Marshal(out)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var raw map[string]any
		if err := json.Unmarshal(blob, &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		for _, k := range []string{"key", "version", "objects", "warnings"} {
			if _, ok := raw[k]; !ok {
				t.Errorf("preview response missing %q (raw keys=%v)", k, mapKeys(raw))
			}
		}
		objects, ok := raw["objects"].(map[string]any)
		if !ok {
			t.Fatalf("objects not an object: %T", raw["objects"])
		}
		for _, k := range []string{"meters", "plans"} {
			if _, ok := objects[k]; !ok {
				t.Errorf("preview.objects missing %q", k)
			}
		}
		if _, isSlice := raw["warnings"].([]any); !isSlice {
			t.Errorf("warnings must marshal as JSON array, got %T", raw["warnings"])
		}
	})
}

func mapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
