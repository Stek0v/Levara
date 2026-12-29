//go:build darwin || linux

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/backup"
	"github.com/stek0v/levara/pkg/embcontract"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/memoryindex"
)

func TestPersonalMigration(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	state := filepath.Join(root, "state")
	dir := filepath.Join(root, ".levara")
	data := filepath.Join(dir, "data")
	index := filepath.Join(data, "personal", "collections", "_memories_x")
	id := uuid.NewString()
	must(os.Mkdir(state, 0700))
	must(os.MkdirAll(index, 0700))
	must(os.MkdirAll(filepath.Join(data, "personal", "shard_0"), 0700))
	must(os.WriteFile(filepath.Join(data, "personal", "shard_0", "meta.bin.wal"), nil, 0600))
	must(writePersonalJSON(filepath.Join(state, "registry.json"), map[string]string{id: root}))
	must(writePersonalJSON(filepath.Join(dir, "project.json"), personalManifest{1, id}))
	c := embcontract.Contract{Encoder: "old", Dim: 128, Metric: "cosine"}
	meta := store.CollectionMeta{Name: "_memories_x", EmbeddingModel: "old", EmbeddingDim: 128, DistanceMetric: "cosine", EmbeddingContract: &c, EmbeddingVersion: c.Fingerprint(), ArchivedFrom: "archive"}
	file := filepath.Join(index, "collection_meta.json")
	must(writePersonalJSON(file, meta))
	live, err := backup.AcquireWriterLease(data)
	must(err)
	defer live.Close()
	db, err := sql.Open("sqlite3", filepath.Join(data, "levara.db"))
	must(err)
	_, err = memoryindex.NewStore(db)
	must(err)
	_, err = db.Exec("CREATE TABLE personal_project(singleton INTEGER,id TEXT)")
	must(err)
	_, err = db.Exec("INSERT INTO personal_project VALUES(1,?)", id)
	must(err)
	_, err = db.Exec(`CREATE TABLE memories(id TEXT PRIMARY KEY,key TEXT,value TEXT,type TEXT,owner_id TEXT,collection_name TEXT,superseded_by TEXT,valid_until TEXT)`)
	must(err)
	_, err = db.Exec(`INSERT INTO memories VALUES ('1','a','private','fact','owner','x','',NULL),('2','b','old','fact','','x','1',NULL),
 ('3','c','expired','fact','','x','','2024'),('4','d','unindexed','fact','','','',NULL)`)
	must(err)
	_, err = db.Exec(`INSERT INTO memory_index_jobs(id,memory_id,operation,digest,status,embed_model,embed_dimension,attempts,created_at,updated_at)
 VALUES ('j1','1','upsert_vector','v1','failed','old',128,2,'',''),
 ('j2','4','upsert_vector','v2','pending','',0,0,'',''),
 ('j3','2','upsert_vector','v3','completed','old',128,1,'','')`)
	must(err)
	must(db.Close())
	var fail atomic.Bool
	fail.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Input []string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Input) != 1 || body.Input[0] != "a private" && body.Input[0] != "d unindexed" {
			t.Errorf("unexpected request %v", body)
			http.Error(w, "bad request", 400)
			return
		}
		if fail.Load() {
			http.Error(w, "private", 500)
			return
		}
		v := make([]float32, 768)
		v[0] = 1
		json.NewEncoder(w).Encode(map[string]any{"model": "new", "embeddings": [][]float32{v}})
	}))
	defer srv.Close()
	run := func() (*personalMigration, error) {
		return migratePersonal(context.Background(), state, id, personalEmbedding{srv.URL, "new", 768})
	}
	if _, err := run(); !errors.Is(err, backup.ErrSourceActive) {
		t.Fatalf("writer: %v", err)
	}
	must(live.Close())
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "archived") {
		t.Fatalf("archive: %v", err)
	}
	meta.ArchivedFrom = ""
	must(writePersonalJSON(file, meta))
	setValue := func(value string) {
		db, err := sql.Open("sqlite3", filepath.Join(data, "levara.db"))
		must(err)
		_, err = db.Exec("UPDATE memories SET value=? WHERE id='1'", value)
		must(err)
		must(db.Close())
	}
	setValue(strings.Repeat("я", 1<<19))
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "WAL metadata limit") {
		t.Fatalf("oversized UTF-8 memory reached provider: %v", err)
	}
	setValue("private")
	digest := func(path string) string { s, err := transferDigest(path, id, root); must(err); return s }
	before := digest(data)
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "embedding request failed") || strings.Contains(err.Error(), "private") || digest(data) != before {
		t.Fatalf("provider error: %v", err)
	}
	fail.Store(false)
	m, err := run()
	must(err)
	if digest(m.Backup) != before || m.Digest != before || len(m.Collections) != 2 || m.Collections[""] != 1 || m.Collections["x"] != 1 {
		t.Fatalf("migration: %+v", m)
	}
	db, err = sql.Open("sqlite3", filepath.Join(data, "levara.db"))
	must(err)
	var jobs string
	must(db.QueryRow(`SELECT group_concat(id||':'||embed_model||':'||embed_dimension||':'||status||':'||attempts) FROM (SELECT * FROM memory_index_jobs ORDER BY id)`).Scan(&jobs))
	must(db.Close())
	if jobs != "j1:new:768:failed:2,j2::0:pending:0,j3:old:128:completed:1" {
		t.Fatal(jobs)
	}
	wal := filepath.Join(index, "meta.bin.wal")
	must(os.Truncate(wal, 2))
	if err := verifyPersonalWAL(context.Background(), wal, nil); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("truncated WAL: %v", err)
	}
	must(exchangePersonalData(m.Backup, data))
	if digest(data) != before {
		t.Fatal("rollback failed")
	}
}

