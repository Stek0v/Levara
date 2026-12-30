package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLazyReopenCoversRecoveredTailOnce(t *testing.T) {
	root := t.TempDir()
	open := func() *CollectionManager {
		t.Helper()
		cm, err := NewCollectionManagerWithOptions(2, root, CollectionManagerOptions{Lazy: true, HNSWSnapshots: true})
		if err != nil {
			t.Fatal(err)
		}
		return cm
	}
	cm := open()
	if err := cm.PrepareInsert("a"); err != nil || cm.Has("a") {
		t.Fatalf("preparation created a missing collection: %v", err)
	}
	if err := cm.Insert("a", "one", []float32{1, 0}, strings.Repeat("x", 80<<10)); err != nil {
		t.Fatal(err)
	}
	// Cross the first page before taking a snapshot.
	batch := make([]BatchItem, 256)
	for i := range batch {
		batch[i] = BatchItem{ID: fmt.Sprint(i), Vector: []float32{0, 1}}
	}
	if errs := cm.BatchInsert("a", batch); len(errs) != 0 {
		t.Fatal(errs)
	}
	// Leave the WAL tail on disk without running the Personal shutdown sweep.
	if err := cm.Close(); err != nil {
		t.Fatal(err)
	}
	stat := func() os.FileInfo {
		t.Helper()
		info, err := os.Stat(filepath.Join(root, "collections", "a", hnswSnapshotFilename))
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	previous := stat()
	for i := range 2 {
		cm = open()
		if cm.Loaded("a") {
			t.Fatal("startup loaded collection")
		}
		if err := cm.PrepareInsert("a"); err != nil || !cm.Loaded("a") {
			t.Fatalf("cold preparation: %v", err)
		}
		db, release, err := cm.Acquire("a")
		if err != nil {
			t.Fatal(err)
		}
		last, _, found := db.Get("255")
		release()
		if !found || len(last) != 2 || last[1] != 1 {
			t.Fatalf("lost last vector across page boundary: %v", last)
		}
		hits, err := cm.Search("a", []float32{1, 0}, 1)
		if err != nil || len(hits) != 1 || hits[0].ID != "one" {
			t.Fatalf("recovered search: %v, hits=%d", err, len(hits))
		}
		if err := cm.Close(); err != nil {
			t.Fatal(err)
		}
		current := stat()
		if os.SameFile(previous, current) != (i == 1) {
			t.Fatalf("unexpected snapshot replacement on reopen %d", i+1)
		}
		previous = current
	}
}

func TestLazyIndexerReusedOffset(t *testing.T) {
	graph := func(v []float32) *HNSWIndex {
		arena := NewVectorArena(2)
		if _, err := arena.Add(v); err != nil {
			t.Fatal(err)
		}
		return NewHNSWIndex(arena, DefaultHNSWConfig())
	}
	a, b := []float32{1, 0}, []float32{0, 1}
	old, current := graph(a), graph(b)
	db := &Levara{indexSignal: make(chan struct{}, 1), hnsw: old,
		pendingVecs: []pendingItem{{id: "same", vector: a}}}
	db.indexSignal <- struct{}{}
	close(db.indexSignal)
	// Hold the first queue read until the worker owns db.mu.RLock.
	db.pendingMu.Lock()
	old.insertMu.Lock()
	done := make(chan struct{})
	go func() { db.indexerLoop(); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for db.mu.TryLock() {
		db.mu.Unlock()
		if time.Now().After(deadline) {
			db.pendingMu.Unlock()
			old.insertMu.Unlock()
			t.Fatal("indexer never read the first generation")
		}
		time.Sleep(time.Millisecond)
	}
	db.pendingMu.Unlock()
	// The old Add is blocked while both ID and offset zero are reused.
	db.mu.Lock()
	db.hnsw = current
	db.pendingVecs = []pendingItem{{id: "same", vector: b}}
	db.mu.Unlock()
	old.insertMu.Unlock()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("indexer stalled")
	}
	if hits := current.Search(b, 1); len(hits) != 1 || hits[0].ID != "same" {
		t.Fatalf("lost new pending record: %v", hits)
	}
}

func TestLazyCompactEmptyGeneration(t *testing.T) {
	cm := lazyFixture(t, true)
	if err := cm.CompactEmpty("b"); err != nil || cm.Loaded("b") {
		t.Fatalf("opened cold collection: %v", err)
	}
	batch := make([]BatchItem, 511)
	ids := make([]string, len(batch))
	for i := range batch {
		ids[i] = fmt.Sprint(i)
		batch[i] = BatchItem{ID: ids[i], Vector: []float32{1, 0}}
	}
	if errs := cm.BatchInsert("a", batch); len(errs) != 0 {
		t.Fatal(errs)
	}
	if errs := cm.BatchDelete("a", ids); len(errs) != 0 {
		t.Fatal(errs)
	}
	if err := cm.CompactEmpty("a"); err != nil || !cm.HasRecord("a", "one") {
		t.Fatalf("compacted live state: %v", err)
	}
	if err := cm.Delete("a", "one"); err != nil {
		t.Fatal(err)
	}
	db := cm.collections["a"]
	dir := filepath.Dir(db.WALPath())
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	if err := cm.CompactEmpty("a"); err == nil || db.arena.Size() != 512 {
		t.Fatalf("staging failure discarded old arena: %v", err)
	}
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}
	if err := cm.CompactEmpty("a"); err != nil || db.arena.Size() != 0 {
		t.Fatalf("empty arena: %v", err)
	}
	if info, err := os.Stat(db.WALPath()); err != nil || info.Size() != 0 {
		t.Fatalf("replacement WAL: %v %v", info, err)
	}
	// Reuse the original ID and offset. Leave the old snapshot on disk.
	if err := cm.Insert("a", "one", []float32{0, 1}, "new"); err != nil {
		t.Fatal(err)
	}
	waitSnapshotIndexReady(t, db, 3*time.Second)
	if n, err := cm.EvictIdle(time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("evict: %d %v", n, err)
	}
	rows, err := cm.Search("a", []float32{0, 1}, 5)
	if err != nil || len(rows) != 1 || rows[0].ID != "one" || rows[0].Score < 0.99 {
		t.Fatalf("stale graph after reopen: %v %v", rows, err)
	}
}

