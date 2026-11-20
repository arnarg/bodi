package meals

import (
	"strings"
	"testing"
	"time"

	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/modules/meals/mealstore"
)

func TestAssess(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	bd := now.AddDate(-4, 0, 0)
	people := []domain.Person{
		{Name: "Arnar", Role: domain.RoleAdult},
		{Name: "Leo", Role: domain.RoleChild, Birthdate: &bd, Allergies: []domain.Allergen{domain.AllergenPeanut}},
	}
	lab := func(diet domain.DietLabel, conf float64, al []domain.Allergen, age []domain.AgeConstraint) *mealstore.IngredientLabel {
		return &mealstore.IngredientLabel{Diet: diet, Confidence: conf, Allergens: al, AgeSafety: age}
	}
	r := mealstore.RecipeDetail{Ingredients: []mealstore.IngredientDetail{
		{Name: "lentils", Label: lab(domain.DietVegan, 0.99, nil, nil)},
		{Name: "satay sauce", Label: lab(domain.DietVegan, 0.95, []domain.Allergen{domain.AllergenPeanut}, nil)},
		{Name: "whole cashews", Label: lab(domain.DietVegan, 0.95, []domain.Allergen{domain.AllergenTreeNut}, []domain.AgeConstraint{domain.AgeWholeNuts})},
		{Name: "chicken", Label: lab(domain.DietMeat, 0.99, nil, nil)},
		{Name: "mystery spice", Label: lab(domain.DietVegan, 0.5, nil, nil)},
		{Name: "unlabelled thing"},
	}}
	a := Assess(r, domain.DietVegetarian, people, now, 0.85)
	got := strings.Join(a.Problems, " | ")
	for _, want := range []string{"satay sauce contains peanut (Leo is allergic)", "whole cashews: whole nuts is not advised under 5 (Leo is 4)", "chicken is meat, the household eats vegetarian"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if a.Safe || strings.Join(a.Uncertain, ",") != "mystery spice,unlabelled thing" {
		t.Fatalf("assessment = %+v", a)
	}
	if ok := Assess(mealstore.RecipeDetail{Ingredients: r.Ingredients[:1]}, domain.DietVegetarian, people, now, 0.85); !ok.Safe {
		t.Fatalf("lentils alone should be safe: %+v", ok)
	}
}
