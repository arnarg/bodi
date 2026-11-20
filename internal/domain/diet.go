// Package domain holds transport- and storage-neutral types shared across
// mealer: diets, allergens, age-safety constraints, meal types and persons.
package domain

import "strings"

// DietLabel is the single strictest tier an ingredient (or diet) fully
// complies with: meat ⊃ pescetarian ⊃ vegetarian ⊃ vegan (design §6.4,
// carried over from meallm §4.6).
type DietLabel string

const (
	DietMeat        DietLabel = "meat"
	DietPescetarian DietLabel = "pescetarian"
	DietVegetarian  DietLabel = "vegetarian"
	DietVegan       DietLabel = "vegan"
)

// DietLabels lists every valid label, loosest first.
var DietLabels = []DietLabel{DietMeat, DietPescetarian, DietVegetarian, DietVegan}

// Rank orders labels so diet compliance is one integer comparison:
// ok ⇔ rank(recipe) ≥ rank(diet). Unknown labels rank below everything,
// so an unlabeled ingredient fails every diet (fail closed).
func (l DietLabel) Rank() int {
	switch l {
	case DietVegan:
		return 3
	case DietVegetarian:
		return 2
	case DietPescetarian:
		return 1
	case DietMeat:
		return 0
	default:
		return -1
	}
}

// Satisfies reports whether food labelled l is acceptable to someone
// following diet.
func (l DietLabel) Satisfies(diet DietLabel) bool {
	return l.Rank() >= 0 && l.Rank() >= diet.Rank()
}

// ParseDietLabel parses a label case-insensitively.
func ParseDietLabel(s string) (DietLabel, bool) {
	l := DietLabel(strings.ToLower(strings.TrimSpace(s)))
	if l.Rank() < 0 {
		return "", false
	}
	return l, true
}

// Strictest returns the more restrictive of two diets; an invalid label
// loses to a valid one.
func Strictest(a, b DietLabel) DietLabel {
	if b.Rank() > a.Rank() {
		return b
	}
	return a
}