func TestLazyShutdownSnapshotDrain(t *testing.T) {
	for _, stall := range []bool{false, true} {
		t.Run(fmt.Sprintf("stall=%t", stall), func(t *testing.T) {
			cm := lazyFixture(t, true)
			db, release, err := cm.Acquire("a")
			if err != nil {
				t.Fatal(err)
			}
			release()
			snapshot := filepath.Join(cm.basePath, "a", hnswSnapshotFilename)
			old, err := os.Stat(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			db.hnsw.insertMu.Lock()
			if err := cm.Insert("a", "last", []float32{0, 1}, strings.Repeat("x", 80<<10)); err != nil {
				db.hnsw.insertMu.Unlock()
				t.Fatal(err)
			}
			closed := make(chan error, 1)
			go func() { closed <- cm.CloseWithSnapshots() }()
			if !stall {
				deadline := time.Now().Add(time.Second)
				for {
					db.pendingMu.RLock()
					waiting := db.indexDrain != nil
					db.pendingMu.RUnlock()
					if waiting || time.Now().After(deadline) {
						break
					}
					time.Sleep(time.Millisecond)
				}
				db.hnsw.insertMu.Unlock()
			}
			select {
			case err = <-closed:
			case <-time.After(3 * time.Second):
				err = fmt.Errorf("shutdown blocked")
			}
			if stall {
				db.hnsw.insertMu.Unlock()
			}
			if err != nil {
				t.Fatal(err)
			}
			current, err := os.Stat(snapshot)
			if err != nil || os.SameFile(old, current) != stall {
				t.Fatalf("unexpected snapshot publication: %v", err)
			}
			restored, err := NewCollectionManagerWithOptions(2, filepath.Dir(cm.basePath), CollectionManagerOptions{Lazy: true, HNSWSnapshots: true})
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if !restored.HasRecord("a", "last") {
				t.Fatal("lost acknowledged insert")
			}
		})
	}
}

func TestLazyShutdownJoinsSnapshotsAfterFailure(t *testing.T) {
	cm := lazyFixture(t, true)
	snapshot := func(name string) string { return filepath.Join(cm.basePath, name, hnswSnapshotFilename) }
	names := []string{"a", "write", "pinned", "broken", "failed"}
	old := map[string]os.FileInfo{}
	for _, name := range names {
		if err := cm.Insert(name, "saved", []float32{0, 1}, strings.Repeat("x", 80<<10)); err != nil {
			t.Fatal(err)
		}
		db, release, err := cm.Acquire(name)
		if err != nil {
			t.Fatal(err)
		}
		func() { defer release(); waitSnapshotIndexReady(t, db, 3*time.Second) }()
		old[name], err = os.Stat(snapshot(name))
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cm.Get("pinned"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"broken", "failed"} {
		if err := os.Remove(snapshot(name)); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(snapshot(name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cm.CloseWithSnapshots(); err == nil || !strings.Contains(err.Error(), `"broken"`) || !strings.Contains(err.Error(), `"failed"`) {
		t.Fatalf("snapshot error: %v", err)
	}
	for _, name := range names {
		if cm.Loaded(name) {
			t.Fatalf("still open: %s", name)
		}
		if name == "broken" || name == "failed" {
			if err := os.Remove(snapshot(name)); err != nil {
				t.Fatal(err)
			}
			continue
		}
		current, err := os.Stat(snapshot(name))
		if err != nil || os.SameFile(old[name], current) != (name == "pinned") {
			t.Fatalf("unexpected publication for %s: %v", name, err)
		}
	}
	if _, err := os.Stat(snapshot("b")); !os.IsNotExist(err) {
		t.Fatalf("touched cold collection: %v", err)
	}
	restored, err := NewCollectionManagerWithOptions(2, filepath.Dir(cm.basePath), CollectionManagerOptions{Lazy: true, HNSWSnapshots: true})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	for _, name := range names {
		if !restored.HasRecord(name, "saved") {
			t.Fatalf("lost WAL after shutdown: %s", name)
		}
	}
}
