package classify

import (
	"context"
	"strings"
	"testing"

	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/llm/fake"
	"github.com/arnarg/bodi/internal/modules/meals/mealstore"
	"github.com/arnarg/bodi/internal/store"
)

var items = []mealstore.UnlabeledIngredient{
	{Key: "k0", Name: "red lentils", ExampleRecipe: "Dal"},
	{Key: "k1", Name: "worcestershire sauce", ExampleRecipe: "Stew"},
	{Key: "k2", Name: "paneer", ExampleRecipe: "Saag paneer"},
	{Key: "k3", Name: "mystery", ExampleRecipe: "X"},
}

func TestIngredientsTwoPassMerge(t *testing.T) {
	pass := 0
	m := &fake.Model{JSON: func(model string, msgs []llm.Message, schema string) (string, error) {
		pass++
		if schema != "ingredient_labels" || model != "cheap" || !strings.Contains(msgs[1].Content, "1. worcestershire sauce (used in: Stew)") {
			t.Errorf("unexpected call %s %s %q", model, schema, msgs[1].Content)
		}
		if pass == 1 {
			return `{"ingredients":[
				{"index":0,"diet":"vegan","animal_flesh":false,"animal_product":false,"allergens":[],"age_safety":[],"confidence":0.98},
				{"index":1,"diet":"vegan","animal_flesh":true,"animal_product":false,"allergens":["fish"],"age_safety":[],"confidence":0.9},
				{"index":2,"diet":"vegan","animal_flesh":false,"animal_product":true,"allergens":["dairy"],"age_safety":[],"confidence":0.95},
				{"index":3,"diet":"vegan","animal_flesh":false,"animal_product":false,"allergens":[],"age_safety":[],"confidence":0.9},
				{"index":9,"diet":"vegan","animal_flesh":false,"animal_product":false,"allergens":[],"age_safety":[],"confidence":1}
			]}`, nil
		}
		// Second pass: agrees on 0 (adds an allergen, lower confidence),
		// disagrees on 2's diet, and skips 3.
		return `{"ingredients":[
			{"index":0,"diet":"vegan","animal_flesh":false,"animal_product":false,"allergens":["mustard"],"age_safety":[],"confidence":0.9},
			{"index":1,"diet":"pescetarian","animal_flesh":true,"animal_product":false,"allergens":["fish"],"age_safety":[],"confidence":0.88},
			{"index":2,"diet":"meat","animal_flesh":false,"animal_product":true,"allergens":["dairy"],"age_safety":[],"confidence":0.95}
		]}`, nil
	}}
	var runs []store.AgentRun
	c := &Classifier{Model: m, ModelID: "cheap", Passes: 2, Record: func(_ context.Context, r store.AgentRun) { runs = append(runs, r) }}
	got, err := c.Ingredients(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]mealstore.IngredientLabel{}
	for _, l := range got {
		byKey[l.Key] = l
	}
	if len(got) != 3 {
		t.Fatalf("got %d labels, want 3 (k3 unanswered in pass 2): %+v", len(got), got)
	}
	if l := byKey["k0"]; l.Diet != domain.DietVegan || l.Confidence != 0.9 || len(l.Allergens) != 1 || l.Allergens[0] != domain.AllergenMustard || l.PromptVersion != PromptVersion {
		t.Errorf("k0 = %+v", l)
	}
	// Guard lowered pass 1's "vegan + flesh" to pescetarian, so the passes agree.
	if l := byKey["k1"]; l.Diet != domain.DietPescetarian || l.Confidence != 0.88 {
		t.Errorf("k1 = %+v", l)
	}
	// Pass 1 vegan+product → vegetarian; pass 2 meat: disagreement → strictest reading, confidence 0.
	if l := byKey["k2"]; l.Diet != domain.DietMeat || l.Confidence != 0 {
		t.Errorf("k2 = %+v", l)
	}
	if len(runs) != 2 || runs[0].Kind != "classify_ingredients" || runs[0].Err != nil {
		t.Errorf("runs = %+v", runs)
	}
}

func TestIngredientsDecodeErrorIsRecorded(t *testing.T) {
	m := &fake.Model{JSON: func(string, []llm.Message, string) (string, error) { return `not json`, nil }}
	var runs []store.AgentRun
	c := &Classifier{Model: m, ModelID: "cheap", Passes: 1, Record: func(_ context.Context, r store.AgentRun) { runs = append(runs, r) }}
	if _, err := c.Ingredients(context.Background(), items); err == nil {
		t.Fatal("want error")
	}
	if len(runs) != 1 || runs[0].Err == nil {
		t.Fatalf("runs = %+v", runs)
	}
}

func TestNoModelConfigured(t *testing.T) {
	c := &Classifier{Model: &fake.Model{}, Passes: 1}
	if _, err := c.Ingredients(context.Background(), items); err == nil {
		t.Fatal("want error without model id")
	}
}

func TestMealTypes(t *testing.T) {
	m := &fake.Model{JSON: func(_ string, msgs []llm.Message, schema string) (string, error) {
		if schema != "meal_types" || !strings.Contains(msgs[1].Content, "0. Porridge [ingredients: oats, milk]") {
			t.Errorf("prompt = %q", msgs[1].Content)
		}
		return `{"recipes":[{"index":0,"meal_types":["breakfast","breakfast"]},{"index":1,"meal_types":[]},{"index":5,"meal_types":["dinner"]}]}`, nil
	}}
	c := &Classifier{Model: m, ModelID: "cheap", Passes: 2}
	got, err := c.MealTypes(context.Background(), []mealstore.RecipeForMealTypes{
		{NorishID: "a", Name: "Porridge", Ingredients: []string{"oats", "milk"}},
		{NorishID: "b", Name: "Thing"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got["a"]) != 1 || got["a"][0] != domain.MealBreakfast {
		t.Fatalf("got %v", got)
	}
	if len(m.Calls) != 1 {
		t.Fatalf("meal types should run one pass, got %d calls", len(m.Calls))
	}
}

func TestSchemasAreStrictCompatible(t *testing.T) {
	// Strict structured outputs require every property to be required and
	// additionalProperties:false on every object.
	for name, s := range map[string]string{"ingredients": string(ingredientSchema()), "meal_types": string(mealTypeSchema())} {
		if strings.Count(s, `"additionalProperties":false`) != 2 {
			t.Errorf("%s: missing additionalProperties:false: %s", name, s)
		}
	}
}
