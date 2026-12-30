package http

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// MigratePersonalSQLite runs under the project's exclusive writer lease.
// The Personal DSN sets WAL and foreign keys on every pooled connection.
func MigratePersonalSQLite(db *sql.DB) error {
	return MigratePersonalWithHistory(db, nil)
}

// MigratePersonalWithHistory accepts a previous receipt only after the worker
// has matched the closed file to the private registry under its writer lease.
func MigratePersonalWithHistory(db *sql.DB, history *PersonalHistory) error {
	if activeDBProvider != DBSQLite {
		return fmt.Errorf("Personal requires SQLite")
	}
	ctx := context.Background()
	if err := personalDDL(ctx, db, schemaDDL()); err != nil {
		return err
	}
	return finishSchemaMigration(ctx, db, history)
}

func personalDDL(ctx context.Context, db *sql.DB, statements []string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Check actual objects, not a version stamp. Older workers and offline
	// imports can change the catalog independently of the server version.
	rows, err := tx.QueryContext(ctx, `SELECT type,name FROM sqlite_schema
 WHERE name NOT GLOB 'sqlite_*' AND name NOT GLOB 'personal_bm25_*'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	objects := make(map[string]string)
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			return err
		}
		objects[name] = kind
	}
	if err := rows.Err(); err != nil {
		return err
	}

	columns := make(map[string]map[string]bool)
	for _, stmt := range statements {
		switch stmt {
		case "PRAGMA journal_mode=WAL", "PRAGMA foreign_keys=ON":
			continue
		}
		// Recognize only the fixed, unquoted forms in the built-in schema.
		// Leave unknown DDL and all data statements to SQLite.
		if prefix, rest, ok := strings.Cut(stmt, " IF NOT EXISTS "); ok {
			name := rest
			if i := strings.IndexAny(rest, " \t\r\n("); i >= 0 {
				name = rest[:i]
			}
			switch prefix {
			case "CREATE TABLE":
				if objects[name] == "table" {
					continue
				}
			case "CREATE INDEX", "CREATE UNIQUE INDEX":
				if objects[name] == "index" {
					continue
				}
			case "CREATE TRIGGER":
				if objects[name] == "trigger" {
					continue
				}
			}
		}
		if rest, ok := strings.CutPrefix(stmt, "ALTER TABLE "); ok {
			if table, def, ok := strings.Cut(rest, " ADD COLUMN "); ok {
				col, _, _ := strings.Cut(def, " ")
				if columns[table] == nil {
					columns[table], err = personalColumns(ctx, tx, table)
					if err != nil {
						return err
					}
				}
				if columns[table][col] {
					continue
				}
			}
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("personal schema %q: %w", stmt[:min(len(stmt), 80)], err)
		}
	}
	return tx.Commit()
}

func personalColumns(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT lower(name) FROM pragma_table_info(?)", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}
