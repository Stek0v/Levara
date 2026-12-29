package store

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func lazyFixture(t *testing.T, snapshots bool) *CollectionManager {
	t.Helper()
	dir := t.TempDir()
	eager, err := NewCollectionManager(2, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := eager.CreateWithDim(name, 2, "test-encoder", "cosine"); err != nil {
			t.Fatal(err)
		}
		if err := eager.Insert(name, "one", []float32{1, 0}, map[string]string{"text": "alpha"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := eager.Close(); err != nil {
		t.Fatal(err)
	}
	cm, err := NewCollectionManagerWithOptions(2, dir, CollectionManagerOptions{Lazy: true, HNSWSnapshots: snapshots})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cm.Close(); err != nil {
			t.Error(err)
		}
	})
	return cm
}

func TestLazyRegistry(t *testing.T) {
	for _, snapshots := range []bool{false, true} {
		cm := lazyFixture(t, snapshots)
		if !cm.Lazy() || cm.Count() != 2 || !cm.Has("b") || len(cm.List()) != 2 || len(cm.ListWithMeta()) != 2 || cm.Dim("a") != 2 {
			t.Fatal("incomplete cold registry")
		}
		if err := cm.Checkpoint(); err != nil {
			t.Fatal(err)
		}
		if n, err := cm.CheckpointIfWALExceeds(1); err != nil || n != 0 {
			t.Fatalf("checkpoint: %d %v", n, err)
		}
		if cm.Loaded("a") || cm.Loaded("b") {
			t.Fatal("listing or maintenance opened an idle WAL")
		}
		var calls []string
		cm.SetBeforeSearchHook(func(name string) {
			if !cm.mu.TryLock() {
				t.Fatal("hook invoked under lock")
			}
			cm.mu.Unlock()
			calls = append(calls, name)
		})
		if _, err := cm.Search("missing", []float32{1, 0}, 1); !errors.Is(err, ErrCollectionNotFound) {
			t.Fatalf("missing collection: %v", err)
		}
		v := cm.GetMeta("a").EmbeddingVersion
		results, err := cm.SearchWithVersion("a", []float32{1, 0}, 1, v)
		if v == "" || err != nil || len(results) != 1 || !cm.Loaded("a") || cm.Loaded("b") {
			t.Fatalf("versioned search version=%q len=%d: %v", v, len(results), err)
		}
		if len(calls) != 2 || calls[0] != "missing" || calls[1] != "a" {
			t.Fatalf("calls=%v", calls)
		}
		cm.SetBeforeSearchHook(nil)
		if _, err := cm.SearchWithVersion("a", []float32{1, 0}, 1, "other"); !errors.Is(err, ErrEmbeddingContractMismatch) {
			t.Fatalf("wrong version: %v", err)
		}
		if n, err := cm.EvictIdle(time.Now().Add(time.Hour)); err != nil || n != 1 || cm.Loaded("a") || !cm.Has("a") {
			t.Fatalf("eviction: %d %v", n, err)
		}
		if !cm.RecordMetadataMatches("a", "one", string(results[0].Data)) || cm.GetMeta("a").RecordCount != 1 {
			t.Fatal("metadata mismatch after eviction")
		}
		if err := cm.Rename("b", "renamed"); err != nil || cm.Has("b") || !cm.HasRecord("renamed", "one") {
			t.Fatalf("rename: %v", err)
		}
		if _, err := cm.EvictIdle(time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := cm.Drop("renamed"); err != nil || cm.Has("renamed") {
			t.Fatalf("drop: %v", err)
		}
	}
}

func TestLazyColdFailure(t *testing.T) {
	cm := lazyFixture(t, false)
	wal := filepath.Join(cm.basePath, "a", "meta.bin.wal")
	if err := os.Rename(wal, wal+".bak"); err != nil {
		t.Fatal(err)
	}
	if ok, err := cm.HasRecordChecked("a", "one"); ok || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing WAL: %v %v", ok, err)
	}
	if ok, err := cm.HasRecordChecked("missing", "one"); ok || err != nil {
		t.Fatalf("unknown collection: %v %v", ok, err)
	}
	if err := cm.Insert("a", "two", []float32{0, 1}, nil); err == nil {
		t.Fatal("insert replaced WAL")
	}
	if _, err := os.Stat(wal); !os.IsNotExist(err) {
		t.Fatalf("unexpected WAL: %v", err)
	}
	if err := os.Rename(wal+".bak", wal); err != nil {
		t.Fatal(err)
	}
	if errs := cm.BatchInsert("a", []BatchItem{{ID: "two", Vector: []float32{0, 1}, Data: map[string]string{"text": "beta"}}}); len(errs) > 0 {
		t.Fatal(errs)
	}
	if !cm.HasRecord("a", "one") || !cm.HasRecord("a", "two") {
		t.Fatal("failed to retry cold open")
	}
	if err := cm.Delete("b", "one"); err != nil {
		t.Fatal(err)
	}
	if errs := cm.BatchDelete("a", []string{"one", "two"}); len(errs) != 0 {
		t.Fatal(errs)
	}
	if cm.HasRecord("a", "one") || cm.HasRecord("b", "one") {
		t.Fatal("deleted records remain visible")
	}
}

func TestLazyHandleLifetime(t *testing.T) {
	cm := lazyFixture(t, false)
	var wg sync.WaitGroup
	handles := make(chan *Levara, 8)
	for i := 0; i < cap(handles); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, release, err := cm.Acquire("a")
			if err != nil {
				t.Error(err)
				return
			}
			handles <- db
			release()
		}()
	}
	wg.Wait()
	close(handles)
	first := <-handles
	for db := range handles {
		if db != first {
			t.Fatal("concurrent first use opened multiple handles")
		}
	}
	_, release, err := cm.Acquire("a")
	if err != nil {
		t.Fatal(err)
	}
	if cm.mu.TryLock() {
		cm.mu.Unlock()
		t.Fatal("acquired collection vulnerable to eviction")
	}
	release()
	if _, err := cm.Get("b"); err != nil {
		t.Fatal(err)
	}
	if n, err := cm.EvictIdle(time.Now().Add(time.Hour)); n != 1 || err != nil || !cm.Loaded("b") || cm.Loaded("a") {
		t.Fatalf("pinning: %d %v", n, err)
	}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if results, err := cm.Search("a", []float32{1, 0}, 1); err != nil || len(results) != 1 {
					t.Errorf("search: %d %v", len(results), err)
				}
			}
		}()
	}
	for i := 0; i < 10; i++ {
		cm.SetBeforeSearchHook(func(string) {})
		if _, err := cm.EvictIdle(time.Now().Add(time.Hour)); err != nil {
			t.Error(err)
		}
		cm.SetBeforeSearchHook(nil)
	}
	wg.Wait()
	if err := cm.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cm.Acquire("a"); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("reopened after close: %v", err)
	}
}
