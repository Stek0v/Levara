package http

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/mcp"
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
		if err := queue.PrepareWrites(); err != nil {
			t.Fatal(err)
		}
		h.memorySave, err = mcp.PrepareMemorySave(&h)
		if err != nil {
			t.Fatal(err)
		}
		save := func(value string) {
			t.Helper()
			res := h.toolSaveMemory(ctx, nil, map[string]any{"collection": "main", "key": "k", "value": value})
			if res.IsError {
				t.Fatal(res)
			}
		}
		queue.RearmRunning = true
		save("A")
		// Prepared writes must still roll the source back with the outbox.
		queue.SetEncoderResolver(func(string) (string, int, error) { return "", 0, context.Canceled })
		bad := h.toolSaveMemory(ctx, nil, map[string]any{"collection": "main", "key": "k", "value": "reject"})
		queue.SetEncoderResolver(nil)
		var value string
		if err := f.db.QueryRow("SELECT value FROM memories WHERE key='k' AND collection_name='main'").Scan(&value); err != nil || !bad.IsError || value != "A" {
			t.Fatalf("source rollback: value %q err %v result %+v", value, err, bad)
		}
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

func TestIndexDuty(t *testing.T) {
	for _, tc := range []struct {
		duty   int
		search bool
		want   time.Duration
	}{{100, false, 0}, {50, false, time.Second}, {50, true, 3 * time.Second}, {1, true, 99 * time.Second}} {
		if got := indexRest(time.Second, tc.duty, tc.search); got != tc.want {
			t.Errorf("%+v: %s", tc, got)
		}
	}
}

func TestIndexDutyProviderFailure(t *testing.T) {
	db := newMCPMemoryBehaviorDB(t)
	queue, err := memoryindex.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	queue.IndexDuty, queue.RearmRunning = 1, true
	cfg, cleanup := newWorkspaceTestConfig(t)
	defer cleanup()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(30 * time.Millisecond)
		http.Error(w, "invalid input", http.StatusBadRequest)
	}))
	defer server.Close()
	cfg.DB, cfg.MemoryIndexOutbox = db, queue
	cfg.EmbedClient, cfg.EmbedEndpoint, cfg.EmbedModel = embed.NewClient(server.URL, "test", 1, 1), server.URL, "test"
	h := mcpHandler{cfg: cfg}
	if res := h.toolSaveMemory(t.Context(), nil, map[string]any{"collection": "main", "key": "k", "value": "value"}); res.IsError {
		t.Fatal(res)
	}
	// A second rest on top of retry backoff would take at least 2.97 s.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if !runMemoryIndexJob(ctx, cfg) {
		t.Fatalf("failure stalled queue: %v", ctx.Err())
	}
	if counts, err := queue.Counts(ctx); err != nil || counts[memoryindex.Failed] != 1 {
		t.Fatalf("retry: %v %v", counts, err)
	}
}

func TestIndexDutyBoundedDrain(t *testing.T) {
	var b indexBudget
	for _, tc := range []struct {
		search, drain bool
		want, credit  time.Duration
	}{
		{false, true, 1, 0}, // no credit at cold start
		{true, false, 3, 2},
		{true, false, 3, 4},
		{true, false, 3, 6},
		{true, false, 3, 8},
		{true, false, 3, 8}, // capped under prolonged traffic
		{true, true, 0, 7},
		{true, false, 3, 8}, // new search gets priority
		{false, true, 0, 7},
		{false, true, 0, 6},
		{false, true, 0, 5},
		{false, true, 0, 4},
		{false, true, 0, 3},
		{false, true, 0, 2},
		{false, true, 0, 1},
		{false, true, 0, 0},
		{true, true, 1, 0}, // quiet but still inside the longer pair window
	} {
		got := b.pause(time.Second, 50, tc.search, tc.drain)
		if got != tc.want*time.Second || b.credit != tc.credit*time.Second {
			t.Fatalf("%+v: pause %v credit %v", tc, got, b.credit)
		}
	}
	b.credit = 10 * time.Millisecond
	if got := b.pause(time.Second, 50, false, true); got != 990*time.Millisecond || b.credit != 0 {
		t.Fatalf("partial credit: %v, %v", got, b.credit)
	}
}

func TestIndexDutyReusesOnlyCurrentPublication(t *testing.T) {
	cm, err := store.NewCollectionManagerWithOptions(2, t.TempDir(), store.CollectionManagerOptions{Lazy: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.Close()
	contract := store.EmbeddingContract{Encoder: "test", Dim: 2, Pooling: "mean"}
	if err := cm.CreateWithContract("_memories_c", contract); err != nil {
		t.Fatal(err)
	}
	client, err := embed.NewClient("http://127.0.0.1:1", "test", 1, 1).WithCollectionRoutes("{}", contract)
	if err != nil {
		t.Fatal(err)
	}
	cfg := APIConfig{Collections: cm}
	job := memoryindex.Job{Attempts: 1, Model: "test", Dimension: 2, Collection: "c", OwnerID: "u", MemoryID: "m"}
	work := indexWork{client: client, key: "k", value: "A", job: job}
	meta := map[string]string{"embedding_version": client.ContractVersion(), "key": "k", "value": "A", "collection": "c", "owner_id": "u", "memory_id": "m"}
	insert := func() {
		t.Helper()
		if err := cm.InsertWithVersion("_memories_c", "m", []float32{1, 0}, meta, client.ContractVersion()); err != nil {
			t.Fatal(err)
		}
	}
	for key, original := range meta {
		if key == "embedding_version" {
			continue // the store rejects writes with mismatched versions
		}
		meta[key] = "different"
		insert()
		if work.reusePublished(cfg) {
			t.Fatalf("reused mismatched %s", key)
		}
		meta[key] = original
	}
	insert()
	if !work.reusePublished(cfg) || len(work.vec) != 2 || work.vec[0] != 1 {
		t.Fatal("matching vector missed")
	}
	work.vec[0] = 0
	if !work.reusePublished(cfg) || work.vec[0] != 1 {
		t.Fatal("aliased native storage")
	}
	contract.Pooling = "cls"
	work.client, err = client.WithCollectionRoutes("{}", contract)
	if err != nil || work.reusePublished(cfg) {
		t.Fatalf("encoder version guard: %v", err)
	}
	work.client = client
	work.job.Attempts++
	if work.reusePublished(cfg) {
		t.Fatal("reused on retry")
	}
	var budget indexBudget
	ready := make(chan struct{}, 1)
	ready <- struct{}{}
	if budget.draining(ready, client) || budget.lastWrite.IsZero() {
		t.Fatal("missed write burst")
	}
	budget.lastWrite = time.Now().Add(-time.Second)
	if !budget.draining(ready, client) {
		t.Fatal("did not drain after writes stopped")
	}
}
