package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIdleSnapshotRefresh(t *testing.T) {
	for _, mode := range []string{"normal", "checkpoint", "publication-failure", "disabled", "relative"} {
		t.Run(mode, func(t *testing.T) {
			cm := lazyFixture(t, mode != "disabled")
			path := filepath.Join(cm.basePath, "a", hnswSnapshotFilename)
			add := func(id string, size int) {
				if err := cm.Insert("a", id, []float32{0, 1}, map[string]string{"text": strings.Repeat("x", size)}); err != nil {
					t.Fatal(err)
				}
			}
			evict := func(wantErr bool) {
				db, release, err := cm.Acquire("a")
				if err != nil {
					t.Fatal(err)
				}
				func() { defer release(); waitSnapshotIndexReady(t, db, 3*time.Second) }()
				n, err := cm.EvictIdle(time.Now().Add(time.Hour))
				if n != 1 || (err != nil) != wantErr || cm.Loaded("a") || cm.Loaded("b") {
					t.Fatalf("eviction: n=%d err=%v", n, err)
				}
			}
			stat := func() os.FileInfo {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				return info
			}
			add("small", 1)
			if mode == "disabled" {
				add("big", 80<<10)
				evict(false)
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("unexpected snapshot: %v", err)
				}
				return
			}
			old := stat()
			evict(false)
			if !os.SameFile(old, stat()) {
				t.Fatal("small WAL tail caused rewrite")
			}
			if mode == "relative" {
				add("first", 600<<10)
				evict(false)
				first := stat()
				if os.SameFile(old, first) {
					t.Fatal("initial tail was not covered")
				}
				add("second", 70<<10)
				evict(false)
				if !os.SameFile(first, stat()) {
					t.Fatal("less than 1/8 triggered rewrite")
				}
				add("third", 70<<10)
				evict(false)
				if os.SameFile(first, stat()) {
					t.Fatal("cumulative tail was not covered")
				}
				return
			}
			add("big", 80<<10)
			if err := cm.Delete("a", "one"); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "checkpoint":
				if err := cm.Checkpoint(); err != nil {
					t.Fatal(err)
				}
				evict(false)
				if !os.SameFile(old, stat()) {
					t.Fatal("published pre-checkpoint graph against new WAL")
				}
			case "publication-failure":
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
				evict(true)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".old", path); err != nil {
					t.Fatal(err)
				}
				if !cm.HasRecord("a", "big") {
					t.Fatal("failed publication lost WAL insert")
				}
				evict(false)
			default:
				evict(false)
			}
			if mode != "checkpoint" && os.SameFile(old, stat()) {
				t.Fatal("large tail not refreshed")
			}
			if !cm.HasRecord("a", "big") || cm.HasRecord("a", "one") {
				t.Fatal("lost insert or revived delete")
			}
			current := stat()
			evict(false)
			if !os.SameFile(current, stat()) {
				t.Fatal("clean snapshot rewritten")
			}
			// Require exact coverage and a successful graph load, no rebuild fallback.
			db, err := openV3SnapshotLevara(2, filepath.Join(cm.basePath, "a", "meta.bin"), path, false, cm.hnswCfg)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rows, err := db.AllRecordsChecked()
			if err != nil || len(rows) != 2 {
				t.Fatalf("rows: %d %v", len(rows), err)
			}
			for _, r := range rows {
				if (r.ID != "small" && r.ID != "big") || !float32SlicesEqual(r.Vector, []float32{0, 1}) {
					t.Fatalf("bad row %s", r.ID)
				}
			}
		})
	}
}

