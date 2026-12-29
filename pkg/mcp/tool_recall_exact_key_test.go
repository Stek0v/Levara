package mcp

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stek0v/levara/pkg/memoryindex"
)

func TestRecallExactKeyBeforeIndexPublication(t *testing.T) {
	for _, postgres := range []bool{false, true} {
		t.Run(fmt.Sprintf("postgres=%t", postgres), func(t *testing.T) {
			d, ctx := memoryCommitEvidenceFixture(t, postgres)
			var base *fakeDeps
			if postgres {
				base = d.Deps.(*postgresMemoryDeps).fakeDeps
			} else {
				base = d.Deps.(*fakeDeps)
			}
			outbox, err := memoryindex.NewStore(d.DB())
			if err != nil {
				t.Fatal(err)
			}
			base.memoryIndexOutbox = outbox
			base.hasColls, base.embedAvailable = true, true
			base.baseCfg.EmbedModel = "fixture"
			base.embedFn = func(context.Context, string) ([]float32, error) { return []float32{1}, nil }

			const key = "маяк_🛰%"
			save := func(owner, collection, k, value, room, hall string) string {
				t.Helper()
				caller := context.WithValue(ctx, UserIDKey, owner)
				r := taskPayload(t, ToolSaveMemory(caller, d, map[string]any{
					"key": k, "value": value, "collection": collection, "room": room, "hall": hall,
				}))
				if r["index_status"] != string(memoryindex.Pending) {
					t.Fatalf("save did not leave the index job pending: %v", r)
				}
				var id string
				err := d.DB().QueryRow(d.Q("SELECT id FROM memories WHERE key=$1 AND owner_id=$2 AND collection_name=$3"), k, owner, collection).Scan(&id)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			private := save("owner-a", "levara", key, "first", "memory", "fact")
			shared := save("", "levara", key, "shared", "memory", "fact")
			foreign := save("owner-b", "levara", key, "private to B", "memory", "fact")
			other := save("owner-a", "other", key, "other collection", "memory", "fact")
			distractor := save("owner-a", "levara", "semantic", "semantic answer", "memory", "fact")
			hits := []SearchResult{{ID: distractor}, {ID: foreign}, {ID: other}}
			base.searchFn = func(string, []float32, int) ([]SearchResult, error) { return hits, nil }

			recall := func(query, room, hall string, history bool) []map[string]any {
				t.Helper()
				r := ToolRecallMemory(ctx, d, map[string]any{"collection": "levara", "query": query, "room": room, "hall": hall, "include_superseded": history})
				if r.IsError {
					t.Fatalf("recall failed: %v", r.Content)
				}
				return decodeRecallResults(t, r)
			}
			expect := func(query, value string, want ...string) {
				t.Helper()
				rows := recall(query, "memory", "fact", false)
				var ids []string
				for _, row := range rows {
					ids = append(ids, row["id"].(string))
				}
				if !slices.Equal(ids, want) || rows[0]["value"] != value {
					t.Fatalf("recall(%q)=%v; want ids %v, first value %q", query, rows, want, value)
				}
			}
			expect(key, "first", private, shared, distractor)
			if again := save("owner-a", "levara", key, "edited", "memory", "fact"); again != private {
				t.Fatalf("upsert changed id: %s -> %s", private, again)
			}
			expect(key, "edited", private, shared, distractor)
			// A vector search completed just before the SQL update committed.
			// Hydration must preserve exact access, but not the old semantic rank.
			hits = append(hits, SearchResult{ID: private, Data: []byte(fmt.Sprintf(`{"memory_id":%q,"key":"маяк_🛰%%","value":"first"}`, private))})
			expect(key, "edited", private, shared, distractor)
			expect("Что известно о проекте?", "semantic answer", distractor)
			expect("edit", "semantic answer", distractor, private)
			hits = hits[:len(hits)-1]
			hits = append(hits, SearchResult{ID: private}, SearchResult{ID: shared})
			expect("Что известно о проекте?", "semantic answer", distractor, private, shared)
			replacement := taskPayload(t, ToolSupersedeMemory(ctx, d, map[string]any{"old_memory_id": private, "new_value": "successor", "reason": "verified correction"}))["new_memory_id"].(string)
			expect(key, "successor", replacement, shared, distractor)
			if outbox.WaitReady(ctx, "levara", "owner-a", 0) {
				t.Fatal("expected an unfinished index backlog during recall")
			}
			for _, filter := range [][2]string{{"other-room", "fact"}, {"memory", "advice"}} {
				if got := recall(key, filter[0], filter[1], false); len(got) != 0 {
					t.Fatalf("filtered recall returned %v", got)
				}
			}
			foundHistory := false
			for _, row := range recall(key, "memory", "fact", true) {
				if row["id"] == private && row["superseded_by"] == replacement && row["supersession_state"] == "superseded" {
					foundHistory = true
				}
				if row["id"] == foreign || row["id"] == other {
					t.Fatalf("history crossed scope: %v", row)
				}
			}
			if !foundHistory {
				t.Fatal("audit recall lost the predecessor")
			}

			// The index eventually serves both exact IDs. The same SQL records and semantic tail must appear only once each.
			hits = append(hits, SearchResult{ID: replacement})
			expect(key, "successor", replacement, shared, distractor)

			// Force a SQL fallback with more recent literal matches than the result cap.
			base.embedAvailable = false
			for i := 0; i < recallMemorySQLLimit+1; i++ {
				_, err := d.DB().Exec(d.Q(`INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at)
					VALUES ($1,$2,$3,'project','owner-a','levara','memory','fact','','9999-01-01')`), fmt.Sprint(i), fmt.Sprintf("noise-%d", i), key)
				if err != nil {
					t.Fatal(err)
				}
			}
			rows := recall(key, "memory", "fact", false)
			if len(rows) != recallMemorySQLLimit || rows[0]["id"] != replacement || rows[1]["id"] != shared {
				t.Fatalf("SQL fallback lost exact-key priority under truncation: %v", rows)
			}
		})
	}
}

func TestRecallCompletesSparsePagesWithinBaseCollection(t *testing.T) {
	for _, pg := range []bool{false, true} {
		t.Run(fmt.Sprintf("postgres=%t", pg), func(t *testing.T) {
			d, ctx := memoryCommitEvidenceFixture(t, pg)
			var base *fakeDeps
			if pg {
				base = d.Deps.(*postgresMemoryDeps).fakeDeps
			} else {
				base = d.Deps.(*fakeDeps)
			}
			seed := func(id, key, value, owner, coll, room, hall, successor string) {
				t.Helper()
				_, err := d.DB().Exec(d.Q(`INSERT INTO memories(id,key,value,type,owner_id,collection_name,room,hall,created_at,updated_at,superseded_by)
					VALUES ($1,$2,$3,'project',$4,$5,$6,$7,'','',$8)`), id, key, value, owner, coll, room, hall, successor)
				if err != nil {
					t.Fatal(err)
				}
			}
			seed("anchor", "client_acme_contract", "Acme contract", "owner-a", "", "sales", "fact", "")
			seed("a", "client_acme_other", "Acme contact", "", "", "sales", "fact", "")
			seed("b", "client_acme_drink", "Acme drink", "owner-a", "", "sales", "fact", "")
			seed("hidden-owner", "client_acme_private", "Acme", "owner-b", "", "sales", "fact", "")
			seed("hidden-collection", "client_acme_contract", "Acme", "owner-a", "named", "sales", "fact", "")
			seed("hidden-room", "client_acme_room", "Acme", "owner-a", "", "private", "fact", "")
			seed("hidden-hall", "client_acme_hall", "Acme", "owner-a", "", "sales", "advice", "")
			seed("retired", "client_acme_old", "Acme", "owner-a", "", "sales", "fact", "anchor")
			seed("wildcard", "clientXacme", "unrelated", "owner-a", "", "sales", "fact", "")
			base.embedAvailable = true
			base.embedFn = func(context.Context, string) ([]float32, error) { return []float32{1}, nil }
			hits := []SearchResult{{ID: "hidden-collection"}, {ID: "anchor"}}
			base.searchFn = func(string, []float32, int) ([]SearchResult, error) { return hits, nil }

			ids := func(query, collection string, history bool) []string {
				t.Helper()
				args := map[string]any{"query": query, "room": "sales", "hall": "fact", "include_superseded": history}
				if collection != "" {
					args["collection"] = collection
				}
				result := ToolRecallMemory(ctx, d, args)
				if result.IsError {
					t.Fatal(result.Content)
				}
				var got []string
				for _, row := range decodeRecallResults(t, result) {
					got = append(got, row["id"].(string))
				}
				return got
			}
			for _, query := range []string{"client_acme", "acme drink"} {
				want := []string{"anchor", "a", "b"}
				if query == "acme drink" {
					want = []string{"anchor", "b"}
				}
				if got := ids(query, "", false); !slices.Equal(got, want) {
					t.Fatalf("sparse recall(%q)=%v, want %v", query, got, want)
				}
			}
			for _, indexed := range []bool{false, true} {
				base.embedAvailable = indexed
				if got := ids("client_acme", "", false); slices.Contains(got, "wildcard") {
					t.Fatalf("indexed=%v underscore matched a different character: %v", indexed, got)
				}
				for _, history := range []bool{false, true} {
					for _, scope := range []struct{ collection, id string }{{"", "anchor"}, {"named", "hidden-collection"}} {
						if got := ids("client_acme_contract", scope.collection, history); !slices.Equal(got, []string{scope.id}) {
							t.Fatalf("indexed=%v history=%v collection=%q got=%v", indexed, history, scope.collection, got)
						}
					}
				}
			}
			// The first eight base-shard rows include filtered owners and lifecycle states.
			// At the limit, complete the page. At limit+1, retain the existing ANN page.
			for i := 8; i < recallMemoryCandidateLimit; i++ {
				id := fmt.Sprintf("noise-%03d", i)
				seed(id, id, "noise", "owner-a", "", "sales", "fact", "")
			}
			if got := ids("client_acme", "", false); !slices.Equal(got, []string{"anchor", "a", "b"}) {
				t.Fatalf("at scan limit: %v", got)
			}
			seed("overflow", "overflow", "noise", "owner-a", "", "sales", "fact", "")
			if got := ids("client_acme", "", false); !slices.Equal(got, []string{"anchor"}) {
				t.Fatalf("above scan limit: %v", got)
			}
		})
	}
}
