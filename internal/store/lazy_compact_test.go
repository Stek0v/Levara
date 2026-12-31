package store

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestLazyCompactLiveUpdates(t *testing.T) {
	cm := lazyFixture(t, true)
	if err := cm.CompactStale("b"); err != nil || cm.CompactionDue("b") || cm.Loaded("b") {
		t.Fatalf("touched cold collection: %v", err)
	}
	// Keep >256 live IDs across a checkpoint, including the original ID
	// from the snapshot. No delete is needed to generate stale nodes.
	var batch []BatchItem
	for i := range 299 {
		batch = append(batch, BatchItem{ID: fmt.Sprint(i), Vector: []float32{1, 0}, Data: i})
	}
	for i := range 511 {
		batch = append(batch, BatchItem{ID: "one", Vector: []float32{1, 0}, Data: i})
	}
	if errs := cm.BatchInsert("a", batch); len(errs) != 0 {
		t.Fatal(errs)
	}
	db := cm.collections["a"]
	old := db.arena
	if cm.CompactionDue("a") {
		t.Fatal("queued below threshold")
	}
	if err := cm.CompactStale("a"); err != nil || db.arena != old {
		t.Fatalf("compacted below threshold: %v", err)
	}
	if err := cm.Insert("a", "one", []float32{0, 1}, []byte("latest")); err != nil {
		t.Fatal(err)
	}
	if !cm.CompactionDue("a") {
		t.Fatal("missed threshold")
	}
	info, err := os.Stat(db.WALPath())
	if err != nil {
		t.Fatal(err)
	}
	// Missing source data must abort the entire replacement.
	offset := db.index["298"]
	loc := db.metaLocs[offset]
	db.metaLocs[offset] = FileLocation{Offset: 1 << 48, Length: 10}
	if err := cm.CompactStale("a"); err == nil || db.arena != old {
		t.Fatalf("accepted broken source: %v", err)
	}
	db.metaLocs[offset] = loc
	if now, err := os.Stat(db.WALPath()); err != nil || !os.SameFile(info, now) {
		t.Fatalf("replaced WAL on failure: %v", err)
	}
	db.wal.full.Store(true)
	if err := cm.CompactStale("a"); err != nil || db.arena != old {
		t.Fatalf("compacted unconfirmed WAL: %v", err)
	}
	db.wal.full.Store(false)
	if err := cm.CompactStale("a"); err != nil {
		t.Fatal(err)
	}
	if db.arena.Size() != 300 || len(db.hnsw.nodesByIdx) != 300 || db.index["one"] != 299 {
		t.Fatal("expected a dense graph in the original live order")
	}
	if db.metaLocs[db.index["298"]] != loc {
		t.Fatal("rewrote live metadata")
	}
	check := func(cm *CollectionManager) {
		t.Helper()
		hits, err := cm.Search("a", []float32{0, 1}, 5)
		if err != nil || len(hits) != 5 || hits[0].ID != "one" || string(hits[0].Data) != "latest" {
			t.Fatalf("stale top result: %v %v", hits, err)
		}
		if !cm.HasRecord("a", "298") {
			t.Fatal("missing record beyond page boundary")
		}
	}
	check(cm)
	prefix, err := os.ReadFile(db.WALPath())
	if err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(t.TempDir(), "compacted.snapshot")
	if _, err := writeV3HNSWSnapshot(db, snap, prefix); err != nil {
		t.Fatal(err)
	}
	reloaded, _, err := loadV3HNSWSnapshot(snap, db.arena, db.dim, db.hnswCfg, prefix, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.hasBaseCycle(reloaded.Nodes[reloaded.EntryNodeID], 300) {
		t.Fatal("snapshot lost base cycle")
	}
	if err := cm.Insert("a", "tail", []float32{1, 0}, "after"); err != nil {
		t.Fatal(err)
	}
	// Keep the previous HNSW snapshot to simulate exit just after rename.
	if err := cm.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewCollectionManagerWithOptions(2, filepath.Dir(cm.basePath), CollectionManagerOptions{Lazy: true, HNSWSnapshots: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	check(reopened)
	if !reopened.HasRecord("a", "tail") {
		t.Fatal("lost append after WAL replacement")
	}
}

func TestLazyCompactConcurrent(t *testing.T) {
	cm := lazyFixture(t, true)
	if !cm.HasRecord("a", "one") {
		t.Fatal("missing anchor")
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, id := range []string{"left", "right"} {
		wg.Go(func() {
			<-start
			for wave := range 16 {
				batch := make([]BatchItem, 48)
				for i := range batch {
					batch[i] = BatchItem{ID: id, Vector: []float32{0, 1}, Data: wave*len(batch) + i}
				}
				if errs := cm.BatchInsert("a", batch); len(errs) != 0 {
					t.Error(errs)
					return
				}
				if err := cm.CompactStale("a"); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	close(start)
	for range 80 {
		rows, err := cm.Search("a", []float32{1, 0}, 1)
		if err != nil || len(rows) != 1 || rows[0].ID != "one" {
			t.Errorf("lost live anchor: %v %v", rows, err)
			break
		}
		time.Sleep(time.Millisecond)
	}
	wg.Wait()
	check := func() {
		t.Helper()
		db, release, err := cm.Acquire("a")
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if db.Count() != 3 || db.arena.Size()-db.Count() >= 512 {
			t.Fatalf("live=%d slots=%d", db.Count(), db.arena.Size())
		}
		for _, id := range []string{"left", "right"} {
			if _, data, ok := db.Get(id); !ok || string(data) != "767" {
				t.Fatalf("%s: got %s", id, data)
			}
		}
		waitSnapshotIndexReady(t, db, 3*time.Second)
	}
	check()
	if n, err := cm.EvictIdle(time.Now().Add(time.Hour)); n != 1 || err != nil {
		t.Fatalf("eviction: %d %v", n, err)
	}
	check()
}

// Hold only the metadata reader of the building collection. Foreground
// deletes and a cold neighbour must progress before the copy can finish.
func TestLazyCompactDuringCopy(t *testing.T) {
	for _, action := range []string{"delete", "pin", "full", "clear"} {
		t.Run(action, func(t *testing.T) {
			cm := lazyFixture(t, true)
			batch := make([]BatchItem, 513)
			for i := range batch {
				batch[i] = BatchItem{ID: "keep", Vector: []float32{1, 0}, Data: i}
			}
			if errs := cm.BatchInsert("a", batch); len(errs) != 0 {
				t.Fatal(errs)
			}
			db := cm.collections["a"]
			old := db.arena
			wal, err := os.Stat(db.WALPath())
			if err != nil {
				t.Fatal(err)
			}
			db.disk.mu.Lock()
			resume := sync.OnceFunc(db.disk.mu.Unlock)
			defer resume()
			done := make(chan error, 1)
			go func() { done <- cm.CompactStale("a") }()
			pattern := filepath.Join(filepath.Dir(db.WALPath()), ".compact-*.wal")
			deadline := time.Now().Add(3 * time.Second)
			for {
				if files, _ := filepath.Glob(pattern); len(files) > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("copy never started")
				}
				time.Sleep(time.Millisecond)
			}
			changed := make(chan error, 1)
			go func() {
				if !cm.HasRecord("b", "one") || !cm.HasRecord("a", "one") {
					changed <- fmt.Errorf("live handle unavailable")
					return
				}
				switch action {
				case "pin":
					_, err := cm.Get("a")
					changed <- err
					return
				case "full":
					db.wal.full.Store(true)
				case "clear":
					db.Clear()
				default:
					changed <- cm.Delete("a", "one")
					return
				}
				changed <- nil
			}()
			select {
			case err := <-changed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("foreground request stalled behind rebuild")
			}
			syncs := db.wal.SyncCount()
			resume()
			err = <-done
			db.wal.full.Store(false)
			if (err != nil) != (action == "full") {
				t.Fatalf("publication error: %v", err)
			}
			if files, _ := filepath.Glob(pattern); len(files) != 0 {
				t.Fatal(files)
			}
			now, err := os.Stat(db.WALPath())
			if err != nil || os.SameFile(wal, now) == (action == "delete") {
				t.Fatalf("unexpected WAL replacement: %v", err)
			}
			if action != "delete" {
				return
			}
			// The first pass already had a pending delete. Only the
			// converged pass should force another source sync.
			if n := db.wal.SyncCount() - syncs; n != 1 {
				t.Fatalf("source syncs after delete = %d, want 1", n)
			}
			if db.arena == old || db.Count() != 1 || cm.HasRecord("a", "one") {
				t.Fatal("delete lost on publication")
			}
			if err := cm.Close(); err != nil {
				t.Fatal(err)
			}
			replay, err := NewLevara(2, db.DiskPath())
			if err != nil {
				t.Fatal(err)
			}
			defer replay.Close()
			if _, data, ok := replay.Get("keep"); !ok || string(data) != "512" || replay.Count() != 1 {
				t.Fatal("delete lost on replay")
			}
		})
	}
}

// Stall the original WAL sync after admission, before it acquires wal.mu.
// A cold neighbour needs the exclusive registry lock to open its own WAL.
func TestLazyCompactSlowSourceSync(t *testing.T) {
	cm := lazyFixture(t, true)
	db, release, err := cm.Acquire("a")
	if err != nil {
		t.Fatal(err)
	}
	db.wal.smallBatch = true // before the first commit on this handle
	release()
	batch := make([]BatchItem, 512)
	for i := range batch {
		batch[i] = BatchItem{ID: "one", Vector: []float32{1, 0}, Data: i}
	}
	if errs := cm.BatchInsert("a", batch); len(errs) != 0 {
		t.Fatal(errs)
	}
	waitSnapshotIndexReady(t, db, 3*time.Second)
	db.wal.mu.Lock()
	resume := sync.OnceFunc(db.wal.mu.Unlock)
	defer resume()
	done := make(chan error, 1)
	go func() { done <- cm.CompactStale("a") }()
	deadline := time.Now().Add(3 * time.Second)
	for db.wal.admission.TryLock() {
		db.wal.admission.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("source sync never started")
		}
		time.Sleep(time.Millisecond)
	}
	neighbor := make(chan error, 1)
	go func() {
		if !cm.HasRecord("b", "one") {
			neighbor <- fmt.Errorf("cold neighbour unavailable")
			return
		}
		neighbor <- cm.Insert("b", "two", []float32{0, 1}, nil)
	}()
	select {
	case err := <-neighbor:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("neighbour blocked on unrelated WAL sync")
	}
	// Eviction can now reach Close while the original sync is waiting.
	// The detached builder must abandon its stage even if Close wins.
	evicted := make(chan error, 1)
	go func() {
		_, err := cm.EvictIdle(time.Now().Add(time.Hour))
		evicted <- err
	}()
	for !db.wal.closed.Load() {
		if time.Now().After(deadline) {
			t.Fatal("eviction stalled before Close")
		}
		time.Sleep(time.Millisecond)
	}
	resume()
	if err := <-evicted; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if cm.Loaded("a") || !cm.HasRecord("a", "one") || !cm.HasRecord("b", "two") {
		t.Fatal("lost records across eviction during WAL sync")
	}
}

func TestLazyCompactRemapsLiveLinks(t *testing.T) {
	cfg := DefaultHNSWConfig()
	old := NewHNSWIndex(NewVectorArena(2), cfg)
	// "a" moved from 0 to 3. Slot 2 has not reached the async indexer.
	for _, node := range []*HNSWNode{
		{ID: "a", Layer: 2, ArenaOffset: 0, Connections: [][]uint32{{1}, {1}, nil}},
		{ID: "b", Layer: 1, ArenaOffset: 1, Connections: [][]uint32{{3}, {0, 3}}},
		{ID: "a", Layer: 1, ArenaOffset: 3, Connections: [][]uint32{{0}, {1}}},
	} {
		old.Nodes[node.ID] = node
		old.registerNode(node)
	}
	old.MarkDeleted(0)
	h := NewHNSWIndex(NewVectorArena(2), cfg)
	h.copyLiveLinks(old, []rebuildRecord{{id: "b", slot: 1}, {id: "pending", slot: 2}, {id: "a", slot: 3}})
	if h.MaxLayer != 1 || h.EntryNodeID != "b" || !h.hasBaseCycle(h.Nodes["b"], 3) || h.Nodes["pending"].ArenaOffset != 1 {
		t.Fatal("invalid entry or base cycle through the pending slot")
	}
	if got := h.Nodes["b"].Connections[1]; len(got) != 1 || got[0] != 2 {
		t.Fatalf("upper links %v", got)
	}
	h.Nodes["a"].Connections[1][0] = 2
	if old.Nodes["a"].Connections[1][0] != 1 || old.Nodes["b"].Connections[1][1] != 3 {
		t.Fatal("mutated source graph")
	}
}

func TestLazySerializedMemoryWrites(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		cm, err := NewCollectionManagerWithOptions(2, t.TempDir(), CollectionManagerOptions{Lazy: true, SerializedMemoryWrites: enabled})
		if err != nil {
			t.Fatal(err)
		}
		defer cm.Close()
		for name, want := range map[string]bool{"_memories": enabled, "_memories_ab": enabled, "_memoriesX": false, "raw": false} {
			if err := cm.CreateWithDim(name, 2, "test-encoder", "cosine"); err != nil {
				t.Fatal(err)
			}
			db := cm.collections[name]
			if db.wal.smallBatch != want || (db.writes != nil) != want {
				t.Errorf("enabled=%v %s: smallBatch=%v admission=%v, want %v", enabled, name, db.wal.smallBatch, db.writes != nil, want)
			}
		}
	}
}

func TestLazySerializedMemoryReopen(t *testing.T) {
	const name = "_memories_local"
	cm, err := NewCollectionManagerWithOptions(128, t.TempDir(), CollectionManagerOptions{Lazy: true, HNSWSnapshots: true, SerializedMemoryWrites: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.Close()
	if err := cm.CreateWithDim(name, 128, "test-encoder", "cosine"); err != nil {
		t.Fatal(err)
	}
	// Cross both the 128-row threshold and the 64 KiB idle snapshot threshold.
	batch := make([]BatchItem, 129)
	for i := range batch {
		batch[i] = BatchItem{ID: fmt.Sprint(i), Vector: make([]float32, 128)}
	}
	if errs := cm.BatchInsert(name, batch); len(errs) != 0 {
		t.Fatal(errs)
	}
	waitSnapshotIndexReady(t, cm.collections[name], 10*time.Second)
	if n, err := cm.EvictIdle(time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("eviction: %d, %v", n, err)
	}
	db, release, err := cm.Acquire(name)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if db.wal.snapshotPrefix <= 0 || !db.wal.smallBatch || db.writes == nil || db.hnsw.fastReplace {
		t.Fatalf("prefix=%d adaptive=%v admission=%v fastReplace=%v", db.wal.snapshotPrefix, db.wal.smallBatch, db.writes != nil, db.hnsw.fastReplace)
	}
	var wg sync.WaitGroup
	for i := range 3 {
		wg.Go(func() {
			id := fmt.Sprintf("new-%d", i)
			if err := cm.Insert(name, id, make([]float32, 128), nil); err != nil {
				t.Error(err)
				return
			}
			if got := cm.GetMeta(name).RecordCount; got < len(batch)+1 || got > len(batch)+3 {
				t.Errorf("count %d", got)
			}
			if err := cm.Delete(name, id); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := cm.GetMeta(name).RecordCount; got != len(batch) {
		t.Fatalf("final count %d", got)
	}
}

func TestLazySnapshotAfterSmallCompaction(t *testing.T) {
	cm := lazyFixture(t, true)
	items := make([]BatchItem, 512)
	for i := range items {
		items[i] = BatchItem{ID: "one", Vector: []float32{0, 1}, Data: i}
	}
	if errs := cm.BatchInsert("a", items); len(errs) != 0 {
		t.Fatal(errs)
	}
	if err := cm.CompactStale("a"); err != nil {
		t.Fatal(err)
	}
	db := cm.collections["a"]
	info, err := os.Stat(db.WALPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= 0 || info.Size() >= 64<<10 || db.wal.snapshotPrefix != 0 {
		t.Fatal("expected a small replacement WAL")
	}
	if err := cm.CloseWithSnapshots(); err != nil {
		t.Fatal(err)
	}
	if db.wal.snapshotPrefix != info.Size() {
		t.Fatalf("snapshot covers %d of %d bytes after compaction", db.wal.snapshotPrefix, info.Size())
	}
}
