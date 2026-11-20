package mirror

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/modules/meals/mealstore"
	"github.com/arnarg/bodi/internal/modules/meals/norish"
)

type fakeNorish struct {
	summaries []norish.RecipeSummary
	complete  bool
	listErr   error
	recipes   map[string]*norish.Recipe
	fetches   []string
}

func (f *fakeNorish) ListAllRecipes(context.Context) ([]norish.RecipeSummary, bool, error) {
	return f.summaries, f.complete, f.listErr
}

func (f *fakeNorish) GetRecipe(_ context.Context, id string) (*norish.Recipe, error) {
	f.fetches = append(f.fetches, id)
	r, ok := f.recipes[id]
	if !ok {
		return nil, errors.New("boom")
	}
	return r, nil
}

type fakeClassifier struct{ ingredientCalls, mealCalls int }

func (c *fakeClassifier) Ingredients(_ context.Context, items []mealstore.UnlabeledIngredient) ([]mealstore.IngredientLabel, error) {
	c.ingredientCalls++
	out := make([]mealstore.IngredientLabel, len(items))
	for i, it := range items {
		out[i] = mealstore.IngredientLabel{Key: it.Key, Name: it.Name, Diet: domain.DietVegan, Confidence: 0.95, Model: "fake"}
	}
	return out, nil
}

func (c *fakeClassifier) MealTypes(_ context.Context, rs []mealstore.RecipeForMealTypes) (map[string][]domain.MealType, error) {
	c.mealCalls++
	out := map[string][]domain.MealType{}
	for _, r := range rs {
		out[r.NorishID] = []domain.MealType{domain.MealDinner}
	}
	return out, nil
}

func sp(s string) *string { return &s }

func recipe(id string, version int64, ings ...string) *norish.Recipe {
	r := &norish.Recipe{ID: id, Name: "Recipe " + id, Version: version, Servings: 4,
		Steps: []norish.Step{{Step: "second", Order: 1}, {Step: "first", Order: 0}}}
	for i, name := range ings {
		r.RecipeIngredients = append(r.RecipeIngredients, norish.RecipeIngredient{
			IngredientName: name, IngredientID: sp("ing-" + name), Order: float64(len(ings) - i),
		})
	}
	return r
}

func newStore(t *testing.T) *mealstore.Store {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if err := mealstore.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return mealstore.New(db)
}

func TestSyncLifecycle(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	rating := 4.5
	n := &fakeNorish{
		complete: true,
		summaries: []norish.RecipeSummary{
			{ID: "a", Name: "A", Version: 1, AverageRating: &rating, RatingCount: 2, Image: sp("/img/a.jpg")},
			{ID: "b", Name: "B", Version: 1},
			{ID: "c", Name: "C", Version: 1}, // detail fetch fails
		},
		recipes: map[string]*norish.Recipe{
			"a": recipe("a", 1, "lentils", "onion"),
			"b": recipe("b", 1, "onion", "oats"),
		},
	}
	cl := &fakeClassifier{}
	s := &Syncer{Norish: n, Store: st, Classifier: cl, BatchSize: 2}

	res, err := s.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Fetched != 2 || res.FetchErrors != 1 || res.Labeled != 3 || res.MealTyped != 2 || !res.Complete {
		t.Fatalf("first run: %s", res)
	}
	if cl.ingredientCalls != 2 { // 3 ingredients at batch size 2
		t.Fatalf("ingredient calls = %d", cl.ingredientCalls)
	}
	got, err := st.SearchMirror(ctx, "lentils", 5)
	if err != nil || len(got) != 1 || got[0].NorishID != "a" {
		t.Fatalf("search = %v %v", got, err)
	}

	// Second run: nothing changed except c now works; unchanged recipes are not refetched.
	n.recipes["c"] = recipe("c", 1, "oats")
	n.fetches = nil
	res, err = s.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Fetched != 1 || len(n.fetches) != 1 || n.fetches[0] != "c" || res.Labeled != 0 {
		t.Fatalf("second run: %s fetches=%v", res, n.fetches)
	}

	// Third run: b bumped, a deleted.
	n.summaries = []norish.RecipeSummary{{ID: "b", Name: "B", Version: 2}, {ID: "c", Name: "C", Version: 1}}
	n.recipes["b"] = recipe("b", 2, "oats", "milk")
	res, err = s.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Fetched != 1 || res.Gone != 1 || res.Labeled != 1 {
		t.Fatalf("third run: %s", res)
	}
	stats, _ := st.Stats(ctx, 0.85)
	if stats.ActiveRecipes != 2 || stats.GoneRecipes != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestIncompleteListingNeverDeletes(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	n := &fakeNorish{complete: true,
		summaries: []norish.RecipeSummary{{ID: "a", Version: 1}, {ID: "b", Version: 1}},
		recipes:   map[string]*norish.Recipe{"a": recipe("a", 1), "b": recipe("b", 1)}}
	s := &Syncer{Norish: n, Store: st}
	if _, err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	n.summaries, n.complete, n.listErr = n.summaries[:1], false, errors.New("page 2 failed")
	res, err := s.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Gone != 0 || res.Complete {
		t.Fatalf("incomplete listing deleted recipes: %s", res)
	}
	n.summaries = nil
	if _, err := s.Run(ctx); err == nil {
		t.Fatal("empty failed listing should be an error")
	}
}

func TestToMirrorOrdersStepsAndIngredients(t *testing.T) {
	m := toMirror(recipe("x", 3, "first-listed", "second-listed"))
	if m.Steps[0] != "first" || m.Ingredients[0].Name != "second-listed" || m.Ingredients[0].Key != "ing-second-listed" {
		t.Fatalf("m = %+v", m)
	}
}
