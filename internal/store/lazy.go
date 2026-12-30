package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// In lazy mode the collection map contains a nil value for each closed store.
// All registry changes use cm.mu. A raw Get pins its handle by removing lastUse.
type lazyState struct {
	lastUse      map[string]*atomic.Int64
	beforeSearch atomic.Pointer[func(string)]
	closed       bool
	idleErr      error // first mandatory failure from a handle already evicted
	storage      sync.Mutex
	writeSlots   projectSlots
}

// Count active and queued projects, not callers or open collections.
// Use separate thresholds so gaps between successive writes don't toggle
// the third slot every time demand crosses eight.
type projectSlots struct {
	mu       sync.Mutex
	demand   int
	expanded bool
	free     chan struct{}
	syncs    chan struct{}

	turns       uint64
	idleAt      uint64
	handoff     chan struct{}
	regularNext bool
}

func (s *projectSlots) acquire(last uint64) {
	s.mu.Lock()
	// Only count turns missed in the current busy period. A late writer
	// can arrive behind a draining burst before any project requeues.
	if s.demand == 0 {
		s.idleAt = s.turns
	}
	s.demand++
	if !s.expanded && s.demand >= 12 {
		s.expanded = true
		s.free <- struct{}{}
	}
	// With a long queue, a hot writer can miss several releases just
	// sending its next request. Require half a rotation (at least three
	// turns) and always serve the regular queue between handoffs.
	wait := s.free
	if s.demand > cap(s.free) && s.turns-max(last, s.idleAt) >= uint64(max(cap(s.free), s.demand/2)) &&
		s.handoff == nil && !s.regularNext {
		s.handoff = make(chan struct{})
		wait = s.handoff
	}
	s.mu.Unlock()
	// Never queue under mu. Sends under mu fit because the channel holds
	// all three permits, including the extra one only when expanded.
	<-wait
}

func (s *projectSlots) release() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns++
	s.demand--
	if s.expanded && s.demand <= 8 {
		s.expanded = false
	} else if s.handoff != nil {
		close(s.handoff)
		s.handoff = nil
		s.regularNext = true
	} else {
		s.free <- struct{}{}
		s.regularNext = false
	}
	return s.turns
}

// Limit projects competing on this storage root before metadata I/O.
// Writers of one WAL share a slot so group commit can still coalesce them.
type projectWrites struct {
	slots   *projectSlots
	mu      sync.Mutex
	drained sync.Cond
	active  int
	joined  int
	last    uint64     // completed project turns at our last release
	countMu sync.Mutex // cached RecordCount while the registry is read-locked
}

func (w *projectWrites) enter() {
	w.mu.Lock()
	// A continuously busy project must rejoin the queue after one
	// batch worth of admissions, even if its writers always overlap.
	for w.joined == maxPending {
		w.drained.Wait()
	}
	if w.active == 0 {
		w.slots.acquire(w.last)
	}
	w.active++
	w.joined++
	w.mu.Unlock()
}

func (w *projectWrites) leave() {
	w.mu.Lock()
	w.active--
	if w.active == 0 {
		w.last = w.slots.release()
		w.joined = 0
		w.drained.Broadcast()
	}
	w.mu.Unlock()
}

func (cm *CollectionManager) Lazy() bool { return cm.lazy != nil }

func (cm *CollectionManager) Loaded(name string) bool {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return cm.collections[name] != nil
}

func (cm *CollectionManager) SetBeforeSearchHook(hook func(string)) {
	if cm.lazy != nil {
		if hook == nil {
			cm.lazy.beforeSearch.Store(nil)
		} else {
			cm.lazy.beforeSearch.Store(&hook)
		}
	}
}

func (cm *CollectionManager) beforeSearch(name string) {
	if cm.lazy != nil {
		if hook := cm.lazy.beforeSearch.Load(); hook != nil {
			(*hook)(name)
		}
	}
}

