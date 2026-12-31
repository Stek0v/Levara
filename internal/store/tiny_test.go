package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestTinySnapshotGrowth(t *testing.T) {
	dir := t.TempDir()
	path, snapshot := filepath.Join(dir, "meta.bin"), filepath.Join(dir, "hnsw.snapshot")
	db, err := NewLevara(256, path, DefaultHNSWConfig())
	if err != nil {
		t.Fatal(err)
	}
	records := func(lo, hi int) []BatchItem {
		rows := make([]BatchItem, 0, hi-lo)
		for i := lo; i < hi; i++ {
			v := make([]float32, 256)
			v[i%256] = 1
			rows = append(rows, BatchItem{ID: fmt.Sprint(i), Vector: v, Data: 1000 + i})
		}
		return rows
	}
	if errs := db.BatchInsert(records(0, 128)); len(errs) > 0 {
		t.Fatal(errs)
	}
	waitSnapshotIndexReady(t, db, 10*time.Second)
	prefix, err := os.ReadFile(path + ".wal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = writeV3HNSWSnapshot(db, snapshot, prefix); err != nil {
		t.Fatal(err)
	}
	reopen := func() {
		t.Helper()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, err = openV3SnapshotLevara(256, path, snapshot, true)
		if err != nil {
			t.Fatal(err)
		}
	}
	reopen()
	if !db.wal.smallBatch || len(db.arena.pages[0]) != 256*256*4 {
		t.Fatal("expected compact arena and small batches")
	}
	if len(db.disk.prefix) != 128*len("1000") {
		t.Fatal("missing replay metadata")
	}
	loc := db.metaLocs[db.index["79"]]
	first, err := db.disk.Read(loc)
	if err != nil {
		t.Fatal(err)
	}
	first[0] = 'X'
	if data, err := db.disk.Read(loc); err != nil || string(data) != "1079" {
		t.Fatalf("caller modified cached metadata: %q, %v", data, err)
	}
	cm := writeTestManager()
	cm.collections["a"] = db
	cm.trackLocked("a")
	size, syncs := db.disk.pos, db.wal.SyncCount()
	if err := db.Insert("79", records(78, 79)[0].Vector, 1079); err != nil {
		t.Fatal(err)
	}
	if errs := db.BatchInsert([]BatchItem{
		{ID: "78", Vector: records(79, 80)[0].Vector, Data: 1078},
		{ID: "77", Vector: records(77, 78)[0].Vector, Data: 2077},
	}); len(errs) != 0 {
		t.Fatal(errs)
	}
	// This location was appended after replay, outside the cached prefix.
	if err := db.Insert("77", records(77, 78)[0].Vector, 2077); err != nil {
		t.Fatal(err)
	}
	if db.disk.pos != size+4 || db.wal.SyncCount() != syncs+3 {
		t.Fatalf("want only changed metadata appended and three WAL syncs, bytes=%d syncs=%d",
			db.disk.pos-size, db.wal.SyncCount()-syncs)
	}
	// Inspect the persisted bytes before Close can flush leftover buffers.
	results := make(chan []error, 2)
	for _, rows := range [][]BatchItem{records(128, 192), records(192, 257)} {
		go func() { results <- db.BatchInsert(rows) }()
	}
	for range 2 {
		if errs := <-results; len(errs) > 0 {
			t.Fatal(errs)
		}
	}
	waitSnapshotIndexReady(t, db, 10*time.Second)
	if _, data, ok := db.Get("200"); !ok || string(data) != "1200" {
		t.Fatalf("uncached tail: %q, found=%v", data, ok)
	}
	copyPath := filepath.Join(t.TempDir(), "copy.bin")
	data, err := os.ReadFile(path + ".wal")
	if err != nil {
		t.Fatal(err)
	}
	// Validate the optimized graph separately. The reopen below still
	// replays the original snapshot plus its entire replacement tail.
	fresh := filepath.Join(dir, "updated.snapshot")
	if _, err := writeV3HNSWSnapshot(db, fresh, data); err != nil {
		t.Fatal(err)
	}
	graph, _, err := loadV3HNSWSnapshot(fresh, db.arena, db.dim, db.hnswCfg, data, false)
	if err != nil {
		t.Fatal(err)
	}
	// A pending replacement retired before indexing leaves a valid hole.
	count := 0
	for _, node := range graph.nodesByIdx {
		if node != nil {
			count++
		}
	}
	if graph.legacyBaseLinks || !graph.hasBaseCycle(graph.Nodes[graph.EntryNodeID], count) {
		t.Fatal("snapshot lost the base cycle")
	}
	if err := os.WriteFile(copyPath+".wal", data, 0600); err != nil {
		t.Fatal(err)
	}
	path = copyPath
	if len(db.arena.pages) != 2 {
		t.Fatal("expected page split")
	}
	reopen()
	defer db.Close()
	if db.wal.smallBatch || db.Count() != 257 || db.disk.prefix != nil {
		t.Fatal("tail not counted")
	}
	for i := range 257 {
		v, data, ok := db.Get(fmt.Sprint(i))
		axis, value := i%256, 1000+i
		switch i {
		case 77:
			value = 2077
		case 78, 79:
			axis = i ^ 1 // swapped vectors, unchanged metadata
		}
		if !ok || v[axis] != 1 || string(data) != fmt.Sprint(value) {
			t.Fatalf("bad row %d", i)
		}
	}
}

