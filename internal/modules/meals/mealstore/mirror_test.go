package mealstore_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/modules/meals/mealstore"
)

func openStore(t *testing.T) *mealstore.Store {
	t.Helper()
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := mealstore.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	return mealstore.New(db)
}

func dal(version int64, cats ...string) mealstore.MirrorRecipe {
	amt := 200.0
	return mealstore.MirrorRecipe{
		NorishID: "r1", Version: version, Name: "Red lentil dal", Categories: cats,
		Tags: []string{"curry"}, Cuisines: []string{"Indian"},
		Ingredients: []mealstore.MirrorIngredient{
			{Key: mealstore.IngredientKey("ing-lentil", "Red lentils"), NorishIngredient: "ing-lentil", Name: "red lentils", Amount: &amt, Unit: "g"},
			{Key: mealstore.IngredientKey("", "  Fresh  Coriander "), Name: "fresh coriander"},
		},
	}
}

func TestMirrorRecipeLifecycle(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.SaveMirrorRecipe(ctx, dal(1)); err != nil {
		t.Fatal(err)
	}
	if got := mealstore.IngredientKey("", "  Fresh  Coriander "); got != "name:fresh coriander" {
		t.Fatalf("key = %q", got)
	}

	hits, err := s.SearchMirror(ctx, `lentil "curry`, 10)
	if err != nil || len(hits) != 1 || hits[0].NorishID != "r1" {
		t.Fatalf("hits = %v, %v", hits, err)
	}
	if hits, _ := s.SearchMirror(ctx, "coriander", 10); len(hits) != 1 {
		t.Fatalf("ingredient search missed: %v", hits)
	}

	// Meal types: none from norish → needs classification.
	need, err := s.RecipesNeedingMealTypes(ctx, 10)
	if err != nil || len(need) != 1 || len(need[0].Ingredients) != 2 {
		t.Fatalf("need = %+v, %v", need, err)
	}
	if err := s.SetMealTypes(ctx, "r1", []domain.MealType{domain.MealDinner, domain.MealLunch}); err != nil {
		t.Fatal(err)
	}
	// A new version without categories keeps the classified meal types.
	if err := s.SaveMirrorRecipe(ctx, dal(2)); err != nil {
		t.Fatal(err)
	}
	if need, _ := s.RecipesNeedingMealTypes(ctx, 10); len(need) != 0 {
		t.Fatalf("classified meal types were dropped: %+v", need)
	}

	vs, err := s.MirrorVersions(ctx)
	if err != nil || vs["r1"].Version != 2 {
		t.Fatalf("versions = %v, %v", vs, err)
	}

	// Labels: one unlabeled pair; human labels survive model sweeps.
	un, err := s.UnlabeledIngredients(ctx, 10)
	if err != nil || len(un) != 2 || un[0].ExampleRecipe != "Red lentil dal" {
		t.Fatalf("unlabeled = %+v, %v", un, err)
	}
	if err := s.SaveModelLabels(ctx, []mealstore.IngredientLabel{
		{Key: "ing-lentil", Name: "red lentils", Diet: domain.DietVegan, Confidence: 0.97, Model: "m", PromptVersion: "1"},
		{Key: "name:fresh coriander", Name: "fresh coriander", Diet: domain.DietVegan, Allergens: []domain.Allergen{domain.AllergenCelery}, Confidence: 0.6, Model: "m", PromptVersion: "1"},
	}); err != nil {
		t.Fatal(err)
	}
	st, err := s.Stats(ctx, 0.85)
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveRecipes != 1 || st.Ingredients != 2 || st.LabeledIngredients != 2 || st.UncertainIngredients != 1 || st.RecipesMissingMealTypes != 0 {
		t.Fatalf("stats = %+v", st)
	}
	l, ok, err := s.IngredientLabel(ctx, "name:fresh coriander")
	if err != nil || !ok || l.Allergens[0] != domain.AllergenCelery || l.Human {
		t.Fatalf("label = %+v %v %v", l, ok, err)
	}

	// Gone recipes leave search and stats.
	if err := s.MarkMirrorGone(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if hits, _ := s.SearchMirror(ctx, "lentil", 10); len(hits) != 0 {
		t.Fatalf("gone recipe still searchable")
	}
	if st, _ := s.Stats(ctx, 0.85); st.ActiveRecipes != 0 || st.GoneRecipes != 1 {
		t.Fatalf("stats after gone = %+v", st)
	}
	// Re-appearing (e.g. restored in norish) reactivates it.
	if err := s.SaveMirrorRecipe(ctx, dal(3, "Dinner")); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.Stats(ctx, 0.85); st.ActiveRecipes != 1 {
		t.Fatalf("not reactivated: %+v", st)
	}
}