func (cm *CollectionManager) trackLocked(name string) {
	if cm.lazy != nil {
		db := cm.collections[name]
		// A single SQLite writer cannot fill a group commit window. Use
		// adaptive batching and per-collection count locks at any size.
		if cm.serializedMemoryWrites && (name == "_memories" || strings.HasPrefix(name, "_memories_")) {
			db.wal.smallBatch = true
		}
		if db.wal.smallBatch {
			slots := &cm.lazy.writeSlots
			if slots.free == nil {
				slots.free = make(chan struct{}, 3)
				slots.syncs = make(chan struct{}, 2)
				slots.free <- struct{}{}
				slots.free <- struct{}{}
			}
			db.wal.syncs = slots.syncs
			db.writes = &projectWrites{slots: slots}
			db.writes.drained.L = &db.writes.mu
		}
		touched := new(atomic.Int64)
		touched.Store(time.Now().UnixNano())
		cm.lazy.lastUse[name] = touched
	}
}

// Serialize changes to on-disk identity, always before cm.mu. Cold replay
// and publication can then release cm.mu without racing drop, rename or
// shutdown. Reads and writes on open collections only need cm.mu.
func (cm *CollectionManager) lockStorage() {
	if cm.lazy != nil {
		cm.lazy.storage.Lock()
	}
	cm.mu.Lock()
}
func (cm *CollectionManager) unlockStorage() {
	cm.mu.Unlock()
	if cm.lazy != nil {
		cm.lazy.storage.Unlock()
	}
}

