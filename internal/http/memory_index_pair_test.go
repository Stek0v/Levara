package http

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/memoryindex"
)

func TestLazyIndexPair(t *testing.T) {
	t.Run("replacement", func(t *testing.T) { checkIndexPair(t, false) })
	t.Run("short_response", func(t *testing.T) { checkIndexPair(t, true) })
}

func checkIndexPair(t *testing.T, short bool) {
	documentHTTPDialects(t, func(t *testing.T, f *documentHTTPFixture) {
		ctx := t.Context()
		queue, err := memoryindex.NewStore(f.db)
		if err != nil {
			t.Fatal(err)
		}
		queue.RearmRunning = true
		cm, err := store.NewCollectionManagerWithOptions(2, t.TempDir(), store.CollectionManagerOptions{Lazy: true})
		if err != nil {
			t.Fatal(err)
		}
		defer cm.Close()

		inputs := make(chan []string, 2)
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Input []string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			inputs <- body.Input
			select {
			case <-release:
			case <-time.After(5 * time.Second):
				t.Error("writer blocked during inference")
			}
			if short {
				_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"index":1,"embedding":[0,1]},{"index":0,"embedding":[1,0]}]}`)
		}))
		defer server.Close()
		cfg := APIConfig{DB: f.db, Collections: cm, MemoryIndexOutbox: queue,
			PersonalMemoryWriter: make(chan struct{}, 1), indexWriter: make(chan struct{}, 1),
			EmbedEndpoint: server.URL, EmbedClient: embed.NewClient(server.URL, "test", 16, 1), EmbedModel: "test"}
		h := mcpHandler{cfg: cfg}
		save := func(key, value string) string {
			t.Helper()
			res := h.toolSaveMemory(ctx, nil, map[string]any{"collection": "main", "key": key, "value": value})
			if res.IsError {
				t.Fatal(res)
			}
			var id string
			if err := f.db.QueryRow(Q("SELECT id FROM memories WHERE key=$1"), key).Scan(&id); err != nil {
				t.Fatal(err)
			}
			return id
		}
		a := save("first", "A")
		b := save("second", "B")
		done := make(chan bool, 1)
		go func() { done <- runMemoryIndexJob(ctx, cfg) }()
		var batch []string
		select {
		case batch = <-inputs:
		case <-time.After(3 * time.Second):
			t.Fatal("no request")
		}
		if !short {
			save("first", "changed")
			save("first", "A")
		}
		close(release)
		if !<-done || len(batch) != 2 || len(inputs) != 0 {
			t.Fatalf("requests: %v + %d", batch, len(inputs))
		}
		forward := batch[0] == "first A" && batch[1] == "second B"
		reverse := batch[0] == "second B" && batch[1] == "first A"
		if !forward && !reverse {
			t.Fatalf("unexpected inputs: %v", batch)
		}
		if short {
			if counts, err := queue.Counts(ctx); err != nil || counts[memoryindex.Failed] != 2 ||
				cm.HasRecord("_memories_main", a) || cm.HasRecord("_memories_main", b) {
				t.Fatalf("partial response published: %v %v", counts, err)
			}
			// Advance both retries and require separate provider calls.
			if _, err := f.db.Exec("UPDATE memory_index_jobs SET next_run_at='' WHERE status='failed'"); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if !runMemoryIndexJob(ctx, cfg) || len(inputs) != 1 || len(<-inputs) != 1 {
					t.Fatal("expected singleton retry")
				}
			}
			if !queue.WaitReady(ctx, "main", "", 0) || !cm.HasRecord("_memories_main", a) || !cm.HasRecord("_memories_main", b) {
				t.Fatal("retry failed to publish both inputs")
			}
			return
		}
		if cm.HasRecord("_memories_main", a) {
			t.Fatal("stale claim published after A-B-A")
		}
		col, err := cm.Get("_memories_main")
		if err != nil {
			t.Fatal(err)
		}
		vec, _, ok := col.Get(b)
		if !ok || len(vec) != 2 || (batch[0] == "second B" && vec[0] != 1) || (batch[1] == "second B" && vec[1] != 1) {
			t.Fatalf("wrong vector for sibling: %v => %v", batch, vec)
		}
		if counts, err := queue.Counts(ctx); err != nil || counts[memoryindex.Running] != 0 || counts[memoryindex.Pending] != 2 || counts[memoryindex.Completed] != 1 {
			t.Fatalf("independent publication: %v %v", counts, err)
		}
	})
}
