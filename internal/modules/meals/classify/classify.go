// Package classify labels ingredients (diet tier, allergen families,
// pediatric age-safety) and recipes (meal types) with a cheap model's
// structured output (meals spec §6.5). Results are cached by the caller; the
// planner and validator never call a model.
//
// Safety posture: the model reports its own confidence, which is less
// calibrated than a dedicated decision model. So with Passes=2 every batch
// runs twice and the two answers are merged to the stricter reading, and a
// diet disagreement zeroes confidence, which quarantines the ingredient
// until a human answers.
package classify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/modules/meals/mealstore"
	"github.com/arnarg/bodi/internal/store"
)

// PromptVersion is stored on every label; bump it when prompts or schemas
// change so a re-sweep can target stale labels.
const PromptVersion = "1"

// RunRecorder persists a model run (store.RecordAgentRun in production).
type RunRecorder func(ctx context.Context, r store.AgentRun)

// Classifier runs classification batches.
type Classifier struct {
	Model   llm.Model
	ModelID string
	Passes  int // 1 or 2
	Record  RunRecorder
}

// ---- ingredients ----------------------------------------------------------

type ingredientAnswer struct {
	Index         int      `json:"index"`
	Diet          string   `json:"diet"`
	AnimalFlesh   bool     `json:"animal_flesh"`
	AnimalProduct bool     `json:"animal_product"`
	Allergens     []string `json:"allergens"`
	AgeSafety     []string `json:"age_safety"`
	Confidence    float64  `json:"confidence"`
}

type ingredientBatch struct {
	Ingredients []ingredientAnswer `json:"ingredients"`
}

const ingredientSystem = `You label cooking ingredients for a household meal planner. The labels gate food safety, so when unsure, choose the stricter reading and lower your confidence.

For each ingredient (identified by "index"), answer:
- diet: the single strictest diet tier the ingredient fully complies with. "vegan" = no animal products at all. "vegetarian" = contains dairy, egg or honey but no animal flesh. "pescetarian" = contains fish or seafood but no other meat. "meat" = contains any other animal flesh, or animal-derived products like gelatin, lard, meat stock or anchovy-based sauces. Consider what commercial versions typically contain (e.g. Worcestershire sauce usually contains anchovies). Traditional parmesan and pecorino use animal rennet: label them vegetarian but with confidence below 0.5 so a human decides.
- animal_flesh: does it contain any meat, fish or seafood?
- animal_product: does it contain dairy, egg or honey?
- allergens: every allergen family it contains or very commonly contains (EU 14: gluten, crustacean, egg, fish, peanut, soy, dairy, tree_nut, celery, mustard, sesame, sulphite, lupin, mollusc). Empty if none.
- age_safety: pediatric food-safety flags: whole_nuts (whole nuts/large seeds, choking risk under 5), honey (under 1), raw_egg_fish (typically eaten raw or undercooked), alcohol, caffeine, high_mercury_fish, extreme_chilli. Empty if none.
- confidence: 0..1, your confidence that ALL of the above are right for this ingredient as typically bought.

Answer every index exactly once.`

func ingredientSchema() json.RawMessage {
	return mustSchema(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"ingredients"},
		"properties": map[string]any{
			"ingredients": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"index", "diet", "animal_flesh", "animal_product", "allergens", "age_safety", "confidence"},
					"properties": map[string]any{
						"index":          map[string]any{"type": "integer"},
						"diet":           map[string]any{"type": "string", "enum": enumOf(domain.DietLabels)},
						"animal_flesh":   map[string]any{"type": "boolean"},
						"animal_product": map[string]any{"type": "boolean"},
						"allergens":      map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": enumOf(domain.Allergens)}},
						"age_safety":     map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": enumOf(domain.AgeConstraints)}},
						"confidence":     map[string]any{"type": "number"},
					},
				},
			},
		},
	})
}

