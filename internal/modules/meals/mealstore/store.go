// Package mealstore is the meals module's persistence: the norish recipe
// mirror (derived, safe to rebuild) and the ingredient label cache. Its
// tables are migrated separately from core's (goose table goose_meals).
package mealstore

import (
	"context"
	"database/sql"
	"embed"
	"io/fs"
	"time"

	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/modules/meals/mealstore/queries"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrate applies the module's migrations.
func Migrate(ctx context.Context, db *sql.DB) error {
	mig, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return err
	}
	return database.MigrateFS(ctx, db, mig, "goose_meals")
}

// Store wraps the database.
type Store struct {
	db  *sql.DB
	q   *queries.Queries
	now func() time.Time
}

// New wraps an open, migrated database.
func New(db *sql.DB) *Store {
	return &Store{db: db, q: queries.New(db), now: time.Now}
}

// SetClock replaces the clock (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

func (s *Store) ts() string { return s.now().UTC().Format(time.RFC3339) }

func (s *Store) tx(ctx context.Context, fn func(q *queries.Queries, tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(s.q.WithTx(tx), tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
