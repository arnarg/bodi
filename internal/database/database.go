// Package database opens the SQLite database and applies goose migrations:
// core's (embedded here) and each module's, each tracked in its own
// version table so modules can be added or removed independently.
package database

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Open opens (creating if needed) the database at path. Pragmas apply per
// connection: WAL journaling, 5s busy timeout and enforced foreign keys.
// modernc.org/sqlite ignores unknown DSN params silently, so keep the
// syntax exact.
func Open(path string) (*sql.DB, error) {
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(on)"
	return sql.Open("sqlite", dsn)
}

// Migrate applies core's pending migrations.
func Migrate(ctx context.Context, db *sql.DB) error {
	mig, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return fmt.Errorf("migrations sub-directory: %w", err)
	}
	return MigrateFS(ctx, db, mig, "goose_db_version")
}

// MigrateFS applies the *.sql migrations at the root of fsys, tracking
// them in table. Modules call it with table "goose_<module>".
func MigrateFS(ctx context.Context, db *sql.DB, fsys fs.FS, table string) error {
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, fsys, goose.WithTableName(table))
	if err != nil {
		return fmt.Errorf("open migration provider (%s): %w", table, err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply migrations (%s): %w", table, err)
	}
	return nil
}