func TestIdleSnapshotConcurrentWrites(t *testing.T) {
	cm := lazyFixture(t, true)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := range 12 {
				id := fmt.Sprintf("%d-%d", i, j)
				if err := cm.Insert("a", id, []float32{1, 0}, map[string]string{"text": strings.Repeat("x", 4096)}); err != nil {
					t.Error(err)
					return
				}
				if !cm.HasRecord("a", id) {
					t.Errorf("missing %s", id)
					return
				}
			}
		}()
	}
	close(start)
	for range 24 {
		if _, err := cm.EvictIdle(time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	wg.Wait()
	db, release, err := cm.Acquire("a")
	if err != nil {
		t.Fatal(err)
	}
	func() { defer release(); waitSnapshotIndexReady(t, db, 3*time.Second) }()
	if _, err := cm.EvictIdle(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ids, _, _, err := cm.AllRecords("a")
	if err != nil || len(ids) != 49 {
		t.Fatalf("reopened %d records: %v", len(ids), err)
	}
	for i := range 4 {
		for j := range 12 {
			id := fmt.Sprintf("%d-%d", i, j)
			if !cm.HasRecord("a", id) {
				t.Fatalf("missing %s after reopen", id)
			}
		}
	}
}

func TestIdleSnapshotLargeWAL(t *testing.T) {
	cm := lazyFixture(t, true)
	dir := filepath.Join(cm.basePath, "a")
	path := filepath.Join(dir, hnswSnapshotFilename)
	pad := strings.Repeat("x", 970<<10)
	for i := range 17 {
		id := fmt.Sprintf("escaped-<>&\"-%d", i)
		if err := cm.Insert("a", id, []float32{0, 1}, map[string]string{"pad": pad}); err != nil {
			t.Fatal(err)
		}
	}
	db, release, err := cm.Acquire("a")
	if err != nil {
		t.Fatal(err)
	}
	func() { defer release(); waitSnapshotIndexReady(t, db, 3*time.Second) }()
	if n, err := cm.EvictIdle(time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("eviction: n=%d err=%v", n, err)
	}
	info, err := os.Stat(filepath.Join(dir, "meta.bin.wal"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file v3SnapshotFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if info.Size() <= 16<<20 || file.WALPrefixBytes != info.Size() || len(file.Nodes) != 18 {
		t.Fatalf("prefix %d/%d nodes %d", file.WALPrefixBytes, info.Size(), len(file.Nodes))
	}
	canonical, err := json.Marshal(file)
	if err != nil || !bytes.Equal(data, append(canonical, '\n')) {
		t.Fatalf("non-canonical V3 file: %v", err)
	}
	digest := file.PayloadSHA
	file.PayloadSHA = ""
	payload, err := json.Marshal(file)
	if err != nil || digest != sha256String(payload) {
		t.Fatalf("V3 digest mismatch: %v", err)
	}
}

func TestStreamSnapshotWALBoundaries(t *testing.T) {
	db, err := NewLevara(2, filepath.Join(t.TempDir(), "meta.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, id := range []string{"a", "b"} {
		if err := db.Insert(id, []float32{1, 0}, id); err != nil {
			t.Fatal(err)
		}
	}
	waitSnapshotIndexReady(t, db, time.Second)
	wal, err := os.ReadFile(db.wal.Path())
	if err != nil {
		t.Fatal(err)
	}
	var records []SnapshotRecord
	err = WalkWALStrict(context.Background(), bytes.NewReader(wal), 2, int64(len(wal)), func(_ byte, r SnapshotRecord) error {
		records = append(records, r)
		return nil
	})
	if err != nil || len(records) != 2 || string(records[0].Data) == string(records[1].Data) {
		t.Fatalf("record data aliased after frame reuse: %v", err)
	}
	path := filepath.Join(t.TempDir(), hnswSnapshotFilename)
	if _, err := writeV3HNSWSnapshot(db, path, wal); err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{len(wal) / 2, len(wal) - 1, len(wal) + 1} {
		if _, err := publishV3Snapshot(db, path, bytes.NewReader(wal), int64(size)); err == nil {
			t.Fatalf("accepted declared WAL size %d, actual %d", size, len(wal))
		}
	}
	now, err := os.Stat(path)
	if err != nil || !os.SameFile(old, now) {
		t.Fatalf("replaced existing snapshot: %v", err)
	}
}

// Measure only publication, excluding the existing graph and fixture construction.
func BenchmarkStreamSnapshot(b *testing.B) {
	for _, n := range []int{1024, 65536} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			dir := b.TempDir()
			db, err := NewLevara(32, filepath.Join(dir, "meta.bin"))
			if err != nil {
				b.Fatal(err)
			}
			rng := rand.New(rand.NewPCG(1, 2))
			for start := 0; start < n; start += 256 {
				batch := make([]BatchItem, 256)
				for i := range batch {
					vec := make([]float32, 32)
					for j := range vec {
						vec[j] = rng.Float32() - 0.5
					}
					batch[i] = BatchItem{ID: snapshotRecordID(start + i), Vector: vec}
				}
				if errs := db.BatchInsert(batch); len(errs) != 0 {
					b.Fatal(errs[0])
				}
			}
			deadline := time.Now().Add(2 * time.Minute)
			for {
				db.pendingMu.RLock()
				ready := len(db.pendingVecs) == 0
				db.pendingMu.RUnlock()
				if ready {
					break
				}
				if time.Now().After(deadline) {
					b.Fatal("indexer timeout")
				}
				time.Sleep(time.Millisecond)
			}
			if err := db.Close(); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if err := publishWALSnapshot(db, filepath.Join(dir, hnswSnapshotFilename), false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
