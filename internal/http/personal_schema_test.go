package http

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestPersonalSchemaOpenAndRepair(t *testing.T) {
	SetDBProvider(DBSQLite)
	defer SetDBProvider(DBPostgres)
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "project.db")+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(stmt string) {
		t.Helper()
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	migrate := func() {
		t.Helper()
		if err := MigratePersonalSQLite(db); err != nil {
			t.Fatal(err)
		}
	}
	migrate()
	exec("INSERT INTO memories(id,key,value,owner_id,collection_name) VALUES('id','key','text','o','c')")
	exec("ALTER TABLE task_receipts DROP COLUMN request_digest")
	exec("DROP INDEX idx_memories_key_owner_coll")
	exec("CREATE UNIQUE INDEX idx_memories_key_owner ON memories(key,owner_id)")
	migrate()
	exec("INSERT INTO memories(id,key,value,owner_id,collection_name) VALUES('second','key','text','o','other')")
	if _, err = db.Exec("INSERT INTO memories(id,key,value,owner_id,collection_name) VALUES('third','key','text','o','c')"); err == nil {
		t.Fatal("missing collection uniqueness")
	}
	// Data-only damage must be handled without a schema version change.
	exec("DELETE FROM memory_sync_heads WHERE collection_name='c'")
	var version int
	if err = db.QueryRow("PRAGMA schema_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	migrate()
	var got, heads int
	if err = db.QueryRow("PRAGMA schema_version").Scan(&got); err != nil || got != version {
		t.Fatalf("unexpected DDL %d -> %d: %v", version, got, err)
	}
	if err = db.QueryRow("SELECT COUNT(*) FROM memory_sync_heads WHERE collection_name='c'").Scan(&heads); err != nil || heads != 1 {
		t.Fatalf("missing repair: %d %v", heads, err)
	}
	exec("INSERT INTO memory_sync_deletions(memory_id,owner_id,collection_name,key,deleted_at) VALUES('id','o','c','key','2026-12-30T00:00:00Z')")
	if err = MigratePersonalSQLite(db); err == nil || !strings.Contains(err.Error(), "terminal deletion") {
		t.Fatalf("missed conflict: %v", err)
	}
}

func TestPersonalSchemaRollback(t *testing.T) {
	db := syncConvergenceDB(t, "sqlite")
	err := personalDDL(t.Context(), db, []string{"CREATE TABLE IF NOT EXISTS partial (id TEXT)", "ALTER TABLE missing ADD COLUMN field TEXT"})
	if err == nil {
		t.Fatal("ignored a failed ALTER")
	}
	var count int
	if err = db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='partial'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial migration %d: %v", count, err)
	}
}

func TestPersonalConsolidationRecoveryOnDemand(t *testing.T) {
	db := syncConvergenceDB(t, "sqlite")
	cfg := APIConfig{PersonalCore: true, DB: db}
	StartConsolidationRecovery(cfg)
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE name='consolidation_jobs'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("created unused job table: %d %v", count, err)
	}
	if err := ensureConsolidationJobs(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO consolidation_jobs(id,status,args_json,created_at,updated_at) VALUES('old','running','{}','then','then')`); err != nil {
		t.Fatal(err)
	}
	StartConsolidationRecovery(cfg)
	var status string
	if err := db.QueryRow("SELECT status FROM consolidation_jobs WHERE id='old'").Scan(&status); err != nil || status != "failed" {
		t.Fatalf("interrupted job %q: %v", status, err)
	}
}
