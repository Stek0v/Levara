package http

import (
	"database/sql"
	"fmt"
	"strings"
)

// PersonalHistory is a cache key, never a substitute for project identity.
// Schema alone cannot detect another SQLite connection writing into the WAL.
type PersonalHistory struct {
	Schema   int64
	Revision int64
}

func (h *PersonalHistory) matches(tx *sql.Tx) bool {
	if h.Revision <= 0 {
		return false
	}
	var current PersonalHistory
	return current.read(tx) == nil && current == *h
}

func (h *PersonalHistory) read(tx *sql.Tx) error {
	return tx.QueryRow("SELECT schema_version,revision FROM pragma_schema_version,personal_history_epoch WHERE singleton=1").Scan(&h.Schema, &h.Revision)
}

// Both old and new rowids reach the worker's update hook. A fresh token
// prevents a rolled-back change and a later external write from appearing
// identical, as they could with a sequential counter.
func (h *PersonalHistory) prepare(tx *sql.Tx) error {
	// IF NOT EXISTS leaves a same-name replacement untouched. Do not
	// certify local writes until the ledger's own triggers are intact.
	for _, group := range [][]string{schemaSQLiteStatements, memorySyncGenerationSQLiteTriggers} {
		for _, ddl := range group {
			if !strings.HasPrefix(ddl, "CREATE TRIGGER IF NOT EXISTS memory_sync_") {
				continue
			}
			want := strings.Replace(ddl, " IF NOT EXISTS", "", 1)
			name := strings.Fields(want)[2]
			var got string
			if err := tx.QueryRow("SELECT sql FROM sqlite_schema WHERE type='trigger' AND name=?", name).Scan(&got); err != nil {
				return err
			}
			if got != want {
				return fmt.Errorf("invalid history trigger %s", name)
			}
		}
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS personal_history_epoch(
 revision INTEGER PRIMARY KEY, singleton INTEGER UNIQUE NOT NULL CHECK(singleton=1))`); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT OR IGNORE INTO personal_history_epoch VALUES(1,1)"); err != nil {
		return err
	}
	for _, table := range []string{"memories", "memory_sync_incarnations", "memory_sync_heads", "memory_sync_aliases", "memory_sync_deletions"} {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			name := "personal_epoch_" + table + "_" + op
			stmt := fmt.Sprintf(`CREATE TRIGGER %s AFTER %s ON %s BEGIN
 DELETE FROM personal_history_epoch WHERE singleton=1;
 INSERT INTO personal_history_epoch VALUES((random() & 4611686018427387903)+2,1);
 END`, name, op, table)
			var existing string
			err := tx.QueryRow("SELECT sql FROM sqlite_schema WHERE type='trigger' AND name=?", name).Scan(&existing)
			if err == sql.ErrNoRows {
				if _, err := tx.Exec(stmt); err != nil {
					return err
				}
			} else if err != nil {
				return err
			} else if existing != stmt {
				return fmt.Errorf("invalid history trigger %s", name)
			}
		}
	}
	return h.read(tx)
}