// Ingredients labels a batch. Ingredients the model skipped or answered
// invalidly are omitted from the result (they stay unlabeled and are
// retried on the next sync).
func (c *Classifier) Ingredients(ctx context.Context, items []mealstore.UnlabeledIngredient) ([]mealstore.IngredientLabel, error) {
	if len(items) == 0 {
		return nil, nil
	}
	var user strings.Builder
	user.WriteString("Ingredients:\n")
	for i, it := range items {
		fmt.Fprintf(&user, "%d. %s (used in: %s)\n", i, it.Name, it.ExampleRecipe)
	}
	msgs := []llm.Message{{Role: llm.RoleSystem, Content: ingredientSystem}, {Role: llm.RoleUser, Content: user.String()}}

	passes := make([]map[int]mealstore.IngredientLabel, 0, c.passes())
	for p := 0; p < c.passes(); p++ {
		var batch ingredientBatch
		if err := c.runJSON(ctx, "classify_ingredients", fmt.Sprintf("%d ingredients, pass %d", len(items), p+1),
			msgs, "ingredient_labels", ingredientSchema(), &batch); err != nil {
			return nil, err
		}
		passes = append(passes, c.parseIngredients(items, batch))
	}

	out := make([]mealstore.IngredientLabel, 0, len(items))
	for i := range items {
		l, ok := mergeLabels(passes, i)
		if ok {
			out = append(out, l)
		}
	}
	return out, nil
}

func (c *Classifier) parseIngredients(items []mealstore.UnlabeledIngredient, b ingredientBatch) map[int]mealstore.IngredientLabel {
	out := map[int]mealstore.IngredientLabel{}
	seen := map[int]int{}
	for _, a := range b.Ingredients {
		seen[a.Index]++
	}
	for _, a := range b.Ingredients {
		if a.Index < 0 || a.Index >= len(items) || seen[a.Index] > 1 {
			continue // out of range or ambiguous duplicate: treat as unanswered
		}
		diet, ok := domain.ParseDietLabel(a.Diet)
		if !ok {
			continue
		}
		// The two guards may only make the label stricter: any flesh means
		// at most pescetarian; any animal product means at most vegetarian.
		if a.AnimalFlesh && diet.Rank() > domain.DietPescetarian.Rank() {
			diet = domain.DietPescetarian
		}
		if a.AnimalProduct && diet == domain.DietVegan {
			diet = domain.DietVegetarian
		}
		l := mealstore.IngredientLabel{
			Key: items[a.Index].Key, Name: items[a.Index].Name, Diet: diet,
			Confidence: clamp01(a.Confidence), Model: c.ModelID, PromptVersion: PromptVersion,
		}
		for _, s := range a.Allergens {
			if al, ok := domain.ParseAllergen(s); ok && !slices.Contains(l.Allergens, al) {
				l.Allergens = append(l.Allergens, al)
			}
		}
		for _, s := range a.AgeSafety {
			if ac := domain.AgeConstraint(s); ac.Valid() && !slices.Contains(l.AgeSafety, ac) {
				l.AgeSafety = append(l.AgeSafety, ac)
			}
		}
		out[a.Index] = l
	}
	return out
}

// mergeLabels combines the passes for item i: it must be answered in every
// pass; diet takes the strictest reading (lowest rank) and a disagreement
// zeroes confidence; allergens and age flags are unioned; confidence is
// the minimum.
func mergeLabels(passes []map[int]mealstore.IngredientLabel, i int) (mealstore.IngredientLabel, bool) {
	var out mealstore.IngredientLabel
	for p, m := range passes {
		l, ok := m[i]
		if !ok {
			return mealstore.IngredientLabel{}, false
		}
		if p == 0 {
			out = l
			continue
		}
		if l.Diet != out.Diet {
			out.Confidence = 0
			if l.Diet.Rank() < out.Diet.Rank() {
				out.Diet = l.Diet
			}
		}
		out.Confidence = min(out.Confidence, l.Confidence)
		for _, a := range l.Allergens {
			if !slices.Contains(out.Allergens, a) {
				out.Allergens = append(out.Allergens, a)
			}
		}
		for _, a := range l.AgeSafety {
			if !slices.Contains(out.AgeSafety, a) {
				out.AgeSafety = append(out.AgeSafety, a)
			}
		}
	}
	return out, true
}

// ---- meal types -----------------------------------------------------------

