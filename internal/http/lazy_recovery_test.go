package http

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/memoryindex"
)

func TestLazyMemoryWriterCancellation(t *testing.T) {
	cfg := APIConfig{PersonalMemoryWriter: make(chan struct{}, 1)}
	release, err := cfg.lockMemoryWriter(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cfg.lockMemoryWriter(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting writer: %v", err)
	}
	release()
	if len(cfg.PersonalMemoryWriter) != 0 {
		t.Fatal("canceled waiter retained the writer")
	}
}

func TestLazyIndexWriterIsolation(t *testing.T) {
	front := APIConfig{PersonalMemoryWriter: make(chan struct{}, 1)}
	back := front
	back.indexWriter = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// A busy background queue cannot occupy the shared writer twice.
	back.indexWriter <- struct{}{}
	if _, err := back.lockMemoryWriter(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("index queue: %v", err)
	}
	release, err := front.lockMemoryWriter(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	<-back.indexWriter
	if _, err := back.lockMemoryWriter(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("shared writer: %v", err)
	}
	release()
	if len(back.indexWriter) != 0 {
		t.Fatal("canceled indexer leaked admission")
	}
	release, err = back.lockMemoryWriter(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(front.PersonalMemoryWriter) != 1 || len(back.indexWriter) != 1 {
		t.Fatal("indexer must own both permits")
	}
	release()
	if len(front.PersonalMemoryWriter) != 0 || len(back.indexWriter) != 0 {
		t.Fatal("finished indexer leaked admission")
	}
}

func TestLazyMemoryIndexStaleColdOpen(t *testing.T) {
	documentHTTPDialects(t, func(t *testing.T, f *documentHTTPFixture) {
		const name = "_memories_main"
		root := t.TempDir()
		cm, err := store.NewCollectionManagerWithOptions(2, root, store.CollectionManagerOptions{Lazy: true})
		if err != nil {
			t.Fatal(err)
		}
		defer cm.Close()
		if err := cm.Create(name); err != nil {
			t.Fatal(err)
		}
		if n, err := cm.EvictIdle(time.Now().Add(time.Hour)); err != nil || n != 1 {
			t.Fatalf("evict: %d %v", n, err)
		}
		wal := filepath.Join(root, "collections", name, "meta.bin.wal")
		if err := os.Rename(wal, wal+".bak"); err != nil {
			t.Fatal(err)
		}
		f.exec("INSERT INTO memories(id,key,value,type,owner_id,collection_name) VALUES('cold','k','v','user','peer','main')")
		cfg := APIConfig{DB: f.db, Collections: cm, PersonalMemoryWriter: make(chan struct{}, 1)}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(cfg.PersonalMemoryWriter) != 0 {
				t.Error("embedding held the writer")
			}
			if _, err := f.db.ExecContext(r.Context(), "DELETE FROM memories WHERE id='cold'"); err != nil {
				t.Error(err)
			}
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
		}))
		defer server.Close()
		cfg.EmbedClient = embed.NewClient(server.URL, "test", 1, 1)
		job := memoryindex.Job{MemoryID: "cold", Operation: "upsert_vector", OwnerID: "peer", Collection: "main", Digest: fmt.Sprintf("%x", sha256.Sum256([]byte("k\x00v")))}
		if err := executeMemoryIndexJob(t.Context(), cfg, job); err != nil {
			t.Fatalf("stale job was retried: %v", err)
		}
		if _, err := os.Stat(wal); !errors.Is(err, os.ErrNotExist) || cm.Loaded(name) {
			t.Fatal("stale job recreated a missing WAL")
		}
	})
}

func TestLazyMemoryWriterWakesAfterCommit(t *testing.T) {
	db := newMCPMemoryBehaviorDB(t)
	queue, err := memoryindex.NewStore(db)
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
	cfg := APIConfig{DB: db, Collections: cm, MemoryIndexOutbox: queue, EmbedEndpoint: server.URL,
		EmbedClient: embed.NewClient(server.URL, "test", 1, 1), EmbedModel: "test",
		PersonalMemoryWriter: make(chan struct{}, 1), PersonalMemoryReady: make(chan struct{}, 1)}
	h := mcpHandler{cfg: cfg}
	if !h.toolSaveMemory(t.Context(), nil, nil).IsError || len(cfg.PersonalMemoryReady) != 0 {
		t.Fatal("invalid save woke the worker")
	}
	stop := StartMemoryIndexWorker(cfg, time.Hour, 1)
	defer stop()
	for _, key := range []string{"a", "b"} {
		result := h.toolSaveMemory(t.Context(), nil, map[string]any{"key": key, "value": "v", "collection": "main"})
		if result.IsError || !queue.WaitReady(t.Context(), "main", "", 3*time.Second) {
			t.Fatalf("worker did not drain before the polling interval: %+v", result)
		}
	}
	jobs, err := queue.List(t.Context(), "", 10)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
	for _, job := range jobs {
		if job.Status != memoryindex.Completed || job.Attempts != 1 || !cm.HasRecord("_memories_main", job.MemoryID) {
			t.Fatalf("publication: %+v", job)
		}
	}
	id := jobs[0].MemoryID
	result := h.toolDeleteMemory(t.Context(), map[string]any{"memory_id": id})
	if result.IsError || !queue.WaitReady(t.Context(), "main", "", 3*time.Second) || cm.HasRecord("_memories_main", id) {
		t.Fatalf("delete did not wake the worker: %+v", result)
	}
}

func TestLazyGraphMaintenance(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	started := make(chan string, 4)
	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	defer func() { cancel(); release(); wg.Wait() }()
	schedule := startGraphMaintenance(ctx, &wg, func(name string) error {
		started <- name
		<-unblock
		return nil
	})
	next := func() string {
		t.Helper()
		select {
		case s := <-started:
			return s
		case <-time.After(3 * time.Second):
			t.Fatal("missing maintenance")
		}
		return ""
	}
	schedule("a")
	if next() != "a" {
		t.Fatal("wrong target")
	}
	for range 1000 {
		schedule("a")
		schedule("b")
	}
	release()
	if first, second := next(), next(); first == second {
		t.Fatal("duplicate work or lost collection")
	}
	cancel()
	wg.Wait()
	if len(started) != 0 {
		t.Fatal("not coalesced")
	}
}
