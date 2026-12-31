package mcp

import (
	"context"
	"testing"
)

func TestPersonalAdaptiveRecall(t *testing.T) {
	t.Setenv("LEVARA_PERSONAL_SOCKET", "test")
	t.Setenv("LEVARA_PERSONAL_ID", "local")
	t.Setenv("LEVARA_PERSONAL_REFINE", "adaptive")
	t.Setenv("LEVARA_PERSONAL_BM25_IDLE", "10ms")
	d := setupSaveRecallMemoryDB(t)
	d.db.SetMaxOpenConns(1)
	exec := func(stmt string) {
		t.Helper()
		if _, err := d.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE personal_project(singleton INTEGER PRIMARY KEY,id TEXT);
 INSERT INTO personal_project VALUES(1,'local');
 INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
 VALUES
 ('shared','x%_','common','fact','','team','db','fact','',''),
 ('own','x%_','personal','fact','alice','team','db','fact','',''),
 ('foreign','x%_','hidden','fact','bob','team','db','fact','',''),
 ('out','x%_','wrong project','fact','alice','other','db','fact','',''),
 ('sql','entry','Орбита лунный модуль','fact','','team','db','fact','',''),
 ('second','ambiguous','Орбита лунный модуль','fact','','team','ops','event','',''),
 ('other','hidden','Орбита лунный модуль','fact','bob','team','db','fact','',''),
 ('stale','removed','Орбита лунный модуль','fact','','team','db','fact','',''),
 ('e5','meaning','semantic answer','fact','','team','db','fact','','');
 UPDATE memories SET superseded_by='sql' WHERE id='stale'`)
	ctx := context.WithValue(t.Context(), UserIDKey, "alice")
	d.embedAvailable = true
	calls := 0
	d.embedFn = func(context.Context, string) ([]float32, error) { calls++; return []float32{1}, nil }
	d.searchFn = func(string, []float32, int) ([]SearchResult, error) {
		return []SearchResult{{ID: "e5", Score: 0.9}}, nil
	}
	check := func(query, room, hall string, usesE5 bool, first string) {
		t.Helper()
		calls = 0
		got := ToolRecallMemory(ctx, d, map[string]any{"collection": "team", "room": room, "hall": hall, "query": query})
		rows := decodeRecallResults(t, got)
		if (calls == 1) != usesE5 || calls > 1 || (len(rows) == 0) != (first == "") || len(rows) > 0 && rows[0]["id"] != first {
			t.Fatalf("%q %q %q: E5 calls=%d, rows=%v", query, room, hall, calls, rows)
		}
		for _, row := range rows {
			switch row["id"] {
			case "out", "foreign", "other", "stale":
				t.Fatalf("out of scope: %v", row)
			}
		}
	}
	check("x%_", "db", "fact", false, "own")
	var n int
	if err := d.db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name LIKE 'personal_bm25_%'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("exact key warmed FTS: %d %v", n, err)
	}
	check("x%_", "db", "event", true, "")
	check("орбита", "db", "fact", false, "sql")
	check("орбита", "db", "", true, "e5")
	check("орбита 2", "db", "fact", true, "e5")
	exec("UPDATE memories SET value='Орбита '||hex(zeroblob(5000)) WHERE id='own'")
	check("орбита", "db", "fact", true, "e5")
	exec("UPDATE memories SET value='personal' WHERE id='own'")
	check("лунный модуль", "db", "", false, "sql")
	check("лунный модуль", "", "fact", false, "sql")
	check("лунный модуль", "", "", true, "e5")
	check("Орбита лунный модуль", "", "", true, "e5")
	exec("DELETE FROM memories WHERE id='second'")
	check("Орбита лунный модуль", "", "", false, "sql")
	check("Орбита лунный модуль?", "db", "fact", true, "e5")
	check("Орбита лунный пыль", "", "", true, "e5")
	check("Орбита лунный модуль один два три четыре", "db", "fact", true, "e5")
	d.embedAvailable = false
	check("лунный модуль", "", "", false, "sql")
	t.Setenv("LEVARA_PERSONAL_ID", "wrong")
	if !ToolRecallMemory(ctx, d, map[string]any{"query": "x%_", "collection": "team"}).IsError {
		t.Fatal("mismatched project")
	}
}
