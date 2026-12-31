package http

import (
	"reflect"
	"strings"
	"testing"
)

func TestPersonalHistoryRecovery(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		for _, tc := range []struct{ name, damage, conflict string }{
			{"repair", "", ""},
			{"alias", "INSERT INTO memory_sync_aliases VALUES('old','m')", "canonical alias conflict"},
			{"identity", "INSERT INTO memory_sync_deletions(memory_id,owner_id,collection_name,key,deleted_at) VALUES('new','p','c','k','2026-12-30T00:00:00Z')", "historical identity conflict"},
			{"terminal", "UPDATE memory_sync_incarnations SET state='deleted' WHERE memory_id='m'", "terminal deletion"},
		} {
			t.Run(dialect+"/"+tc.name, func(t *testing.T) {
				db := syncMemoryConflictConfig(t, dialect).DB
				migrate := MigrateSchema
				if dialect == "sqlite" {
					migrate = MigratePersonalSQLite
				}
				exec := func(sql string) {
					t.Helper()
					if _, err := db.Exec(sql); err != nil {
						t.Fatal(err)
					}
				}
				exec("INSERT INTO memories(id,key,value,owner_id,collection_name) VALUES('m','k','v','o','c')")
				exec("DELETE FROM memory_sync_heads WHERE logical_key='k'")
				exec("INSERT INTO memory_sync_deletions(memory_id,owner_id,collection_name,key,deleted_at) VALUES('lost','o','c','legacy','2026-12-30T00:00:00Z')")
				exec("INSERT INTO memory_sync_aliases VALUES('external','m')")
				exec(`INSERT INTO memory_sync_incarnations VALUES
 ('old','o','c','k',1,3,0,'deleted'), ('new','o','c','k',1,6,0,'retired'),
 ('unknown','o','c','k',0,9,0,'deleted'), ('other','p','c','k',1,2,0,'deleted'),
 ('lag','o','d','k',1,4,0,'deleted')`)
				exec("INSERT INTO memory_sync_heads VALUES('p','c','k',8),('o','d','k',1)")
				// Break data alone. A failed validation must roll back all preceding repairs.
				if tc.damage != "" {
					exec(tc.damage)
					before := syncGenerationSnapshot(t, t.Context(), db)
					if err := migrate(db); err == nil || !strings.Contains(err.Error(), tc.conflict) {
						t.Fatalf("expected %s, got %v", tc.conflict, err)
					}
					if !reflect.DeepEqual(before, syncGenerationSnapshot(t, t.Context(), db)) {
						t.Fatalf("partial repair on %s", tc.conflict)
					}
					return
				}
				if err := migrate(db); err != nil {
					t.Fatal(err)
				}
				if row := syncGenerationRow(t, t.Context(), db, "lost"); row.State != "deleted" || row.Resolved != 0 {
					t.Fatal(row)
				}
				var heads, correct, aliases int
				if err := db.QueryRow(`SELECT COUNT(*),SUM(CASE WHEN logical_key='k' AND
 ((owner_id='o' AND collection_name='c' AND generation=6) OR
 (owner_id='p' AND collection_name='c' AND generation=8) OR
 (owner_id='o' AND collection_name='d' AND generation=4)) THEN 1 ELSE 0 END),
 (SELECT COUNT(*) FROM memory_sync_aliases WHERE alias_id=memory_id OR (alias_id='external' AND memory_id='m'))
 FROM memory_sync_heads`).Scan(&heads, &correct, &aliases); err != nil || heads != 3 || correct != 3 || aliases != 8 {
					t.Fatalf("heads=%d correct=%d aliases=%d err=%v", heads, correct, aliases, err)
				}
				before := syncGenerationSnapshot(t, t.Context(), db)
				if err := migrate(db); err != nil || !reflect.DeepEqual(before, syncGenerationSnapshot(t, t.Context(), db)) {
					t.Fatalf("repeat repair changed history: %v", err)
				}
			})
		}
	}
}

func TestPersonalHistoryPartialImport(t *testing.T) {
	db := syncMemoryConflictConfig(t, "sqlite").DB
	for _, stmt := range []string{
		"INSERT INTO memories(id,key,value) VALUES('existing','a','text')",
		"DROP TRIGGER memory_sync_generation_insert",
		"DROP TRIGGER memory_sync_generation_update",
		"INSERT INTO memories(id,key,value) VALUES('missing','b','text')",
		// SQLite TEXT PRIMARY KEY permits NULL. EXCEPT must not hide an invalid ID.
		"INSERT INTO memories(id,key,value) VALUES(NULL,'broken','text')",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	before := syncGenerationSnapshot(t, t.Context(), db)
	if err := MigratePersonalSQLite(db); err == nil || !reflect.DeepEqual(before, syncGenerationSnapshot(t, t.Context(), db)) {
		t.Fatalf("invalid import accepted or partially recovered: %v", err)
	}
	if _, err := db.Exec("UPDATE memories SET id='fixed' WHERE key='broken'"); err != nil {
		t.Fatal(err)
	}
	if err := MigratePersonalSQLite(db); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"missing", "fixed"} {
		if row := syncGenerationRow(t, t.Context(), db, id); row.State != "active" || row.Resolved != 1 {
			t.Fatal(row)
		}
	}
}
