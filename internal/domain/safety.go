package domain

import "strings"

// Allergen is an allergen family. The set is the EU's 14 regulated
// allergens: precise enough to be enforceable, coarse enough for an
// ingredient classifier to label reliably.
type Allergen string

const (
	AllergenGluten     Allergen = "gluten"
	AllergenCrustacean Allergen = "crustacean"
	AllergenEgg        Allergen = "egg"
	AllergenFish       Allergen = "fish"
	AllergenPeanut     Allergen = "peanut"
	AllergenSoy        Allergen = "soy"
	AllergenDairy      Allergen = "dairy"
	AllergenTreeNut    Allergen = "tree_nut"
	AllergenCelery     Allergen = "celery"
	AllergenMustard    Allergen = "mustard"
	AllergenSesame     Allergen = "sesame"
	AllergenSulphite   Allergen = "sulphite"
	AllergenLupin      Allergen = "lupin"
	AllergenMollusc    Allergen = "mollusc"
)

// Allergens lists every allergen family.
var Allergens = []Allergen{
	AllergenGluten, AllergenCrustacean, AllergenEgg, AllergenFish, AllergenPeanut,
	AllergenSoy, AllergenDairy, AllergenTreeNut, AllergenCelery, AllergenMustard,
	AllergenSesame, AllergenSulphite, AllergenLupin, AllergenMollusc,
}

var allergenAliases = map[string]Allergen{
	"milk": AllergenDairy, "lactose": AllergenDairy, "eggs": AllergenEgg,
	"nuts": AllergenTreeNut, "tree nut": AllergenTreeNut, "tree nuts": AllergenTreeNut,
	"peanuts": AllergenPeanut, "wheat": AllergenGluten, "shellfish": AllergenCrustacean,
	"soya": AllergenSoy, "sulfite": AllergenSulphite, "sulphites": AllergenSulphite,
	"sulfites": AllergenSulphite, "molluscs": AllergenMollusc, "crustaceans": AllergenCrustacean,
}

// ParseAllergen accepts a family name or a common alias ("milk", "nuts").
func ParseAllergen(s string) (Allergen, bool) {
	n := strings.ToLower(strings.TrimSpace(s))
	n2 := strings.ReplaceAll(n, " ", "_")
	for _, a := range Allergens {
		if string(a) == n || string(a) == n2 {
			return a, true
		}
	}
	a, ok := allergenAliases[n]
	return a, ok
}

// AgeConstraint is a pediatric food-safety flag on an ingredient.
type AgeConstraint string

const (
	AgeWholeNuts     AgeConstraint = "whole_nuts"
	AgeHoney         AgeConstraint = "honey"
	AgeRawEggFish    AgeConstraint = "raw_egg_fish"
	AgeAlcohol       AgeConstraint = "alcohol"
	AgeCaffeine      AgeConstraint = "caffeine"
	AgeHighMercury   AgeConstraint = "high_mercury_fish"
	AgeExtremeChilli AgeConstraint = "extreme_chilli"
)

// AgeConstraints lists every constraint.
var AgeConstraints = []AgeConstraint{
	AgeWholeNuts, AgeHoney, AgeRawEggFish, AgeAlcohol, AgeCaffeine, AgeHighMercury, AgeExtremeChilli,
}

// MinAge is the youngest age (years) at which the flagged ingredient is
// considered acceptable.
func (c AgeConstraint) MinAge() float64 {
	switch c {
	case AgeHoney:
		return 1
	case AgeAlcohol:
		return 18
	case AgeCaffeine:
		return 12
	default: // whole nuts, raw egg/fish, high-mercury fish, extreme chilli
		return 5
	}
}

// Valid reports whether c is a known constraint.
func (c AgeConstraint) Valid() bool {
	for _, k := range AgeConstraints {
		if k == c {
			return true
		}
	}
	return false
}

// Valid reports whether a is a known allergen family.
func (a Allergen) Valid() bool {
	for _, k := range Allergens {
		if k == a {
			return true
		}
	}
	return false
}
