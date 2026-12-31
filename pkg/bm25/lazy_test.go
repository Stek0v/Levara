package bm25

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func testLazyRegistry(t *testing.T, s *SnapshotStore) *IndexRegistry {
	t.Helper()
	r := NewIndexRegistry()
	if err := s.RegisterLazy(r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestLazyCatalogReplayAndFlush(t *testing.T) {
	s := NewSnapshotStore(t.TempDir())
	idx := NewIndex()
	s.Attach("one", idx)
	idx.Add("discard", "discard", "")
	idx.Clear()
	idx.Add("old", "houses", "meta")
	idx.Add("remove", "obsolete", "")
	idx.Remove("remove")
	if err := SaveSnapshot(s.pathFor("two"), NewIndex()); err != nil {
		t.Fatal(err)
	}
	info := func() os.FileInfo {
		fi, err := os.Stat(s.pathFor("one"))
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	before := info()
	r := testLazyRegistry(t, s)
	if !r.Has("one") || r.Has("absent") || r.Len() != 2 || len(r.Names()) != 2 || len(r.Snapshot()) != 2 {
		t.Fatal("missing catalog entries")
	}
	if err := s.SaveAll(r.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if r.Loaded("one") || r.Loaded("two") {
		t.Fatal("catalog scan hydrated postings")
	}
	handle := r.GetOrCreate("one", func(string, *Index) { t.Fatal("cold index mistaken for new") })
	if got := handle.Search("houses", 2); len(got) != 1 || got[0].Metadata != "meta" || handle.Len() != 1 {
		t.Fatalf("journal replay: %+v", got)
	}
	if !r.Loaded("one") || r.Loaded("two") {
		t.Fatal("wrong resident set")
	}
	if err := s.SaveAll(r.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, info()) {
		t.Fatal("clean journal rewritten")
	}
	if n, err := r.EvictIdle(time.Now().Add(time.Hour)); n != 1 || err != nil {
		t.Fatalf("evict: %d %v", n, err)
	}
	if r.Loaded("one") || r.Get("one") != handle {
		t.Fatal("eviction replaced handle or left postings live")
	}
	handle.Add("new", "potatoes", "")
	restored, err := LoadSnapshot(s.pathFor("one"))
	if err != nil || restored.Len() != 2 {
		t.Fatalf("cold write lost journal: %v", err)
	}
	stop := s.StartAutosave(context.Background(), r, time.Hour)
	stop()
	if os.SameFile(before, info()) {
		t.Fatal("stop returned before dirty snapshot publication")
	}
	if n, err := countSnapshotDocs(s.pathFor("one")); err != nil || n != 2 {
		t.Fatalf("compaction: %d %v", n, err)
	}
	if r.Loaded("two") {
		t.Fatal("autosave hydrated cold collection")
	}
}

func TestLazyEvictionFailureAndRetirement(t *testing.T) {
	s := NewSnapshotStore(t.TempDir())
	r := testLazyRegistry(t, s)
	idx := r.GetOrCreate("one", nil)
	idx.Add("a", "houses", "")
	empty := r.GetOrCreate("empty", nil)
	path := s.pathFor("one")
	if err := os.Mkdir(path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(time.Hour)
	if n, err := r.EvictIdle(cutoff); err == nil || n != 1 || !r.Loaded("one") || r.Loaded("empty") {
		t.Fatalf("evict after failed write: %d %v", n, err)
	}
	if err := empty.Ready(); err != nil {
		t.Fatalf("cannot reload empty index: %v", err)
	}
	if err := os.Remove(path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	if n, err := r.EvictIdle(cutoff); err != nil || n != 2 {
		t.Fatalf("retry: %d %v", n, err)
	}
	if docs := idx.Documents(); len(docs) != 1 || docs[0].ID != "a" {
		t.Fatalf("reloaded data: %v", docs)
	}
	idx.Clear()
	stale := r.Snapshot()
	r.Delete("one")
	if err := s.Remove("one"); err != nil {
		t.Fatal(err)
	}
	idx.Add("late", "houses", "")
	if err := s.SaveAll(stale); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) || idx.Ready() == nil {
		t.Fatalf("removed snapshot resurrected: %v", err)
	}
}

func TestLazyBrokenSnapshotPreserved(t *testing.T) {
	s := NewSnapshotStore(t.TempDir())
	path := s.pathFor("broken")
	if err := os.WriteFile(path, []byte("{bad"), 0600); err != nil {
		t.Fatal(err)
	}
	r := testLazyRegistry(t, s)
	idx := r.GetOrCreate("broken", nil)
	if idx.Ready() == nil || r.Loaded("broken") {
		t.Fatal("broken index appeared ready")
	}
	idx.Add("late", "houses", "")
	idx.Clear()
	if err := s.SaveAll(r.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "{bad" {
		t.Fatalf("corruption overwritten: %q, %v", b, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if idx.Ready() == nil {
		t.Fatal("disappeared snapshot silently reset")
	}
	if err := SaveSnapshot(path, NewIndex()); err != nil {
		t.Fatal(err)
	}
	if err := idx.Ready(); err != nil {
		t.Fatal(err)
	}
}

func TestLazyConcurrentReadWriteEvict(t *testing.T) {
	s := NewSnapshotStore(t.TempDir())
	seed := NewIndex()
	seed.Add("seed", "persistent", "")
	if err := SaveSnapshot(s.pathFor("one"), seed); err != nil {
		t.Fatal(err)
	}
	r := testLazyRegistry(t, s)
	idx := r.Get("one")
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(3)
		go func() { defer wg.Done(); idx.Add(fmt.Sprint(i), "concurrent", "") }()
		go func() {
			defer wg.Done()
			if got := idx.Search("persistent", 1); len(got) != 1 {
				t.Errorf("missing seed: %v", got)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := r.EvictIdle(time.Now().Add(time.Hour)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := s.SaveAll(r.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if n := testLazyRegistry(t, s).Get("one").Size(); n != 11 {
		t.Fatalf("lost writes: %d", n)
	}
}

func TestLazyGuardAndIdleCutoff(t *testing.T) {
	old := bm25SnapshotMaxDocs
	bm25SnapshotMaxDocs = 3
	defer func() { bm25SnapshotMaxDocs = old }()
	s := NewSnapshotStore(t.TempDir())
	writeSnapshotFile(t, s.dir, "at-cap", bm25SnapshotMaxDocs)
	r := testLazyRegistry(t, s)
	if err := r.Get("at-cap").Ready(); err == nil || r.Loaded("at-cap") {
		t.Fatal("materialized capped journal")
	}
	idx := r.GetOrCreate("small", nil)
	idx.Add("id", "small", "")
	used := idx.lazy.used.Load()
	if n, err := r.EvictIdle(time.Unix(0, used)); n != 0 || err != nil {
		t.Fatalf("evicted active index: %d %v", n, err)
	}
	if err := s.SaveAll(r.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if n, err := r.EvictIdle(time.Unix(0, used+1)); n != 1 || err != nil {
		t.Fatalf("autosave extended idle deadline: %d %v", n, err)
	}
	if n, err := countSnapshotDocs(s.pathFor("at-cap")); n != bm25SnapshotMaxDocs || err != nil {
		t.Fatalf("capped journal changed: %d %v", n, err)
	}
}
