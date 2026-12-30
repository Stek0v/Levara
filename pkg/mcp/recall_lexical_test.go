package mcp

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestRecallLexicalFallback(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var deps Deps
			if dialect == "postgres" {
				db := openPostgresMemoryTestDB(t)
				createTaskTestSchema(t, db)
				deps = &postgresMemoryDeps{&fakeDeps{db: db}}
			} else {
				deps = setupSaveRecallMemoryDB(t)
			}
			deps.DB().SetMaxOpenConns(1)
			seed := func(id, key, value, owner, collection, room, hall string) {
				t.Helper()
				_, err := deps.DB().Exec(deps.Q(`INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
					VALUES($1,$2,$3,'project',$4,$5,$6,$7,'2026-01-01','2026-01-01')`), id, key, value, owner, collection, room, hall)
				if err != nil {
					t.Fatal(err)
				}
			}
			seed("target", "release-note", "Аврора uses jasper as its release codename.", "alice", "project", "memory", "fact")
			seed("shared", "calendar", "Our release is tomorrow.", "", "project", "memory", "fact")
			seed("unrelated", "garden", "The houseplants do well.", "", "project", "memory", "fact")
			for _, row := range []struct{ id, owner, collection, room, hall string }{
				{"foreign", "bob", "project", "memory", "fact"},
				{"other", "alice", "other", "memory", "fact"},
				{"room", "alice", "project", "other", "fact"},
				{"hall", "alice", "project", "memory", "decision"},
				{"retired", "alice", "project", "memory", "fact"},
				{"expired", "", "project", "memory", "fact"},
			} {
				seed(row.id, row.id, "jasper release Аврора", row.owner, row.collection, row.room, row.hall)
			}
			if _, err := deps.DB().Exec("UPDATE memories SET superseded_by='target' WHERE id='retired'"); err != nil {
				t.Fatal(err)
			}
			if _, err := deps.DB().Exec("UPDATE memories SET valid_until='2026-01-01' WHERE id='expired'"); err != nil {
				t.Fatal(err)
			}

			ctx := context.WithValue(context.Background(), UserIDKey, "alice")
			query := func(ctx context.Context, question string, history bool) []string {
				t.Helper()
				res := ToolRecallMemory(ctx, deps, map[string]any{
					"query": question, "collection": "project", "room": "memory", "hall": "fact",
					"include_superseded": history, "owner_id": "bob", "actor_id": "bob",
				})
				if res.IsError {
					t.Fatal(res.Content)
				}
				var ids []string
				for _, item := range decodeRecallResults(t, res) {
					ids = append(ids, item["id"].(string))
				}
				return ids
			}
			if ids := query(ctx, "What was the release name for jasper?", false); !slices.Equal(ids, []string{"target", "shared"}) {
				t.Fatalf("lexical rank or scope: %v", ids)
			}
			if ids := query(context.Background(), "What was the release name for jasper?", false); !slices.Equal(ids, []string{"shared"}) {
				t.Fatalf("anonymous scope: %v", ids)
			}
			if ids := query(ctx, "What was the release name for jasper?", true); len(ids) != 0 {
				t.Fatalf("audit unexpectedly expanded a literal miss: %v", ids)
			}
			if ids := query(ctx, "аврора где", false); !slices.Equal(ids, []string{"target"}) {
				t.Fatalf("Unicode case: %v", ids)
			}
			if ids := query(ctx, "release is", false); !slices.Equal(ids, []string{"shared"}) {
				t.Fatalf("literal hit should keep its original result set: %v", ids)
			}
			if ids := query(ctx, "was the houseplant visible", false); len(ids) != 0 {
				t.Fatalf("partial token or stop word matched: %v", ids)
			}
			for i := 0; i < recallLexicalCandidates+5; i++ {
				id := fmt.Sprintf("d-%03d", i)
				seed(id, id, "release document", "alice", "project", "memory", "fact")
			}
			ids := query(ctx, "When was the jasper release?", false)
			if len(ids) != recallMemorySQLLimit || ids[0] != "target" || !slices.IsSorted(ids[1:]) {
				t.Fatalf("bounded shortlist, ranked response and stable ties: %v", ids)
			}
		})
	}
}

func TestRecallLexicalQueryBounds(t *testing.T) {
	terms := make([]string, recallLexicalTerms+3)
	for i := range terms {
		terms[i] = "term" + strconv.Itoa(i)
	}
	got := recallQueryTerms("the THE " + strings.Join(terms, " "))
	if !slices.Equal(got, terms[:recallLexicalTerms]) {
		t.Fatalf("terms = %v", got)
	}
	if got := recallQueryTerms(strings.Repeat("x", 5000) + " after"); len(got) != 0 {
		t.Fatalf("unexpected terms beyond query bound: %v", got)
	}
}