func TestMigrationGraphBudget(t *testing.T) {
	if !fitsMigrationGraph(16384, 16384*36, 64<<20) || fitsMigrationGraph(16384, 16384*36, 32<<20) || fitsMigrationGraph(512, 32<<20, 64<<20) {
		t.Fatal("incorrect migration graph reservation")
	}
}

func TestMigrationWideBatch(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`CREATE TABLE memories(id TEXT PRIMARY KEY,key TEXT,value TEXT,type TEXT,owner_id TEXT,collection_name TEXT,superseded_by TEXT,valid_until TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO memories VALUES ('1','a',?,'fact','','x','',NULL),('2','b','last','fact','','x','',NULL)`, strings.Repeat("x", 256<<10)); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Input []string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Input) != 1 {
			t.Error("wide record shared a batch")
			http.Error(w, "bad request", 400)
			return
		}
		calls.Add(1)
		v := make([]float32, 768)
		v[0] = 1
		json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float32{v}})
	}))
	defer srv.Close()
	if err = buildPersonalWAL(t.Context(), db, "x", t.TempDir(), 2, embed.NewClient(srv.URL, "new", 16, 1)); err != nil || calls.Load() != 2 {
		t.Fatalf("batch calls %d, error %v", calls.Load(), err)
	}
}

func TestMigrationRecordsPlan(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE memories(id TEXT PRIMARY KEY,key TEXT,value TEXT,type TEXT,owner_id TEXT,collection_name TEXT,room TEXT,superseded_by TEXT,valid_until TEXT)`,
		`CREATE INDEX idx_memories_room ON memories(collection_name,room)`,
	} {
		if _, err = db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for i, query := range []string{`SELECT id,key,value,type,owner_id FROM memories WHERE collection_name=? AND superseded_by='' AND valid_until IS NULL ORDER BY id`, migrationRecordsSQL} {
		rows, err := db.Query("EXPLAIN QUERY PLAN "+query, "x")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			t.Log(i, detail)
			if i == 1 && strings.Contains(detail, "TEMP B-TREE FOR ORDER BY") {
				t.Fatal("sorting full memory rows")
			}
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
}