func TestTinyWALClose(t *testing.T) {
	wal, err := OpenWal(filepath.Join(t.TempDir(), "wal"))
	if err != nil {
		t.Fatal(err)
	}
	wal.smallBatch = true
	wal.full.Store(true)
	if err := wal.FlushAsync(); !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 128 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := wal.FlushAsync(); !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, ErrClosed) {
				t.Errorf("wrong flush result: %v", err)
			}
		}()
	}
	close(start)
	if err := wal.Close(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
}

func TestTinyReplacementWithActiveReader(t *testing.T) {
	cm, err := NewCollectionManager(2, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cm.Close()
	if err = cm.Insert("a", "one", []float32{1, 0}, nil); err != nil {
		t.Fatal(err)
	}
	// Model an already open, pinned lazy handle (no idle timestamp).
	cm.lazy = &lazyState{}
	_, release, err := cm.Acquire("a")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan []error, 1)
	go func() { done <- cm.BatchInsert("a", []BatchItem{{ID: "one", Vector: []float32{0, 1}}}) }()
	select {
	case errs := <-done:
		release()
		if len(errs) != 0 {
			t.Fatal(errs)
		}
	case <-time.After(5 * time.Second):
		release()
		t.Fatal("replacement waited for unrelated reader")
	}
	if got := cm.GetMeta("a").RecordCount; got != 1 {
		t.Fatalf("replacement count %d", got)
	}
	if err = cm.Insert("a", "two", []float32{1, 0}, nil); err != nil {
		t.Fatal(err)
	}
	if got := cm.GetMeta("a").RecordCount; got != 2 {
		t.Fatalf("insert count %d", got)
	}
}

func TestTinyMetadataReset(t *testing.T) {
	ds, err := NewDiskStore(filepath.Join(t.TempDir(), "meta.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer ds.Close()
	ds.prefix = []byte("old")
	if err := ds.Truncate(); err != nil {
		t.Fatal(err)
	}
	loc, err := ds.Write([]byte("new"))
	if err != nil {
		t.Fatal(err)
	}
	if data, err := ds.Read(loc); err != nil || string(data) != "new" {
		t.Fatalf("read after truncate: %q, %v", data, err)
	}
}

func TestTinyMetadataLimit(t *testing.T) {
	for _, size := range []int{32 << 10, 32<<10 + 1} {
		dir := t.TempDir()
		path, snapshot := filepath.Join(dir, "meta.bin"), filepath.Join(dir, "hnsw.snapshot")
		db, err := NewLevara(2, path, DefaultHNSWConfig())
		if err != nil {
			t.Fatal(err)
		}
		vec := []float32{1, 0}
		// JSON string quotes occupy two bytes.
		payload := strings.Repeat("x", size-2)
		if err := db.Insert("a", vec, payload); err != nil {
			t.Fatal(err)
		}
		waitSnapshotIndexReady(t, db, 10*time.Second)
		wal, err := os.ReadFile(path + ".wal")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writeV3HNSWSnapshot(db, snapshot, wal); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, err = openV3SnapshotLevara(2, path, snapshot, true)
		if err != nil {
			t.Fatal(err)
		}
		if (db.disk.prefix != nil) != (size == 32<<10) {
			t.Fatalf("cached %d bytes for %d", len(db.disk.prefix), size)
		}
		loc := db.metaLocs[db.index["a"]]
		if _, data, ok := db.Get("a"); !ok || string(data) != fmt.Sprintf("%q", payload) {
			t.Fatal("wrong replayed metadata")
		}
		if err := db.Insert("a", vec, "new"); err != nil {
			t.Fatal(err)
		}
		if _, data, ok := db.Get("a"); !ok || string(data) != `"new"` {
			t.Fatal("stale metadata after replacement")
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := db.disk.Read(loc); err == nil {
			t.Fatal("cached read after close")
		}
	}
}
