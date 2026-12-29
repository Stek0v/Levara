package http

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/memoryindex"
)

func TestLazyMemoryIndexRecovery(t *testing.T) {
	documentHTTPDialects(t, func(t *testing.T, f *documentHTTPFixture) {
		for id, project := range map[string]string{"indexed": "main", "missing": "main", "inactive": "other", "global": ""} {
			f.exec(`INSERT INTO memories(id,key,value,type,owner_id,collection_name,superseded_by) VALUES($1,$1,'value','user','peer',$2,'')`, id, project)
		}
		root := t.TempDir()
		seed, err := store.NewCollectionManager(2, root)
		if err != nil {
			t.Fatal(err)
		}
		vector := []float32{1, 0}
		for _, name := range []string{"_memories_main", "_memories_other"} {
			if err := seed.Insert(name, "indexed", vector, nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := seed.Close(); err != nil {
			t.Fatal(err)
		}
		cm, err := store.NewCollectionManagerWithOptions(2, root, store.CollectionManagerOptions{Lazy: true})
		if err != nil {
			t.Fatal(err)
		}
		defer cm.Close()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
		}))
		defer server.Close()
		queue, err := memoryindex.NewStore(f.db)
		if err != nil {
			t.Fatal(err)
		}
		_, err = queue.Enqueue(t.Context(), memoryindex.Job{ID: "explicit", MemoryID: "gone", Operation: "delete_vector", OwnerID: "peer", Collection: "deleted", Digest: "delete:gone"})
		if err != nil {
			t.Fatal(err)
		}
		cfg := APIConfig{DB: f.db, Collections: cm, MemoryIndexOutbox: queue, EmbedClient: embed.NewClient(server.URL, "test", 1, 1), EmbedModel: "test"}
		stop := StartMemoryIndexWorker(cfg, time.Millisecond, 1)
		defer stop()
		waitCompleted := func(want int) {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for {
				jobs, err := queue.List(t.Context(), "peer", 10)
				if err != nil {
					t.Fatal(err)
				}
				done := 0
				for _, job := range jobs {
					if job.Status == memoryindex.Completed {
						done++
					}
				}
				if len(jobs) == want && done == want {
					return
				}
				if len(jobs) > want || time.Now().After(deadline) {
					t.Fatalf("want %d completed jobs, got %+v", want, jobs)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		// Explicit work is claimed at startup, even without a search.
		waitCompleted(1)
		if cm.Loaded("_memories_main") || cm.Loaded("_memories_other") {
			t.Fatal("startup opened cold projects")
		}
		for range 4 {
			if _, err := cm.Search("_memories_main", vector, 1); err != nil {
				t.Fatal(err)
			}
		}
		waitCompleted(2)
		if !cm.HasRecord("_memories_main", "missing") || cm.Loaded("_memories_other") {
			t.Fatal("expected recovery of the missing main vector only")
		}
		// An absent legacy sidecar must not turn its empty name into an unfiltered SQL scan.
		_, _ = cm.Search("_memories", vector, 1)
		waitCompleted(3)
		if !cm.HasRecord("_memories", "global") || cm.Loaded("_memories_other") {
			t.Fatal("legacy recovery crossed project boundaries")
		}
		stop()
	})
}
