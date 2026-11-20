// Package mirror keeps mealer's local projection of the norish recipe
// library current and labelled (meals spec §4.3, §6.5).
package mirror

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/modules/meals/mealstore"
	"github.com/arnarg/bodi/internal/modules/meals/norish"
)

// Norish is the part of the norish client the syncer needs.
type Norish interface {
	ListAllRecipes(ctx context.Context) ([]norish.RecipeSummary, bool, error)
	GetRecipe(ctx context.Context, id string) (*norish.Recipe, error)
}

// Classifier labels ingredients and recipes; nil disables labelling.
type Classifier interface {
	Ingredients(ctx context.Context, items []mealstore.UnlabeledIngredient) ([]mealstore.IngredientLabel, error)
	MealTypes(ctx context.Context, recipes []mealstore.RecipeForMealTypes) (map[string][]domain.MealType, error)
}

// Syncer runs mirror syncs. Run is safe to call concurrently; overlapping
// calls wait for the running one instead of syncing twice.
type Syncer struct {
	Norish     Norish
	Store      *mealstore.Store
	Classifier Classifier // may be nil
	BatchSize  int
	Log        *slog.Logger

	mu sync.Mutex
}

// Result summarizes one sync.
type Result struct {
	Listed      int
	Complete    bool // the listing covered the whole library
	Fetched     int  // new or changed recipes fetched in full
	Gone        int  // recipes marked deleted
	FetchErrors int
	Labeled     int // ingredients labelled this run
	MealTyped   int // recipes given meal types this run
	LabelErr    error
}

func (r Result) String() string {
	s := fmt.Sprintf("listed=%d complete=%v fetched=%d gone=%d fetch_errors=%d labeled=%d meal_typed=%d",
		r.Listed, r.Complete, r.Fetched, r.Gone, r.FetchErrors, r.Labeled, r.MealTyped)
	if r.LabelErr != nil {
		s += " label_error=" + r.LabelErr.Error()
	}
	return s
}

// maxLabelBatches bounds classification work per sync so one run can't
// spend unboundedly on a huge first import; the rest continues next run.
const maxLabelBatches = 50

// Run lists the library, fetches new/changed recipes, marks deletions and
// labels whatever is still unlabelled.
func (s *Syncer) Run(ctx context.Context) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	log := s.logger()

	var res Result
	summaries, complete, listErr := s.Norish.ListAllRecipes(ctx)
	res.Listed, res.Complete = len(summaries), complete && listErr == nil
	if listErr != nil {
		if len(summaries) == 0 {
			return res, fmt.Errorf("list recipes: %w", listErr)
		}
		log.Warn("recipe listing incomplete; syncing what was listed", "listed", len(summaries), "err", listErr)
	}

	stored, err := s.Store.MirrorVersions(ctx)
	if err != nil {
		return res, err
	}
	listed := make(map[string]bool, len(summaries))
	for _, sum := range summaries {
		listed[sum.ID] = true
		have, ok := stored[sum.ID]
		if ok && !have.Gone && have.Version == sum.Version {
			if err := s.Store.UpdateMirrorListing(ctx, sum.ID, sum.AverageRating, int(sum.RatingCount), deref(sum.Image)); err != nil {
				return res, err
			}
			continue
		}
		full, err := s.Norish.GetRecipe(ctx, sum.ID)
		if err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			// Leave the stored version alone so the next run retries.
			res.FetchErrors++
			log.Warn("fetch recipe failed", "id", sum.ID, "name", sum.Name, "err", err)
			continue
		}
		mr := toMirror(full)
		mr.AvgRating, mr.RatingCount, mr.Image = sum.AverageRating, int(sum.RatingCount), deref(sum.Image)
		if err := s.Store.SaveMirrorRecipe(ctx, mr); err != nil {
			return res, fmt.Errorf("save recipe %s: %w", sum.ID, err)
		}
		res.Fetched++
	}

	// Deletions only from a complete listing: a partial one would make
	// everything after the failure look deleted.
	if res.Complete {
		for id, have := range stored {
			if !have.Gone && !listed[id] {
				if err := s.Store.MarkMirrorGone(ctx, id); err != nil {
					return res, err
				}
				res.Gone++
			}
		}
	}

	if s.Classifier != nil {
		res.Labeled, res.MealTyped, res.LabelErr = s.label(ctx)
		if res.LabelErr != nil {
			log.Warn("labelling incomplete", "err", res.LabelErr)
		}
	}
	return res, nil
}

func (s *Syncer) label(ctx context.Context) (labeled, typed int, err error) {
	n := s.BatchSize
	if n <= 0 {
		n = 40
	}
	for range maxLabelBatches {
		items, err := s.Store.UnlabeledIngredients(ctx, n)
		if err != nil || len(items) == 0 {
			break
		}
		labels, cerr := s.Classifier.Ingredients(ctx, items)
		if cerr != nil {
			return labeled, typed, fmt.Errorf("classify ingredients: %w", cerr)
		}
		if err := s.Store.SaveModelLabels(ctx, labels); err != nil {
			return labeled, typed, err
		}
		labeled += len(labels)
		if len(labels) == 0 {
			// The model answered nothing usable; don't spin on the same batch.
			return labeled, typed, errors.New("classifier returned no usable labels")
		}
	}
	for range maxLabelBatches {
		recipes, err := s.Store.RecipesNeedingMealTypes(ctx, n)
		if err != nil || len(recipes) == 0 {
			break
		}
		types, cerr := s.Classifier.MealTypes(ctx, recipes)
		if cerr != nil {
			return labeled, typed, fmt.Errorf("classify meal types: %w", cerr)
		}
		for id, t := range types {
			if err := s.Store.SetMealTypes(ctx, id, t); err != nil {
				return labeled, typed, err
			}
		}
		typed += len(types)
		if len(types) == 0 {
			return labeled, typed, errors.New("classifier returned no usable meal types")
		}
	}
	return labeled, typed, nil
}

func (s *Syncer) logger() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func toMirror(r *norish.Recipe) mealstore.MirrorRecipe {
	m := mealstore.MirrorRecipe{
		NorishID: r.ID, Version: r.Version, Name: r.Name, Description: deref(r.Description), URL: deref(r.URL),
		Servings: r.Servings, PrepMinutes: r.PrepMinutes, CookMinutes: r.CookMinutes, TotalMinutes: r.TotalMinutes,
		Categories: r.Categories, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
	for _, t := range r.Tags {
		m.Tags = append(m.Tags, t.Name)
	}
	for _, c := range r.Cuisines {
		m.Cuisines = append(m.Cuisines, c.Name)
	}
	steps := slices.Clone(r.Steps)
	slices.SortStableFunc(steps, func(a, b norish.Step) int { return cmp.Compare(a.Order, b.Order) })
	for _, st := range steps {
		m.Steps = append(m.Steps, st.Step)
	}
	ings := slices.Clone(r.RecipeIngredients)
	slices.SortStableFunc(ings, func(a, b norish.RecipeIngredient) int { return cmp.Compare(a.Order, b.Order) })
	for _, i := range ings {
		id := deref(i.IngredientID)
		m.Ingredients = append(m.Ingredients, mealstore.MirrorIngredient{
			Key: mealstore.IngredientKey(id, i.IngredientName), NorishIngredient: id, Name: i.IngredientName,
			Amount: i.Amount, Unit: deref(i.Unit),
		})
	}
	return m
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
