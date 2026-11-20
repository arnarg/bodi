package domain

import "strings"

// MealType is a planner slot kind. Values match norish's slot names
// lower-cased (norish uses Breakfast/Lunch/Dinner/Snack).
type MealType string

const (
	MealBreakfast MealType = "breakfast"
	MealLunch     MealType = "lunch"
	MealDinner    MealType = "dinner"
	MealSnack     MealType = "snack"
)

// MealTypes lists every meal type in day order.
var MealTypes = []MealType{MealBreakfast, MealLunch, MealDinner, MealSnack}

// ParseMealType accepts any casing ("Dinner", "dinner").
func ParseMealType(s string) (MealType, bool) {
	m := MealType(strings.ToLower(strings.TrimSpace(s)))
	for _, k := range MealTypes {
		if k == m {
			return m, true
		}
	}
	return "", false
}

// NorishSlot is the norish spelling ("Dinner").
func (m MealType) NorishSlot() string {
	if m == "" {
		return ""
	}
	return strings.ToUpper(string(m[:1])) + string(m[1:])
}
