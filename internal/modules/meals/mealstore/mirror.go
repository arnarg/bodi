package mealstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/modules/meals/mealstore/queries"
)

// MirrorRecipe is the local projection of one norish recipe (meals spec §4.3).
type MirrorRecipe struct {
	NorishID     string
	Version      int64
	Name         string
	Description  string
	URL          string
	Servings     int
	PrepMinutes  *int
	CookMinutes  *int
	TotalMinutes *int
	Categories   []string // norish spelling
	Tags         []string
	Cuisines     []string
	AvgRating    *float64
	RatingCount  int
	Image        string
	Steps        []string
	Ingredients  []MirrorIngredient
	CreatedAt    string
	UpdatedAt    string
}

// MirrorIngredient is one ingredient line.
type MirrorIngredient struct {
	Key              string // see IngredientKey
	NorishIngredient string // norish ingredientId, or ""
	Name             string
	Amount           *float64
	Unit             string
}

// IngredientKey is the label-cache key for an ingredient line: norish's
// canonical ingredient id where it has one, else the normalized name.
func IngredientKey(norishID, name string) string {
	if norishID != "" {
		return norishID
	}
	return "name:" + strings.Join(strings.Fields(strings.ToLower(name)), " ")
}

// MirrorVersion is the stored version and status of a recipe.
type MirrorVersion struct {
	Version int64
	Gone    bool
}

// MirrorVersions returns every mirrored recipe's version, keyed by norish id.
func (s *Store) MirrorVersions(ctx context.Context) (map[string]MirrorVersion, error) {
	rows, err := s.q.ListMirrorVersions(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]MirrorVersion, len(rows))
	for _, r := range rows {
		out[r.NorishID] = MirrorVersion{Version: r.Version, Gone: r.Status == "gone"}
	}
	return out, nil
}

// SaveMirrorRecipe upserts a recipe with its ingredients and FTS row in one
// transaction.
//
// Meal types: when norish has categories they are authoritative and
// replace any classified meal types; when it has none, previously
// classified meal types survive the update (classification is per recipe,
// not per version).
func (s *Store) SaveMirrorRecipe(ctx context.Context, r MirrorRecipe) error {
	var mealTypes, mealSource *string
	if mt := mealTypesFromCategories(r.Categories); len(mt) > 0 {
		j := mustJSON(mt)
		src := "norish"
		mealTypes, mealSource = &j, &src
	}
	return s.tx(ctx, func(q *queries.Queries, tx *sql.Tx) error {
		err := q.UpsertMirrorRecipe(ctx, queries.UpsertMirrorRecipeParams{
			NorishID: r.NorishID, Version: r.Version, Name: r.Name, Description: r.Description, Url: r.URL,
			Servings: int64(r.Servings), PrepMinutes: i64(r.PrepMinutes), CookMinutes: i64(r.CookMinutes),
			TotalMinutes: i64(r.TotalMinutes), CategoriesJson: mustJSON(nz(r.Categories)),
			TagsJson: mustJSON(nz(r.Tags)), CuisinesJson: mustJSON(nz(r.Cuisines)), AvgRating: r.AvgRating,
			RatingCount: int64(r.RatingCount), Image: r.Image, StepsText: strings.Join(r.Steps, "\n\n"),
			MealTypesJson: mealTypes, MealTypesSource: mealSource, NorishCreatedAt: r.CreatedAt,
			NorishUpdatedAt: r.UpdatedAt, SyncedAt: s.ts(),
		})
		if err != nil {
			return err
		}
		if err := q.DeleteMirrorIngredients(ctx, r.NorishID); err != nil {
			return err
		}
		names := make([]string, 0, len(r.Ingredients))
		for i, ing := range r.Ingredients {
			if err := q.InsertMirrorIngredient(ctx, queries.InsertMirrorIngredientParams{
				NorishRecipeID: r.NorishID, Ord: int64(i), IngredientKey: ing.Key,
				NorishIngredientID: nonEmpty(ing.NorishIngredient), Name: ing.Name, Amount: ing.Amount,
				Unit: nonEmpty(ing.Unit),
			}); err != nil {
				return err
			}
			names = append(names, ing.Name)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM mirror_fts WHERE norish_id = ?`, r.NorishID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO mirror_fts (norish_id, name, tags, cuisines, ingredients) VALUES (?, ?, ?, ?, ?)`,
			r.NorishID, r.Name, strings.Join(r.Tags, " "), strings.Join(r.Cuisines, " "), strings.Join(names, " "))
		return err
	})
}

// UpdateMirrorListing refreshes fields that change without a version bump.
func (s *Store) UpdateMirrorListing(ctx context.Context, id string, avgRating *float64, ratingCount int, image string) error {
	return s.q.UpdateMirrorListingFields(ctx, queries.UpdateMirrorListingFieldsParams{
		AvgRating: avgRating, RatingCount: int64(ratingCount), Image: image, NorishID: id,
	})
}

