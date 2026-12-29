package mcp

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestPersonalHybridRecall(t *testing.T) {
	t.Setenv("LEVARA_PERSONAL_SOCKET", "test")
	d := setupSaveRecallMemoryDB(t)
	d.db.SetMaxOpenConns(1)
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := d.db.Exec(stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(id, text, owner, col, room, hall string) {
		exec(`INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
			VALUES(?,?,?,'project',?,?,?,?,'2026-01-01','2026-01-01')`, id, id, text, owner, col, room, hall)
	}
	var hits []SearchResult
	for i := 0; i < 10; i++ {
		id := fmt.Sprint(i)
		add(id, "ordinary record", "alice", "team", "memory", "fact")
		hits = append(hits, SearchResult{ID: id, Score: 0.9 - float32(i)*0.001})
	}
	const query = "jasper Аврора"
	add("pending", query, "", "team", "memory", "fact")
	add("private", query, "bob", "team", "memory", "fact")
	add("other", query, "", "other", "memory", "fact")
	add("room", query, "", "team", "deploy", "fact")
	add("hall", query, "", "team", "memory", "event")
	add("old", query, "", "team", "memory", "fact")
	exec("UPDATE memories SET superseded_by='pending' WHERE id='old'")
	check := func(mode, first string) {
		t.Helper()
		t.Setenv("LEVARA_PERSONAL_REFINE", mode)
		rows, err := hydrateRecallHits(context.Background(), d.db, d.Q, hits, query, "team", "memory", "fact", "alice", false)
		if err != nil || len(rows) != 10 {
			t.Fatalf("page size=%d, err=%v", len(rows), err)
		}
		var ids []string
		for _, row := range rows {
			id := row["id"].(string)
			if slices.Contains(ids, id) || len(id) > 1 && id != first {
				t.Fatalf("duplicate or unexpected result %q in %v", id, ids)
			}
			ids = append(ids, id)
		}
		if ids[0] != first {
			t.Fatalf("want %s first, got %v", first, ids)
		}
	}
	check("1", "0")
	check("hybrid", "pending")
	// Commit a replacement after dense hydration but before the BM25 read.
	// The first query must see the old version and the next one the new one.
	exec("PRAGMA journal_mode=WAL")
	d.db.SetMaxOpenConns(2)
	changed := false
	replace := func(q string) string {
		if strings.Contains(q, "AS candidate FROM") {
			exec("UPDATE memories SET value='unrelated' WHERE id='pending'")
			changed = true
		}
		return d.Q(q)
	}
	before, err := hydrateRecallHits(context.Background(), d.db, replace, hits, query, "team", "memory", "fact", "alice", false)
	if !changed || err != nil || len(before) != 10 || before[0]["id"] != "pending" || before[0]["value"] != query {
		t.Fatalf("mixed snapshots: %v, %v", before, err)
	}
	d.db.SetMaxOpenConns(1)
	check("hybrid", "0")
	exec("UPDATE memories SET value=? WHERE id='pending'", query)
	sparse, err := hydrateRecallHits(context.Background(), d.db, d.Q, hits[:9], "find jasper Аврора", "team", "memory", "fact", "alice", false)
	if err != nil || len(sparse) != 10 || sparse[9]["id"] != "pending" {
		t.Fatalf("sparse page: %v, %v", sparse, err)
	}
	failed := false
	rewrite := func(q string) string {
		if strings.Contains(q, "AS candidate FROM") {
			failed = true
			return "SELECT * FROM missing_lexical_table"
		}
		return d.Q(q)
	}
	fallback, err := hydrateRecallHits(context.Background(), d.db, rewrite, hits, query, "team", "memory", "fact", "alice", false)
	if !failed || err != nil || len(fallback) != 10 || fallback[0]["id"] != "0" {
		t.Fatalf("lexical failure lost dense page: %v, %v", fallback, err)
	}
	exec("UPDATE memories SET value='unrelated' WHERE id='pending'")
	check("hybrid", "0")
	exec("UPDATE memories SET value=? WHERE id='9'", query)
	check("hybrid", "9")
	exec("DELETE FROM memories WHERE id='pending'")
	add("exact", "other", "alice", "team", "memory", "fact")
	exec("UPDATE memories SET key=? WHERE id='exact'", query)
	check("hybrid", "exact")
	exec("DELETE FROM memories WHERE id='exact'")
	add("extra", query, "", "team", "memory", "fact")
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1025)
		INSERT INTO memories(id,key,value,owner_id,collection_name,room,hall)
		SELECT 'k'||i,'k'||i,'note','','team','memory','fact' FROM n`)
	check("hybrid", "9")
}

func TestPersonalE5RefinesOnlyAmbiguousAuthorizedRecall(t *testing.T) {
	d := setupSaveRecallMemoryDB(t)
	d.embedAvailable = true
	d.embedFn = func(context.Context, string) ([]float32, error) { return []float32{1}, nil }
	var hits []SearchResult
	for i := 0; i < 12; i++ {
		id, owner, value := fmt.Sprint(i), "alice", "other"
		switch i {
		case 0:
			owner, value = "bob", "поиск проектов"
		case 1, 11:
			value = "поиск проекта"
		}
		_, err := d.db.Exec(`INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
			VALUES(?,?,?,'fact',?,'team','runtime','fact','2026-01-01','2026-01-01')`, id, "key "+id, value, owner)
		if err != nil {
			t.Fatal(err)
		}
		hits = append(hits, SearchResult{ID: id, Score: 0.9 - float32(i)*0.001})
	}
	hits[1].Data = []byte(`{"memory_id":"1","key":"key 1","value":"previous"}`)
	d.searchFn = func(_ string, _ []float32, k int) ([]SearchResult, error) {
		return hits[:min(k, len(hits))], nil
	}
	t.Setenv("LEVARA_PERSONAL_SOCKET", "test")
	t.Setenv("LEVARA_PERSONAL_REFINE", "1")
	const query = "поиск проектов"
	history := false
	check := func(q, first string) {
		t.Helper()
		result, ok := recallViaVectorFiltered(context.Background(), d, d.db, d.Q, q, "team", "runtime", "", "alice", history)
		if !ok || result.IsError {
			t.Fatalf("recall: %+v", result)
		}
		rows := decodeRecallResults(t, result)
		if len(rows) != 10 || rows[0]["id"] != first {
			t.Fatalf("%q: want first %s, got %+v", q, first, rows)
		}
		for _, row := range rows {
			if row["owner_id"] != "alice" || row["id"] == "1" {
				t.Fatalf("unauthorized or stale: %+v", row)
			}
		}
	}
	check(query, "11")
	check("key 10", "10")
	check("поиск", "2")
	check("no match", "2")
	history = true
	check(query, "2")
	history = false
	t.Setenv("LEVARA_PERSONAL_SOCKET", "")
	check(query, "2")
	t.Setenv("LEVARA_PERSONAL_SOCKET", "test")
	hits[2].Score = 0.99
	check(query, "2")
	hits[2].Score = 0.898
	hits[11].Score = 0.99
	check(query, "2")
	hits[11].Score = 0.889
	for i := 7; i < len(hits); i++ {
		hits[i].Score -= 0.012
	}
	check(query, "2")
	for i := 7; i < len(hits); i++ {
		hits[i].Score += 0.012
	}
	t.Setenv("LEVARA_PERSONAL_REFINE", "")
	check(query, "2")
	t.Setenv("LEVARA_PERSONAL_REFINE", "1")
	if _, err := d.db.Exec("UPDATE memories SET value=? WHERE id='3'", strings.Repeat("x", 65536)); err != nil {
		t.Fatal(err)
	}
	check(query, "2")
}

func TestRecallExpandsFullVectorPageAfterSQLScope(t *testing.T) {
	for _, failure := range []string{"none", "search", "hydration"} {
		t.Run(failure, func(t *testing.T) {
			d := setupSaveRecallMemoryDB(t)
			d.embedAvailable = true
			embeds, searches := 0, 0
			d.embedFn = func(context.Context, string) ([]float32, error) {
				embeds++
				return []float32{1}, nil
			}
			var hits []SearchResult
			for i := 0; i < 24; i++ {
				id, owner := fmt.Sprint(i), "alice"
				if i > 0 && i < 10 {
					owner = "bob"
				}
				_, err := d.db.Exec(`INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
					VALUES(?,?,'note','fact',?,'team','runtime','fact','2026-01-01','2026-01-01')`, id, id, owner)
				if err != nil {
					t.Fatal(err)
				}
				hits = append(hits, SearchResult{ID: id})
			}
			d.searchFn = func(_ string, _ []float32, k int) ([]SearchResult, error) {
				searches++
				if searches == 1 && k == 10 {
					return hits[:10], nil
				}
				if searches != 2 || k <= 10 {
					t.Fatalf("unexpected search %d (k=%d)", searches, k)
				}
				if failure == "search" {
					return nil, fmt.Errorf("unavailable")
				}
				// Approximate search can omit a hit seen in the first page.
				return hits[1:], nil
			}
			ctx := context.WithValue(context.Background(), UserIDKey, "alice")
			hydrations := 0
			rewrite := func(query string) string {
				hydrations++
				if failure == "hydration" && hydrations == 2 {
					return "SELECT * FROM missing_test_table"
				}
				return d.Q(query)
			}
			result, ok := recallViaVectorFiltered(ctx, d, d.db, rewrite, "semantic", "team", "runtime", "", "alice", false)
			if !ok || result.IsError {
				t.Fatalf("lost authorized first page: %+v", result)
			}
			rows := decodeRecallResults(t, result)
			want := 10
			if failure != "none" {
				want = 1
			}
			if len(rows) != want || embeds != 1 || searches != 2 {
				t.Fatalf("rows=%d embeds=%d searches=%d", len(rows), embeds, searches)
			}
			for i, row := range rows {
				id := "0"
				if i > 0 {
					id = fmt.Sprint(i + 9)
				}
				if row["id"] != id || row["owner_id"] != "alice" {
					t.Fatalf("rank %d: %+v", i, row)
				}
			}
		})
	}
}
