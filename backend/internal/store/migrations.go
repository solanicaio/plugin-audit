package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const currentSchemaVersion = 1

const schemaMigrationsTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
  version    INTEGER PRIMARY KEY,
  applied_at TEXT NOT NULL
);`

type migration struct {
	version int
	apply   func(*sql.Tx) error
}

func migrate(
	db *sql.DB,
	numbered bool,
	migrations ...migration,
) error {
	if _, err := db.Exec(schemaMigrationsTable); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	version, err := maxSchemaVersion(db)
	if err != nil {
		return err
	}
	if version > currentSchemaVersion {
		return fmt.Errorf(
			"audit database schema version %d is newer than this binary's supported version %d; do not downgrade the database or run an older plugin binary",
			version,
			currentSchemaVersion,
		)
	}
	for _, item := range migrations {
		if item.version > currentSchemaVersion {
			return fmt.Errorf("migration %d exceeds supported schema version %d",
				item.version, currentSchemaVersion)
		}
		applied, err := migrationApplied(db, numbered, item.version)
		if err != nil {
			return err
		}
		if applied {
			continue
		}
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", item.version, err)
		}
		if err := item.apply(tx); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %d: %w", item.version, err)
		}
		query := `INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`
		if numbered {
			query = bindNumbered(query)
		}
		if _, err := tx.Exec(query, item.version, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %d: %w", item.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", item.version, err)
		}
	}
	return nil
}

func maxSchemaVersion(db *sql.DB) (int, error) {
	var version sql.NullInt64
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		return 0, fmt.Errorf("read schema version: %w", err)
	}
	return int(version.Int64), nil
}

func migrationApplied(db *sql.DB, numbered bool, version int) (bool, error) {
	var found int
	query := `SELECT 1 FROM schema_migrations WHERE version = ?`
	if numbered {
		query = bindNumbered(query)
	}
	err := db.QueryRow(query, version).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read migration %d: %w", version, err)
	}
	return true, nil
}

func bindNumbered(query string) string {
	var out []byte
	number := 0
	for i := range len(query) {
		if query[i] != '?' {
			out = append(out, query[i])
			continue
		}
		number++
		out = fmt.Appendf(out, "$%d", number)
	}
	return string(out)
}
