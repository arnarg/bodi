package meals

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/modules/meals/mealstore"
)

// Assessment is the deterministic safety verdict for one recipe and the
// household. The model reports it; it never decides it.
type Assessment struct {
	Safe      bool     `json:"safe"`
	Problems  []string `json:"problems,omitempty"`  // hard: diet, allergy, age safety
	Uncertain []string `json:"uncertain,omitempty"` // unlabelled or low-confidence ingredients
}

// Assess checks every ingredient against the household diet and each
// member's allergies, personal diet and age. Unknown labels fail closed:
// they make the recipe uncertain, never safe.
func Assess(d mealstore.RecipeDetail, diet domain.DietLabel, people []domain.Person, now time.Time, threshold float64) Assessment {
	var a Assessment
	add := func(list *[]string, s string) {
		if !slices.Contains(*list, s) {
			*list = append(*list, s)
		}
	}
	for _, ing := range d.Ingredients {
		l := ing.Label
		if l == nil || l.Diet == "" || (!l.Human && l.Confidence < threshold) {
			add(&a.Uncertain, ing.Name)
			continue
		}
		if !l.Diet.Satisfies(diet) {
			add(&a.Problems, fmt.Sprintf("%s is %s, the household eats %s", ing.Name, l.Diet, diet))
		}
		for _, p := range people {
			if p.DietOverride != "" && !l.Diet.Satisfies(p.DietOverride) {
				add(&a.Problems, fmt.Sprintf("%s is %s, %s eats %s", ing.Name, l.Diet, p.Name, p.DietOverride))
			}
			for _, al := range l.Allergens {
				if slices.Contains(p.Allergies, al) {
					add(&a.Problems, fmt.Sprintf("%s contains %s (%s is allergic)", ing.Name, strings.ReplaceAll(string(al), "_", " "), p.Name))
				}
			}
			if age, ok := p.AgeYears(now); ok {
				for _, c := range l.AgeSafety {
					if age < c.MinAge() {
						add(&a.Problems, fmt.Sprintf("%s: %s is not advised under %g (%s is %d)", ing.Name,
							strings.ReplaceAll(string(c), "_", " "), c.MinAge(), p.Name, int(age)))
					}
				}
			}
		}
	}
	a.Safe = len(a.Problems) == 0 && len(a.Uncertain) == 0
	return a
}
