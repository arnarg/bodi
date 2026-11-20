package norish

import (
	"context"
	"net/http"
	"net/url"
)

// Tag is a recipe tag.
type Tag struct {
	Name string `json:"name"`
}

// Cuisine is a recipe cuisine.
type Cuisine struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// RecipeSummary is one row of POST /recipes/search.
type RecipeSummary struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Description   *string  `json:"description"`
	URL           *string  `json:"url"`
	Servings      int      `json:"servings"`
	TotalMinutes  *int     `json:"totalMinutes"`
	Categories    []string `json:"categories"`
	Version       int64    `json:"version"`
	Image         *string  `json:"image"`
	Tags          []Tag    `json:"tags"`
	AverageRating *float64 `json:"averageRating"`
	RatingCount   float64  `json:"ratingCount"` // spec types it as number
	CreatedAt     string   `json:"createdAt"`
	UpdatedAt     string   `json:"updatedAt"`
}

// SearchRequest is the body of POST /recipes/search. Zero values are
// omitted, so an empty request lists the default recipe list.
type SearchRequest struct {
	Cursor         int      `json:"cursor,omitempty"` // zero-based offset
	Limit          int      `json:"limit,omitempty"`  // 1..200, default 50
	Search         string   `json:"search,omitempty"`
	SearchFields   []string `json:"searchFields,omitempty"`
	Tags           []string `json:"tags,omitempty"`
	Categories     []string `json:"categories,omitempty"`
	FilterMode     string   `json:"filterMode,omitempty"` // AND | OR
	SortMode       string   `json:"sortMode,omitempty"`   // titleAsc | titleDesc | dateAsc | dateDesc | none
	MinRating      float64  `json:"minRating,omitempty"`
	MaxCookingTime int      `json:"maxCookingTime,omitempty"`
}

// SearchResponse is the response of POST /recipes/search.
type SearchResponse struct {
	Recipes    []RecipeSummary `json:"recipes"`
	Total      int             `json:"total"`
	NextCursor *int            `json:"nextCursor"`
}

// SearchRecipes calls POST /recipes/search.
func (c *Client) SearchRecipes(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	var out SearchResponse
	if err := c.do(ctx, http.MethodPost, "/api/v1/recipes/search", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MaxPageSize is the largest page POST /recipes/search accepts.
const MaxPageSize = 200

// ListAllRecipes pages through the whole library (oldest first, so
// recipes added mid-listing land at the end instead of shifting pages).
// complete is false if the listing stopped early because of an error;
// callers must not infer deletions from an incomplete listing.
func (c *Client) ListAllRecipes(ctx context.Context) (recipes []RecipeSummary, complete bool, err error) {
	cursor := 0
	for {
		page, err := c.SearchRecipes(ctx, SearchRequest{Cursor: cursor, Limit: MaxPageSize, SortMode: "dateAsc"})
		if err != nil {
			return recipes, false, err
		}
		recipes = append(recipes, page.Recipes...)
		if page.NextCursor == nil || len(page.Recipes) == 0 {
			return recipes, true, nil
		}
		if *page.NextCursor <= cursor {
			// Defensive: a non-advancing cursor would loop forever.
			return recipes, false, nil
		}
		cursor = *page.NextCursor
	}
}

// RecipeIngredient is one ingredient line of a recipe.
type RecipeIngredient struct {
	ID             string   `json:"id"`
	Joined         *string  `json:"joined"` // together | alternatives | null
	Amount         *float64 `json:"amount"`
	Unit           *string  `json:"unit"`
	Order          float64  `json:"order"`
	IngredientName string   `json:"ingredientName"`
	IngredientID   *string  `json:"ingredientId"`
}

// Step is one method step.
type Step struct {
	Step  string  `json:"step"`
	Order float64 `json:"order"`
}

// Image is a recipe image.
type Image struct {
	Image string  `json:"image"`
	Order float64 `json:"order"`
}

// Recipe is GET /recipes/{id}.
type Recipe struct {
	ID                string             `json:"id"`
	Name              string             `json:"name"`
	Description       *string            `json:"description"`
	URL               *string            `json:"url"`
	Servings          int                `json:"servings"`
	PrepMinutes       *int               `json:"prepMinutes"`
	CookMinutes       *int               `json:"cookMinutes"`
	TotalMinutes      *int               `json:"totalMinutes"`
	Categories        []string           `json:"categories"`
	Version           int64              `json:"version"`
	RecipeIngredients []RecipeIngredient `json:"recipeIngredients"`
	Steps             []Step             `json:"steps"`
	Tags              []Tag              `json:"tags"`
	Cuisines          []Cuisine          `json:"cuisines"`
	Images            []Image            `json:"images"`
	CreatedAt         string             `json:"createdAt"`
	UpdatedAt         string             `json:"updatedAt"`
}

// GetRecipe calls GET /recipes/{id}.
func (c *Client) GetRecipe(ctx context.Context, id string) (*Recipe, error) {
	var out Recipe
	if err := c.do(ctx, http.MethodGet, "/api/v1/recipes/"+url.PathEscape(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
