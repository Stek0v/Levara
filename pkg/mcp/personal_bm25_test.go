package mcp

import (
	"strings"
	"testing"
	"time"
)

func TestPersonalBM25(t *testing.T) {
	t.Setenv("LEVARA_PERSONAL_SOCKET", "test")
	t.Setenv("LEVARA_PERSONAL_REFINE", "incremental")
	t.Setenv("LEVARA_PERSONAL_BM25_IDLE", "20ms")
	d := setupSaveRecallMemoryDB(t)
	db := d.db
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LEVARA_PERSONAL_ID", "proj")
	exec("CREATE TABLE personal_project(singleton INTEGER PRIMARY KEY,id TEXT);INSERT INTO personal_project VALUES(1,'proj')")
	exec("PRAGMA journal_mode=WAL")
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1100)
 INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
 SELECT 'k'||i,'k'||i,'note','fact','','team','memory','fact','','' FROM n`)
	exec("UPDATE memories SET value='Аврора' WHERE id='k1099'")
	s := bmScope{db, "team"}
	r, err := s.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		got, err := hydrateRecallHits(t.Context(), db, d.Q, []SearchResult{{ID: "k1", Score: 0.91}}, "find аврора", "team", "memory", "fact", "alice", false)
		size := 1
		if want != "" {
			size++
		}
		if err != nil || len(got) != size || got[0]["id"] != "k1" || want != "" && got[1]["id"] != want {
			t.Fatalf("want %q got %v, %v", want, got, err)
		}
	}
	check("k1099")
	t.Setenv("LEVARA_PERSONAL_ID", "foreign")
	if _, err := hydrateRecallHits(t.Context(), db, d.Q, []SearchResult{{ID: "k1", Score: 0.91}}, "find аврора", "team", "memory", "fact", "alice", false); err == nil {
		t.Fatal("accepted foreign project")
	}
	t.Setenv("LEVARA_PERSONAL_ID", "proj")
	exec("UPDATE memories SET value='Аврора '||hex(zeroblob(5000)) WHERE id='k4'")
	check("k1099")
	// Commit an UPSERT on a second connection after the dense SELECT.
	changed := false
	replace := func(q string) string {
		if strings.Contains(q, " MATCH ") {
			exec(`INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
 VALUES('replacement','k1099','else','fact','','team','memory','fact','','')
 ON CONFLICT(key,owner_id,collection_name) DO UPDATE SET value=excluded.value`)
			changed = true
		}
		return d.Q(q)
	}
	before, err := hydrateRecallHits(t.Context(), db, replace, []SearchResult{{ID: "k1", Score: 0.91}}, "find аврора", "team", "memory", "fact", "alice", false)
	if err != nil || !changed || len(before) != 2 || before[1]["value"] != "Аврора" {
		t.Fatalf("mixed snapshots: %v, %v", before, err)
	}
	check("")
	exec("UPDATE memories SET value='Аврора' WHERE id='k2'")
	exec("BEGIN; DELETE FROM memories WHERE id='k2'; ROLLBACK")
	check("k2")
	for _, col := range []string{"owner_id", "room", "hall", "collection_name", "superseded_by"} {
		exec("UPDATE memories SET " + col + "='other' WHERE id='k2'")
		check("")
		exec("UPDATE memories SET owner_id='',room='memory',hall='fact',collection_name='team',superseded_by='' WHERE id='k2'")
		check("k2")
	}
	exec("UPDATE memories SET valid_until='end' WHERE id='k2'")
	check("")
	exec("DELETE FROM memories WHERE id='k2'")
	exec("INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at) VALUES('new','new','Аврора','fact','','team','memory','fact','','')")
	exec("VACUUM")
	time.Sleep(40 * time.Millisecond)
	if err := r.db.Ping(); err != nil {
		t.Fatal(err)
	}
	s.release()
	for deadline := time.Now().Add(time.Second); r.db.Ping() == nil; {
		if time.Now().After(deadline) {
			t.Fatal("reader not evicted")
		}
		time.Sleep(time.Millisecond)
	}
	check("new")
	// No model: an exact key still leads the offline FTS page.
	exec("UPDATE memories SET key='find аврора' WHERE id='k3'")
	rows := decodeRecallResults(t, ToolRecallMemory(t.Context(), d, map[string]any{"collection": "team", "room": "memory", "hall": "fact", "query": "find аврора"}))
	if len(rows) != 2 || rows[0]["id"] != "k3" || rows[1]["id"] != "new" {
		t.Fatalf("offline order: %v", rows)
	}
	exec("DELETE FROM memories WHERE id='k3'")
	exec("DELETE FROM memories WHERE id='new'")
	check("")
}