type mealTypeBatch struct {
	Recipes []struct {
		Index     int      `json:"index"`
		MealTypes []string `json:"meal_types"`
	} `json:"recipes"`
}

const mealTypeSystem = `You decide which meals of the day a recipe suits, for a household meal planner that plans breakfast, lunch and dinner.

For each recipe (identified by "index"), list every meal it would reasonably be served as: breakfast, lunch, dinner, snack. A main course usually suits lunch and dinner. Porridge, pancakes and egg dishes often suit breakfast (and maybe lunch). Desserts, baking and nibbles are snack. Answer every index exactly once with at least one meal type.`

func mealTypeSchema() json.RawMessage {
	return mustSchema(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"recipes"},
		"properties": map[string]any{
			"recipes": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"index", "meal_types"},
					"properties": map[string]any{
						"index":      map[string]any{"type": "integer"},
						"meal_types": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": enumOf(domain.MealTypes)}},
					},
				},
			},
		},
	})
}

// MealTypes classifies recipes; unanswered recipes are omitted. A single
// pass is enough: meal type is a soft planning hint, not a safety label.
func (c *Classifier) MealTypes(ctx context.Context, recipes []mealstore.RecipeForMealTypes) (map[string][]domain.MealType, error) {
	if len(recipes) == 0 {
		return nil, nil
	}
	var user strings.Builder
	user.WriteString("Recipes:\n")
	for i, r := range recipes {
		ings := r.Ingredients
		if len(ings) > 15 {
			ings = ings[:15]
		}
		fmt.Fprintf(&user, "%d. %s", i, r.Name)
		if d := strings.TrimSpace(r.Description); d != "" {
			if len(d) > 200 {
				d = d[:200] + "…"
			}
			fmt.Fprintf(&user, " — %s", d)
		}
		fmt.Fprintf(&user, " [ingredients: %s]\n", strings.Join(ings, ", "))
	}
	msgs := []llm.Message{{Role: llm.RoleSystem, Content: mealTypeSystem}, {Role: llm.RoleUser, Content: user.String()}}
	var batch mealTypeBatch
	if err := c.runJSON(ctx, "classify_meal_types", fmt.Sprintf("%d recipes", len(recipes)),
		msgs, "meal_types", mealTypeSchema(), &batch); err != nil {
		return nil, err
	}
	out := map[string][]domain.MealType{}
	for _, r := range batch.Recipes {
		if r.Index < 0 || r.Index >= len(recipes) {
			continue
		}
		var types []domain.MealType
		for _, s := range r.MealTypes {
			if m, ok := domain.ParseMealType(s); ok && !slices.Contains(types, m) {
				types = append(types, m)
			}
		}
		if len(types) > 0 {
			out[recipes[r.Index].NorishID] = types
		}
	}
	return out, nil
}

// ---- shared ---------------------------------------------------------------

func (c *Classifier) passes() int {
	if c.Passes == 2 {
		return 2
	}
	return 1
}

// runJSON calls the model, records the run and decodes into out.
func (c *Classifier) runJSON(ctx context.Context, kind, summary string, msgs []llm.Message, name string, schema json.RawMessage, out any) error {
	if c.ModelID == "" {
		return errors.New("classify: no model configured (llm.models.classify)")
	}
	start := time.Now()
	raw, usage, err := c.Model.CompleteJSON(ctx, c.ModelID, msgs, name, schema)
	if err == nil {
		if derr := json.Unmarshal([]byte(raw), out); derr != nil {
			err = fmt.Errorf("classify: decode %s: %w", name, derr)
		}
	}
	if c.Record != nil {
		c.Record(ctx, store.AgentRun{
			Kind: kind, Trigger: "mirror_sync", Model: c.ModelID, InputSummary: summary,
			Transcript: map[string]any{"messages": msgs, "response": raw},
			TokensIn:   usage.TokensIn, TokensOut: usage.TokensOut, Duration: time.Since(start), Err: err,
		})
	}
	return err
}

func enumOf[T ~string](vals []T) []string {
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = string(v)
	}
	return out
}

func mustSchema(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func clamp01(f float64) float64 { return max(0, min(1, f)) }
