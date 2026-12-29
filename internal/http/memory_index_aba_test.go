package http

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/memoryindex"
)

func TestLazyIndexRecoveryRetriesBeforeClaim(t *testing.T) {
	db := newMCPMemoryBehaviorDB(t)
	ctx := t.Context()
	queue, err := memoryindex.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"interrupted", "waiting"} {
		if _, err := queue.Enqueue(ctx, memoryindex.Job{MemoryID: id, Operation: "upsert_vector", Digest: id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, err := queue.Claim(ctx); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	// The recovery UPDATE fails without rolling back earlier trigger actions.
	if _, err := db.Exec(`CREATE TABLE recovery_attempts(n INTEGER);
		CREATE TRIGGER block_recovery BEFORE UPDATE ON memory_index_jobs
		WHEN OLD.status='running' AND NEW.status='pending' BEGIN
			INSERT INTO recovery_attempts VALUES(1);
			SELECT RAISE(FAIL,'temporary recovery failure');
		END`); err != nil {
		t.Fatal(err)
	}
	cm, err := store.NewCollectionManagerWithOptions(2, t.TempDir(), store.CollectionManagerOptions{Lazy: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.Close()
	stop := StartMemoryIndexWorker(APIConfig{DB: db, MemoryIndexOutbox: queue, Collections: cm}, time.Millisecond, 2)
	defer stop()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var n int
		if err := db.QueryRow("SELECT count(*) FROM recovery_attempts").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("startup recovery was not retried")
		}
		time.Sleep(time.Millisecond)
	}
	if counts, err := queue.Counts(ctx); err != nil || counts[memoryindex.Pending] != 1 || counts[memoryindex.Running] != 1 {
		t.Fatalf("claimed during recovery: %v %v", counts, err)
	}
	if _, err := db.Exec("DROP TRIGGER block_recovery"); err != nil {
		t.Fatal(err)
	}
	if !queue.WaitReady(ctx, "", "", 3*time.Second) {
		t.Fatal("queue stuck after successful recovery")
	}
	if counts, err := queue.Counts(ctx); err != nil || counts[memoryindex.Completed] != 2 {
		t.Fatalf("recovered jobs: %v %v", counts, err)
	}
}

// Pause the worker between its stale check and its final acknowledgement.
func TestLazyIndexABA(t *testing.T) {
	documentHTTPDialects(t, func(t *testing.T, f *documentHTTPFixture) {
		ctx := t.Context()
		queue, err := memoryindex.NewStore(f.db)
		if err != nil {
			t.Fatal(err)
		}
		cm, err := store.NewCollectionManagerWithOptions(2, t.TempDir(), store.CollectionManagerOptions{Lazy: true})
		if err != nil {
			t.Fatal(err)
		}
		defer cm.Close()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
		}))
		defer server.Close()
		cfg := APIConfig{DB: f.db, Collections: cm, MemoryIndexOutbox: queue,
			EmbedEndpoint: server.URL, EmbedClient: embed.NewClient(server.URL, "test", 1, 1), EmbedModel: "test"}
		h := mcpHandler{cfg: cfg}
		save := func(value string) {
			t.Helper()
			res := h.toolSaveMemory(ctx, nil, map[string]any{"collection": "main", "key": "k", "value": value})
			if res.IsError {
				t.Fatal(res)
			}
		}
		queue.RearmRunning = true
		save("A")
		old, ok, err := queue.Claim(ctx)
		if err != nil || !ok {
			t.Fatalf("claim: %v %v", ok, err)
		}
		scope := "main"
		if _, err := enqueueMissingMemoryVectors(ctx, cfg, &scope); err != nil {
			t.Fatal(err)
		}
		if counts, err := queue.Counts(ctx); err != nil || counts[memoryindex.Running] != 1 {
			t.Fatalf("reconciliation re-armed the current claim: %v %v", counts, err)
		}
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		pending, err := queue.EnqueueTx(ctx, tx, old)
		rollback := tx.Rollback()
		if err != nil || rollback != nil || pending.Status != memoryindex.Pending {
			t.Fatalf("transactional enqueue: %v %v %v", pending, err, rollback)
		}
		if counts, err := queue.Counts(ctx); err != nil || counts[memoryindex.Running] != 1 {
			t.Fatalf("rollback changed claim: %v %v", counts, err)
		}
		save("B")
		if err := executeMemoryIndexJob(ctx, cfg, old); err != nil {
			t.Fatal(err)
		}
		save("A")
		if err := queue.Finish(ctx, old, nil, 5, time.Second); err != nil {
			t.Fatal(err)
		}
		// The old attempt must not publish even though its digest is current again.
		next, ok, err := queue.Claim(ctx)
		if err != nil || !ok || next.ID != old.ID || next.Attempts != old.Attempts+1 {
			t.Fatalf("restored claim: %+v %v", next, err)
		}
		if err := executeIndexEffect(ctx, cfg, old, &sql.NullString{}); err != nil || cm.HasRecord("_memories_main", old.MemoryID) {
			t.Fatalf("stale publication: %v", err)
		}
		if err := queue.Finish(ctx, old, nil, 5, time.Second); err != nil {
			t.Fatal(err)
		}
		if err := executeIndexEffect(ctx, cfg, next, &sql.NullString{}); err != nil {
			t.Fatal(err)
		}
		if err := queue.Finish(ctx, next, nil, 5, time.Second); err != nil {
			t.Fatal(err)
		}
		if !runMemoryIndexJob(ctx, cfg) {
			t.Fatal("missing superseded B")
		}
		if !queue.WaitReady(ctx, "main", "", 0) || !cm.HasRecord("_memories_main", old.MemoryID) {
			t.Fatal("restored A lost after stale acknowledgement")
		}
	})
}
