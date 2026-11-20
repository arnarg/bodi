package mealstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/arnarg/bodi/internal/domain"
)

// RecipeDetail is a mirrored recipe with its ingredients and their labels.
type RecipeDetail struct {
	NorishID     string
	Name         string
	Description  string
	URL          string
	Servings     int
	TotalMinutes *int64
	Categories   []string
	Tags         []string
	Cuisines     []string
	MealTypes    []domain.MealType
	AvgRating    *float64
	Steps        string
	Gone         bool
	Ingredients  []IngredientDetail
}

// IngredientDetail is one ingredient line with its cached label, if any.
type IngredientDetail struct {
	Name   string
	Amount *float64
	Unit   string
	Label  *IngredientLabel
}

// Recipe returns a recipe by norish id; false if it isn't mirrored.
func (s *Store) Recipe(ctx context.Context, id string) (RecipeDetail, bool, error) {
	r, err := s.q.GetMirrorRecipe(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return RecipeDetail{}, false, nil
	}
	if err != nil {
		return RecipeDetail{}, false, err
	}
	d := RecipeDetail{
		NorishID: r.NorishID, Name: r.Name, Description: r.Description, URL: r.Url, Servings: int(r.Servings),
		TotalMinutes: r.TotalMinutes, AvgRating: r.AvgRating, Steps: r.StepsText, Gone: r.Status == "gone",
	}
	_ = json.Unmarshal([]byte(r.CategoriesJson), &d.Categories)
	_ = json.Unmarshal([]byte(r.TagsJson), &d.Tags)
	_ = json.Unmarshal([]byte(r.CuisinesJson), &d.Cuisines)
	if r.MealTypesJson != nil {
		_ = json.Unmarshal([]byte(*r.MealTypesJson), &d.MealTypes)
	}
	ings, err := s.q.ListMirrorIngredients(ctx, id)
	if err != nil {
		return RecipeDetail{}, false, err
	}
	for _, i := range ings {
		det := IngredientDetail{Name: i.Name, Amount: i.Amount, Unit: deref(i.Unit)}
		l, ok, err := s.IngredientLabel(ctx, i.IngredientKey)
		if err != nil {
			return RecipeDetail{}, false, err
		}
		if ok {
			det.Label = &l
		}
		d.Ingredients = append(d.Ingredients, det)
	}
	return d, true, nil
}

// FindRecipe resolves a recipe by norish id, or else by exact
// (case-insensitive) name among active recipes.
func (s *Store) FindRecipe(ctx context.Context, idOrName string) (RecipeDetail, bool, error) {
	if d, ok, err := s.Recipe(ctx, idOrName); ok || err != nil {
		return d, ok, err
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT norish_id FROM mirror_recipes WHERE name = ? COLLATE NOCASE AND status = 'active' LIMIT 1`,
		strings.TrimSpace(idOrName)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return RecipeDetail{}, false, nil
	}
	if err != nil {
		return RecipeDetail{}, false, err
	}
	return s.Recipe(ctx, id)
}