// ponytail: serialize cold opens to bound peak memory during WAL replay.
func (cm *CollectionManager) openLocked(name string) (*Levara, error) {
	db, known := cm.collections[name]
	if !known {
		return nil, classifyError(ErrCollectionNotFound, "collection %q not found", name)
	}
	if cm.lazy == nil || (db != nil && !db.wal.full.Load()) {
		return db, nil
	}
	if db != nil {
		// A failed group flush may already be visible in RAM. Drain users and
		// recover complete frames instead of resetting a sticky buffered writer.
		if cm.lazy.lastUse[name] == nil {
			return nil, syscall.ENOSPC
		}
		cm.collections[name] = nil
		delete(cm.lazy.lastUse, name)
		if err := db.Close(); err != nil && !errors.Is(err, syscall.ENOSPC) {
			return nil, err
		}
	}
	if cm.lazy.closed {
		return nil, os.ErrClosed
	}
	dir, err := safeCollectionDir(cm.basePath, name)
	if err != nil {
		return nil, err
	}
	// NewLevara would create a missing WAL and truncate metadata on replay.
	for _, file := range []string{"meta.bin.wal", collectionMetaFile} {
		info, err := os.Lstat(filepath.Join(dir, file))
		if err != nil {
			return nil, fmt.Errorf("open collection %q: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("invalid %s in collection %q", file, name)
		}
	}
	meta := cm.metas[name]
	dim := meta.EmbeddingDim
	cm.mu.Unlock()
	db, err = cm.openCollection(dim, filepath.Join(dir, "meta.bin"))
	cm.mu.Lock()
	if err != nil {
		return nil, fmt.Errorf("open collection %q: %w", name, err)
	}
	cm.collections[name] = db
	meta.RecordCount = db.Count()
	cm.trackLocked(name)
	return db, nil
}

// Acquire holds a collection stable until release. Do not call another
// manager method before releasing the handle.
func (cm *CollectionManager) Acquire(name string) (*Levara, func(), error) {
	for {
		cm.mu.RLock()
		db, known := cm.collections[name]
		if db != nil && (cm.lazy == nil || !db.wal.full.Load()) {
			if cm.lazy != nil {
				if touched := cm.lazy.lastUse[name]; touched != nil {
					return db, func() { touched.Store(time.Now().UnixNano()); cm.mu.RUnlock() }, nil
				}
			}
			return db, cm.mu.RUnlock, nil
		}
		cm.mu.RUnlock()
		if !known {
			return nil, nil, classifyError(ErrCollectionNotFound, "collection %q not found", name)
		}
		cm.lockStorage()
		_, err := cm.openLocked(name)
		cm.unlockStorage()
		if err != nil {
			return nil, nil, err
		}
	}
}

// PrepareInsert waits for cold storage work before the caller reserves the
// SQL writer. Leave creation and the actual write to the fenced insert.
// This is a hint only: eviction and rename are still allowed on return.
func (cm *CollectionManager) PrepareInsert(name string) error {
	if cm.lazy == nil || cm.Loaded(name) {
		return nil
	}
	cm.lockStorage()
	defer cm.unlockStorage()
	if _, known := cm.collections[name]; !known {
		return nil
	}
	_, err := cm.openLocked(name)
	return err
}

// CompactEmpty preserves the empty-only contract for existing callers.
func (cm *CollectionManager) CompactEmpty(name string) error {
	return cm.compactStale(name, true)
}

// CompactionDue keeps ordinary updates off the maintenance queue. It is
// only a hint. Recheck the live count and WAL under the publication lock.
func (cm *CollectionManager) CompactionDue(name string) bool {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	db := cm.collections[name]
	if cm.lazy == nil || db == nil || cm.lazy.lastUse[name] == nil {
		return false
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.compactionDueLocked()
}

func (db *Levara) compactionDueLocked() bool {
	live := len(db.index)
	return db.arena.Size()-live >= max(512, live) && !db.wal.full.Load()
}

// CompactStale amortizes a full rebuild over at least as many retired slots
// as live vectors. Called by Personal workers outside the SQLite writer slot.
func (cm *CollectionManager) CompactStale(name string) error {
	return cm.compactStale(name, false)
}

func (cm *CollectionManager) compactStale(name string, emptyOnly bool) error {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	db := cm.collections[name]
	if cm.lazy == nil || db == nil || cm.lazy.lastUse[name] == nil {
		return nil
	}
	return cm.compactGraph(name, db, emptyOnly)
}

// CloseWithSnapshots runs after the last client and the background workers
// stop. Keep the storage lock until every handle and publication has finished.
func (cm *CollectionManager) CloseWithSnapshots() error {
	return errors.Join(cm.CloseWithSnapshotWarnings())
}

var errSnapshotPublish = errors.New("HNSW snapshot publication failed")

// CloseWithSnapshotWarnings separates mandatory storage failures from failures
// to refresh a rebuildable graph after successful WAL validation.
func (cm *CollectionManager) CloseWithSnapshotWarnings() (failures, warnings error) {
	if cm.lazy == nil {
		return cm.Close(), nil
	}
	cm.lockStorage()
	defer cm.unlockStorage()
	cm.lazy.closed = true
	// Share one grace period across the project. A just-acknowledged
	// batch can still be draining when the last client disconnects.
	drainUntil := time.Now().Add(200 * time.Millisecond)
	var closing sync.WaitGroup
	slots := make(chan struct{}, 2) // Bound simultaneous WAL scans and syncs.
	var mu sync.Mutex
	failures, cm.lazy.idleErr = cm.lazy.idleErr, nil
	record := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if errors.Is(err, errSnapshotPublish) {
			warnings = errors.Join(warnings, err)
		} else {
			failures = errors.Join(failures, err)
		}
	}
	for name, db := range cm.collections {
		if db == nil {
			continue
		}
		// A raw Get pins its handle. Never snapshot a graph with a raw
		// user or an unfinished insert. WAL recovery covers both cases.
		refresh := cm.hnswSnapshots && cm.lazy.lastUse[name] != nil && !db.wal.full.Load()
		cm.collections[name] = nil
		slots <- struct{}{}
		closing.Go(func() {
			defer func() { <-slots }()
			if err := db.Close(); err != nil {
				record(fmt.Errorf("close collection %q: %w", name, err))
			} else if refresh && db.snapshotDrained(drainUntil) {
				if err := refreshIdleSnapshot(db); err != nil {
					record(fmt.Errorf("refresh HNSW snapshot %q: %w", name, err))
				}
			}
		})
	}
	clear(cm.lazy.lastUse)
	closing.Wait()
	return failures, warnings
}

// Only called after Close with exclusive ownership and no new writers.
// The indexer finishes its current queue on shutdown. On timeout keep
// the previous snapshot and replay the uncovered WAL on next open.
func (db *Levara) snapshotDrained(deadline time.Time) bool {
	db.pendingMu.Lock()
	if len(db.pendingVecs) == 0 {
		db.pendingMu.Unlock()
		return true
	}
	left := time.Until(deadline)
	if left <= 0 {
		db.pendingMu.Unlock()
		return false
	}
	done := make(chan struct{})
	db.indexDrain = done
	db.pendingMu.Unlock()
	select {
	case <-done:
		return true
	case <-time.After(left):
		return false
	}
}

// EvictIdle closes inactive handles without dropping their WAL or registry
// metadata. Index workers finish outstanding inserts before a subsequent sweep.
func (cm *CollectionManager) EvictIdle(before time.Time) (int, error) {
	if cm.lazy == nil {
		return 0, nil
	}
	cm.lockStorage()
	defer cm.unlockStorage()
	n := 0
	var failures error
	record := func(err error) {
		if cm.lazy.idleErr == nil && !errors.Is(err, errSnapshotPublish) {
			cm.lazy.idleErr = err
		}
		failures = errors.Join(failures, err)
	}
	// Storage lock protects map membership. Check the atomic timestamp
	// again for each candidate as other projects may have been used.
	for name, touched := range cm.lazy.lastUse {
		if touched.Load() >= before.UnixNano() {
			continue
		}
		db := cm.collections[name]
		db.pendingMu.RLock()
		pending := len(db.pendingVecs)
		db.pendingMu.RUnlock()
		if pending > 0 && !db.wal.full.Load() {
			continue
		}
		cm.metas[name].RecordCount = db.Count()
		err := db.Close()
		cm.collections[name] = nil
		delete(cm.lazy.lastUse, name)
		if err != nil {
			record(fmt.Errorf("close idle collection %q: %w", name, err))
			continue
		}
		n++
		if cm.hnswSnapshots && !db.wal.full.Load() {
			cm.mu.Unlock()
			err := refreshIdleSnapshot(db)
			cm.mu.Lock()
			if err != nil {
				record(fmt.Errorf("refresh HNSW snapshot %q: %w", name, err))
			}
		}
	}
	return n, failures
}

// The closed graph is immutable. The storage lock excludes destructive
// operations on this name while other collections remain accessible.
func refreshIdleSnapshot(db *Levara) error {
	path := filepath.Join(filepath.Dir(db.wal.Path()), hnswSnapshotFilename)
	return publishWALSnapshot(db, path, true)
}

func publishWALSnapshot(db *Levara, snapshotPath string, idle bool) error {
	prefix := db.wal.snapshotPrefix
	if idle && prefix < 0 {
		return nil
	}
	path := db.wal.Path()
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular WAL")
	}
	size := info.Size()
	// Amortize ordinary appends. Compaction replaces the WAL and invalidates
	// the old offsets even when the entire live set fits below 64 KiB.
	uncoveredCheckpoint := prefix == 0 && db.walCheckpointBaseline > 0
	if idle && !uncoveredCheckpoint && size-prefix < max(64<<10, size/8) {
		return nil
	}
	wal, err := os.Open(path)
	if err != nil {
		return err
	}
	defer wal.Close()
	current, err := wal.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) {
		return errors.New("WAL changed during snapshot")
	}
	digest, err := snapshotWALDigest(wal, size, db.dim)
	if err != nil {
		return err
	}
	// Only the derived file is optional. A failed WAL read or validation
	// above must still reach the owner of the closing project.
	if _, err := publishV3SnapshotWithDigest(db, snapshotPath, size, digest); err != nil {
		return fmt.Errorf("%w: %w", errSnapshotPublish, err)
	}
	db.wal.snapshotPrefix = size
	return nil
}

// HasRecordChecked distinguishes a missing row from a failed cold open.
func (cm *CollectionManager) HasRecordChecked(collection, id string) (bool, error) {
	db, release, err := cm.Acquire(collection)
	if errors.Is(err, ErrCollectionNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer release()
	db.mu.RLock()
	_, ok := db.index[id]
	db.mu.RUnlock()
	return ok, nil
}
