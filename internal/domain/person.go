package domain

import "time"

// Role distinguishes adults (who can confirm hard constraints) from
// children (who are profiles, often without a chat identity).
type Role string

const (
	RoleAdult Role = "adult"
	RoleChild Role = "child"
)

// Person is a household member.
type Person struct {
	ID           int64
	Name         string
	Role         Role
	Birthdate    *time.Time
	ChatID       string // transport identity; empty for members who don't chat
	NorishUserID string
	Notes        string
	Allergies    []Allergen
	DietOverride DietLabel // stricter than the household diet, or ""
}

// AgeYears returns the age at now, or false without a birthdate.
func (p Person) AgeYears(now time.Time) (float64, bool) {
	if p.Birthdate == nil {
		return 0, false
	}
	return now.Sub(*p.Birthdate).Hours() / 24 / 365.25, true
}