// MarkMirrorGone marks a recipe deleted in norish and drops it from search.
func (s *Store) MarkMirrorGone(ctx context.Context, id string) error {
	return s.tx(ctx, func(q *queries.Queries, tx *sql.Tx) error {
		if err := q.MarkMirrorRecipeGone(ctx, queries.MarkMirrorRecipeGoneParams{SyncedAt: s.ts(), NorishID: id}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM mirror_fts WHERE norish_id = ?`, id)
		return err
	})
}

// SearchHit is one FTS result.
type SearchHit struct {
	NorishID string
	Name     string
}

// SearchMirror runs a full-text query over active recipes (name, tags,
// cuisines, ingredient names). Terms are quoted and ANDed, so user text is
// never interpreted as FTS syntax.
func (s *Store) SearchMirror(ctx context.Context, text string, limit int) ([]SearchHit, error) {
	var terms []string
	for f := range strings.FieldsSeq(text) {
		f = strings.ReplaceAll(f, `"`, "")
		if f != "" {
			terms = append(terms, `"`+f+`"*`)
		}
	}
	if len(terms) == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT f.norish_id, r.name FROM mirror_fts f
		JOIN mirror_recipes r ON r.norish_id = f.norish_id
		WHERE mirror_fts MATCH ? AND r.status = 'active'
		ORDER BY bm25(mirror_fts) LIMIT ?`, strings.Join(terms, " "), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SearchHit
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.NorishID, &h.Name); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// MirrorStats summarizes the mirror for status replies.
type MirrorStats = queries.MirrorStatsRow

// Stats returns mirror counts; threshold marks labels as uncertain.
func (s *Store) Stats(ctx context.Context, threshold float64) (MirrorStats, error) {
	return s.q.MirrorStats(ctx, threshold)
}

// ---- labels ---------------------------------------------------------------

// UnlabeledIngredient is an ingredient awaiting classification.
type UnlabeledIngredient struct {
	Key           string
	Name          string
	ExampleRecipe string
}

// UnlabeledIngredients returns up to limit ingredients used by active
// recipes that have no label yet.
func (s *Store) UnlabeledIngredients(ctx context.Context, limit int) ([]UnlabeledIngredient, error) {
	rows, err := s.q.ListUnlabeledIngredients(ctx, int64(limit))
	if err != nil {
		return nil, err
	}
	out := make([]UnlabeledIngredient, 0, len(rows))
	for _, r := range rows {
		out = append(out, UnlabeledIngredient{Key: r.IngredientKey, Name: r.Name, ExampleRecipe: r.ExampleRecipe})
	}
	return out, nil
}

// IngredientLabel is a cached classification (meals spec §6.5).
type IngredientLabel struct {
	Key           string
	Name          string
	Diet          domain.DietLabel // "" = unknown
	Allergens     []domain.Allergen
	AgeSafety     []domain.AgeConstraint
	Confidence    float64
	Human         bool
	Model         string
	PromptVersion string
}

// SaveModelLabels stores model labels; human-confirmed rows are kept.
func (s *Store) SaveModelLabels(ctx context.Context, labels []IngredientLabel) error {
	return s.tx(ctx, func(q *queries.Queries, _ *sql.Tx) error {
		for _, l := range labels {
			var diet *string
			if l.Diet != "" {
				d := string(l.Diet)
				diet = &d
			}
			if err := q.UpsertModelIngredientLabel(ctx, queries.UpsertModelIngredientLabelParams{
				IngredientKey: l.Key, Name: l.Name, DietLabel: diet,
				AllergensJson: mustJSON(nz(l.Allergens)), AgeSafetyJson: mustJSON(nz(l.AgeSafety)),
				Confidence: l.Confidence, Model: l.Model, PromptVersion: l.PromptVersion, ClassifiedAt: s.ts(),
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// IngredientLabel returns the cached label for key.
func (s *Store) IngredientLabel(ctx context.Context, key string) (IngredientLabel, bool, error) {
	r, err := s.q.GetIngredientLabel(ctx, key)
	if err == sql.ErrNoRows {
		return IngredientLabel{}, false, nil
	}
	if err != nil {
		return IngredientLabel{}, false, err
	}
	l := IngredientLabel{Key: r.IngredientKey, Name: r.Name, Confidence: r.Confidence, Human: r.Source == "human",
		Model: r.Model, PromptVersion: r.PromptVersion}
	if r.DietLabel != nil {
		l.Diet, _ = domain.ParseDietLabel(*r.DietLabel)
	}
	_ = json.Unmarshal([]byte(r.AllergensJson), &l.Allergens)
	_ = json.Unmarshal([]byte(r.AgeSafetyJson), &l.AgeSafety)
	return l, true, nil
}

// RecipeForMealTypes is a recipe awaiting meal-type classification.
type RecipeForMealTypes struct {
	NorishID    string
	Name        string
	Description string
	Ingredients []string
}

// RecipesNeedingMealTypes returns active recipes with neither norish
// categories nor classified meal types.
func (s *Store) RecipesNeedingMealTypes(ctx context.Context, limit int) ([]RecipeForMealTypes, error) {
	rows, err := s.q.ListRecipesNeedingMealTypes(ctx, int64(limit))
	if err != nil {
		return nil, err
	}
	out := make([]RecipeForMealTypes, 0, len(rows))
	for _, r := range rows {
		ings, err := s.q.ListMirrorIngredients(ctx, r.NorishID)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(ings))
		for _, i := range ings {
			names = append(names, i.Name)
		}
		out = append(out, RecipeForMealTypes{NorishID: r.NorishID, Name: r.Name, Description: r.Description, Ingredients: names})
	}
	return out, nil
}

// SetMealTypes stores classified meal types (ignored if norish categories
// have appeared since).
func (s *Store) SetMealTypes(ctx context.Context, id string, types []domain.MealType) error {
	j := mustJSON(nz(types))
	return s.q.SetClassifiedMealTypes(ctx, queries.SetClassifiedMealTypesParams{MealTypesJson: &j, NorishID: id})
}

func mealTypesFromCategories(cats []string) []domain.MealType {
	var out []domain.MealType
	for _, c := range cats {
		if m, ok := domain.ParseMealType(c); ok {
			out = append(out, m)
		}
	}
	return out
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only called with plain slices/maps
	}
	return string(b)
}

// nz turns a nil slice into an empty one so it encodes as [] not null.
func nz[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func i64(p *int) *int64 {
	if p == nil {
		return nil
	}
	v := int64(*p)
	return &v
}
