package bm25

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// A stable handle survives eviction. Registry callers may keep *Index
// between lookups, so replacing a pointer could split writers across copies.
type lazyState struct {
	path           string
	used           atomic.Int64
	dirty, retired bool // protected by changeMu
}

// RegisterLazy catalogs names only. First access strictly replays the journal.
func (s *SnapshotStore) RegisterLazy(r *IndexRegistry) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.indexes) != 0 || r.store != nil {
		return fmt.Errorf("lazy BM25 registration requires an empty registry")
	}
	r.store = s
	for _, entry := range entries {
		encoded, ok := strings.CutSuffix(entry.Name(), snapshotExt)
		if !ok {
			continue
		}
		name, ok := decodeCollectionName(encoded)
		if !ok || name == "" || encodeCollectionName(name) != encoded {
			continue
		}
		idx := NewIndex()
		idx.lazy = &lazyState{path: s.pathFor(name)}
		idx.docs, idx.inverted, idx.docLen = nil, nil, nil
		s.Attach(name, idx)
		r.indexes[name] = idx
	}
	return nil
}

// Has reports catalog membership without loading any postings.
func (r *IndexRegistry) Has(name string) bool { return r.Get(name) != nil }

// Loaded reports residency without touching the idle timer.
func (r *IndexRegistry) Loaded(name string) bool {
	idx := r.Get(name)
	if idx == nil {
		return false
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.docs != nil
}

// Ready returns a load failure explicitly for callers with an error channel.
func (idx *Index) Ready() error {
	idx.changeMu.Lock()
	defer idx.changeMu.Unlock()
	return idx.readyLocked()
}

func (idx *Index) readyLocked() error {
	state := idx.lazy
	if state == nil {
		return nil
	}
	if state.retired {
		return fmt.Errorf("BM25 index retired")
	}
	state.used.Store(time.Now().UnixNano())
	if idx.docs != nil {
		return nil
	}
	if err := idx.replay(state.path); err != nil {
		log.Printf("[bm25] deferred load %q: %v", state.path, err)
		return err
	}
	return nil
}

func (idx *Index) replay(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected regular BM25 snapshot")
	}
	n, err := countSnapshotDocs(path)
	if err != nil {
		return err
	}
	if n >= bm25SnapshotMaxDocs {
		return fmt.Errorf("BM25 snapshot reaches %d-operation limit", bm25SnapshotMaxDocs)
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	loaded, err := LoadSnapshotStrict(context.Background(), file, info.Size(), bm25SnapshotMaxDocs)
	if err != nil {
		return err
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.docs, idx.inverted, idx.docLen = loaded.docs, loaded.inverted, loaded.docLen
	idx.russianForms, idx.totalTokens, idx.avgDL = loaded.russianForms, loaded.totalTokens, loaded.avgDL
	return nil
}

// readLock pins postings for the duration of a read. Never take changeMu
// with mu held: an in-flight writer needs the opposite order.
func (idx *Index) readLock() bool {
	idx.mu.RLock()
	if idx.lazy == nil {
		return true
	}
	if idx.docs != nil {
		idx.lazy.used.Store(time.Now().UnixNano())
		return true
	}
	idx.mu.RUnlock()
	idx.changeMu.Lock()
	defer idx.changeMu.Unlock()
	if idx.readyLocked() != nil {
		return false
	}
	idx.mu.RLock()
	return true
}

func (idx *Index) retire() {
	if idx == nil || idx.lazy == nil {
		return
	}
	idx.changeMu.Lock()
	defer idx.changeMu.Unlock()
	idx.lazy.retired = true
	idx.mu.Lock()
	idx.unloadLocked()
	idx.mu.Unlock()
}

func (idx *Index) unloadLocked() {
	idx.docs, idx.inverted, idx.docLen, idx.russianForms = nil, nil, nil, nil
	idx.totalTokens, idx.avgDL = 0, 0
}

// flushLazyLocked joins append and snapshot publication under one lock.
// A failed fsync leaves the full index resident and eligible for retry.
func (idx *Index) flushLazyLocked() error {
	if idx.lazy.retired || !idx.lazy.dirty {
		return nil
	}
	if len(idx.docs) >= bm25SnapshotMaxDocs {
		return fmt.Errorf("BM25 snapshot at document limit")
	}
	if err := saveSnapshotLocked(idx.lazy.path, idx, writeSnapshotDocuments); err != nil {
		return err
	}
	idx.lazy.dirty = false
	return nil
}

// EvictIdle flushes and releases postings last accessed before the cutoff.
// One failed flush must not prevent other collections from being evicted.
func (r *IndexRegistry) EvictIdle(before time.Time) (int, error) {
	n := 0
	var flushErr error
	for name, idx := range r.Snapshot() {
		if idx == nil || idx.lazy == nil {
			continue
		}
		idx.changeMu.Lock()
		if idx.docs != nil && idx.lazy.used.Load() < before.UnixNano() {
			if err := idx.flushLazyLocked(); err != nil {
				flushErr = errors.Join(flushErr, fmt.Errorf("flush %s: %w", name, err))
			} else {
				idx.mu.Lock()
				// A reader may have touched the index during a flush.
				if idx.lazy.used.Load() < before.UnixNano() {
					idx.unloadLocked()
					n++
				}
				idx.mu.Unlock()
			}
		}
		idx.changeMu.Unlock()
	}
	return n, flushErr
}
