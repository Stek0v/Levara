// Package store implements Levara's storage engine: HNSW index, WAL, arena, and disk store.
//
// The main entry point is [NewLevara], which returns a [Levara] instance ready for
// concurrent insert, search, and delete operations. Durability is provided by a
// write-ahead log ([WAL]) with group-commit fsync, while hot vectors live in a
// memory-mapped arena ([VectorArena]) and metadata is persisted in an append-only
// file ([DiskStore]). HNSW graph construction happens asynchronously in the background
// so that write latency is not gated on graph linking.
package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/stek0v/levara/internal/archivechunk"
	"github.com/stek0v/levara/internal/metrics"
)

// VectroRecord is a single result returned by [Levara.Search].
// Score is the cosine similarity (higher = more similar).
// Data contains the raw JSON metadata stored at insert time.
type VectroRecord struct {
	ID    string
	Score float32
	Data  json.RawMessage
}

// pendingItem holds data for records accepted but not yet indexed by HNSW.
type pendingItem struct {
	vector []float32
	id     string
	idx    uint32
}

// Levara is the core storage engine combining an in-memory HNSW index with a
// durable WAL and append-only metadata store. It is safe for concurrent use.
//
// Writes are two-phase: data is written durably (arena + disk + WAL) under db.mu,
// then HNSW graph construction happens asynchronously via a background goroutine.
// Searches over records not yet indexed fall back to a brute-force scan of the
// pending queue so no results are missed.
type Levara struct {
	mu       sync.RWMutex
	index    map[string]uint32
	revIndex []string
	archive  archivechunk.Index
	rebuild  []rebuildRecord // non-nil only while copying a live graph, guarded by mu

	// Hot Path Storage
	arena *VectorArena

	// Cold Path Storage
	metaLocs map[uint32]FileLocation

	disk *DiskStore

	dim int

	wal    *WAL
	writes *projectWrites
	// walCheckpointBaseline is the durable WAL size at successful startup or
	// the last successful checkpoint. Background compaction is driven by bytes
	// appended since this baseline, not by irreducible live WAL size.
	walCheckpointBaseline int64

	hnsw    *HNSWIndex
	hnswCfg HNSWConfig

	// Async HNSW indexing: records land here after durable write,
	// background goroutine drains them into hnsw.Add().
	pendingMu   sync.RWMutex
	pendingVecs []pendingItem
	indexDrain  chan struct{} // optional shutdown waiter, protected by pendingMu
	indexSignal chan struct{}
	closeOnce   sync.Once
}

// NewLevara creates a new Levara instance.
//
// dim is the fixed vector dimension; all inserted vectors must match it.
// storagePath is the path to the metadata file (meta.bin); sibling files (.wal) are created
// automatically. An optional [HNSWConfig] may be provided to tune graph parameters;
// [DefaultHNSWConfig] is used when omitted.
//
// On startup, NewLevara replays the WAL to restore all previously inserted records
// and starts a background goroutine for async HNSW indexing.
func NewLevara(dim int, storagePath string, cfg ...HNSWConfig) (*Levara, error) {
	hnswCfg := DefaultHNSWConfig()
	if len(cfg) > 0 {
		hnswCfg = cfg[0]
	}

	ds, err := NewDiskStore(storagePath)
	if err != nil {
		return nil, fmt.Errorf("failed to init disk store at %s: %w", storagePath, err)
	}
	walPath := storagePath + ".wal"
	wal, err := OpenWal(walPath)
	if err != nil {
		ds.Close()
		return nil, err
	}
	failRecovery := func(err error) (*Levara, error) {
		wal.Close()
		ds.Close()
		return nil, fmt.Errorf("native WAL recovery: %w", err)
	}
	if err := wal.prepareRecovery(dim); err != nil {
		return failRecovery(err)
	}
	localArena := NewVectorArena(dim)

	db := &Levara{
		index:       make(map[string]uint32),
		revIndex:    make([]string, 0, 10000),
		arena:       localArena,
		metaLocs:    make(map[uint32]FileLocation),
		disk:        ds,
		dim:         dim,
		wal:         wal,
		hnsw:        NewHNSWIndex(localArena, hnswCfg),
		hnswCfg:     hnswCfg,
		indexSignal: make(chan struct{}, 1),
	}

	// Truncate meta.bin before WAL recovery: WAL contains full metadata,
	// so we rebuild the disk store from scratch to guarantee valid offsets.
	if err := ds.Truncate(); err != nil {
		return failRecovery(fmt.Errorf("failed to truncate disk store for recovery: %w", err))
	}

	fmt.Println("Replaying WAL to restore data....")
	insertCount := 0
	deleteCount := 0

	// Single-pass sequential replay: WAL order is authoritative. Applying each
	// entry in order correctly handles Insert→Delete→Insert of the same ID
	// (the final Insert wins). The previous 2-pass scheme with a deletedIDs
	// prepass dropped any Insert whose ID was ever deleted, silently losing
	// re-inserted records after recovery.
	//
	// Arena slots of deleted records remain allocated — this matches runtime
	// Delete semantics (Delete only tombstones in HNSW). Checkpoint() is the
	// only path that reclaims them.
	metadata := ds.replayWriter()
	var replayErr error
	err = wal.RecoverEx(func(op byte, id string, vector []float32, meta []byte, loc FileLocation) {
		if replayErr != nil {
			return
		}
		switch op {
		case OpInsert:
			// Dim guard before disk write so a corrupt/migrated WAL entry
			// doesn't leak metadata bytes on disk before the arena rejects it.
			if len(vector) != db.dim {
				replayErr = fmt.Errorf("record %s vector dim %d != expected %d", id, len(vector), db.dim)
				return
			}
			newLoc, writeErr := ds.appendMetadata(metadata, meta)
			if writeErr != nil {
				replayErr = fmt.Errorf("record %s metadata write: %w", id, writeErr)
				return
			}
			if err := db.insertInMemory(id, vector, newLoc, meta); err != nil {
				// Keep insertCount honest — partially-failed inserts leave the
				// id unindexed, and continuing silently would make a later
				// Delete for the same id appear to be a no-op (see T16 review C1).
				replayErr = fmt.Errorf("record %s insert: %w", id, err)
				return
			}
			insertCount++
		case OpDelete:
			if _, ok := db.index[id]; ok {
				db.applyReplacementLocked(id, nil)
				deleteCount++
			}
		}
	})
	if err == nil {
		err = replayErr
	}
	if err == nil {
		err = metadata.Flush()
	}
	if err != nil {
		metrics.WALRecoveriesTotal.WithLabelValues("fail").Inc()
		return failRecovery(err)
	}
	metrics.WALRecoveriesTotal.WithLabelValues("ok").Inc()
	fmt.Printf("Recovered %d records (%d deleted) from WAL\n", insertCount, deleteCount)
	walInfo, err := os.Stat(wal.Path())
	if err != nil {
		return failRecovery(fmt.Errorf("checkpoint baseline: %w", err))
	}
	db.walCheckpointBaseline = walInfo.Size()

	// Start background HNSW indexer.
	go db.indexerLoop()

	return db, nil
}

// indexerLoop drains pendingVecs into hnsw.Add in the background, one item
// at a time: publish into HNSW FIRST, unlink from pending SECOND.
//
// The earlier nil-everything-then-Add drain left a window where a record
// was in neither list — a Search landing there returned empty results for
// a record whose Insert had already returned (the TestCollectionIsolation
// CI flake). With publish-then-unlink a record is always visible in at
// least one of the two; Search snapshots both under a common lock hold and
// dedups by ID, so it is never seen zero or twice.
//
// Locking: reading db.hnsw without a lock is a data race with Clear() which
// atomically-but-not-really swaps db.hnsw and db.arena (see fsm.Restore caller).
// We snapshot the current hnsw pointer under db.mu.RLock() per item, then
// release the lock before calling hnsw.Add. If Clear runs concurrently and
// swaps the pointer, the old hnsw captured here will absorb the item — it
// becomes orphaned but not corrupted (old arena + old hnsw stay alive via
// our local reference). Consistency is preserved because each hnsw owns
// its own arena reference.
func (db *Levara) indexerLoop() {
	for range db.indexSignal {
		for {
			db.mu.RLock()
			db.pendingMu.Lock()
			if len(db.pendingVecs) == 0 {
				if db.indexDrain != nil {
					close(db.indexDrain)
					db.indexDrain = nil
				}
				db.pendingMu.Unlock()
				db.mu.RUnlock()
				break
			}
			p := db.pendingVecs[0]
			db.pendingMu.Unlock()

			hnsw := db.hnsw
			db.mu.RUnlock()

			hnsw.Add(p.vector, p.id, p.idx)

			// A replacement can reuse both ID and offset in a new arena.
			db.mu.RLock()
			if db.hnsw == hnsw {
				db.pendingMu.Lock()
				db.pendingVecs = removePendingItem(db.pendingVecs, p)
				db.pendingMu.Unlock()
			}
			db.mu.RUnlock()
		}
	}
}

// removePendingItem drops the first item matching p by (id, idx) — identity,
// not just id, so a re-inserted record's fresher pending entry survives.
func removePendingItem(items []pendingItem, p pendingItem) []pendingItem {
	for i := range items {
		if items[i].id == p.id && items[i].idx == p.idx {
			return append(items[:i], items[i+1:]...)
		}
	}
	return items
}

// signalIndexer wakes up the background HNSW indexer (non-blocking).
func (db *Levara) signalIndexer() {
	select {
	case db.indexSignal <- struct{}{}:
	default:
	}
}

// Small WALs serialize mutations with group sync before taking db.mu.
// Otherwise a writer waiting for fsync can stall every search. Keep the
// existing db.mu -> wal.mu order for appends and file replacement.
func (db *Levara) lockMutation() {
	if db.wal.smallBatch && !db.wal.admission.TryLock() {
		db.wal.waiters.Add(1)
		db.wal.contended.Store(true)
		db.wal.admission.Lock()
		db.wal.waiters.Add(-1)
	}
	db.mu.Lock()
}

func (db *Levara) unlockMutation() {
	db.mu.Unlock()
	if db.wal.smallBatch {
		db.wal.admission.Unlock()
	}
}

// Vector-only replacements can reuse an immutable location, even if a
// concurrent writer changes the ID's current mapping. Bound speculative
// reads to small metadata. Recovery still gets every byte from the WAL.
func (db *Levara) writeMetadata(id string, data []byte) (FileLocation, error) {
	if db.writes != nil && len(data) > 0 && len(data) <= 32<<10 {
		db.mu.RLock()
		idx, live := db.index[id]
		loc := db.metaLocs[idx]
		db.mu.RUnlock()
		if live && int(loc.Length) == len(data) {
			if prev, err := db.disk.Read(loc); err == nil && bytes.Equal(prev, data) {
				return loc, nil
			}
		}
	}
	return db.disk.Write(data)
}

// Insert durably stores a single record (vector + JSON-serializable metadata) and
// enqueues it for async HNSW indexing. It blocks until the WAL fsync completes.
func (db *Levara) Insert(id string, vector []float32, data any) error {
	return db.insertPublished(id, vector, data, nil)
}

func (db *Levara) insertPublished(id string, vector []float32, data any, published func()) error {
	// Marshal metadata outside the lock (pure computation, no dependency on locked state).
	var bytes []byte
	var err error
	switch v := data.(type) {
	case json.RawMessage:
		bytes = v
	case []byte:
		bytes = v
	case string:
		// If the string is already valid JSON, store it directly.
		// This prevents double-encoding (e.g., `"{\"key\":\"val\"}"` → `"\"{ ... }\""`).
		if len(v) > 0 && (v[0] == '{' || v[0] == '[') {
			bytes = []byte(v)
		} else {
			bytes, err = json.Marshal(v)
		}
	default:
		bytes, err = json.Marshal(data)
	}
	if err != nil {
		return fmt.Errorf("failed to marshal metadata: %w", err)
	}

	if len(vector) != db.dim {
		return fmt.Errorf("vector dim %d != expected %d", len(vector), db.dim)
	}
	if err := validateWALRecord(OpInsert, id, vector, bytes, FileLocation{}); err != nil {
		return err
	}

	if db.writes != nil {
		db.writes.enter()
		defer db.writes.leave()
	}
	// Keep any metadata I/O outside db.mu.
	loc, err := db.writeMetadata(id, bytes)
	if err != nil {
		return err
	}

	db.lockMutation()
	if err := db.archive.AdmitLive(id, bytes, nil); err != nil {
		db.unlockMutation()
		return err
	}

	idx, err := db.arena.Add(vector)
	if err != nil {
		db.unlockMutation()
		return err
	}

	if err := db.wal.WriteEntryNoFlush(OpInsert, id, vector, bytes, loc); err != nil {
		db.unlockMutation()
		return fmt.Errorf("wal write: %w", err)
	}

	db.recordRebuild(OpInsert, id, idx, loc)
	db.applyReplacementLocked(id, bytes)
	db.index[id] = idx
	if int(idx) >= len(db.revIndex) {
		newSlice := make([]string, int(idx)+1024)
		copy(newSlice, db.revIndex)
		db.revIndex = newSlice
	}
	db.revIndex[idx] = id
	db.metaLocs[idx] = loc

	// Append to the indexer queue under db.mu so the (idx, arena) pairing is
	// atomic with the arena.Add above. If we released db.mu first, a
	// concurrent Clear() could swap the arena before we appended, leaving a
	// stale idx pointing past the new arena's bounds — which the indexer
	// would later try to dereference and panic on.
	// Copy vector for the indexer: the caller may reuse its slice for a
	// subsequent Insert, and arena.Add is allowed to mutate it (in-place
	// L2-normalization). Sharing the slice would race with hnsw.Add reading it
	// later as the search query.
	vecCopy := make([]float32, len(vector))
	copy(vecCopy, vector)
	db.pendingMu.Lock()
	db.pendingVecs = append(db.pendingVecs, pendingItem{vector: vecCopy, id: id, idx: idx})
	db.pendingMu.Unlock()

	// Release db.mu before fsync — group commit coalesces across goroutines.
	db.unlockMutation()

	// Group commit: fsync outside db.mu lock
	if published != nil {
		published()
	}
	if err := db.wal.FlushAsync(); err != nil {
		return fmt.Errorf("wal flush: %w", err)
	}

	db.signalIndexer()

	return nil
}

// insertInMemory is used during WAL recovery — synchronous HNSW.Add (no async).
func (db *Levara) insertInMemory(id string, vector []float32, loc FileLocation, data []byte) error {
	idx, err := db.arena.Add(vector)
	if err != nil {
		return err
	}

	db.applyReplacementLocked(id, data)
	db.index[id] = idx
	if int(idx) >= len(db.revIndex) {
		db.revIndex = append(db.revIndex, make([]string, int(idx)+1-len(db.revIndex))...)
	}
	db.revIndex[idx] = id
	db.metaLocs[idx] = loc

	db.hnsw.Add(vector, id, idx)

	return nil
}

// BatchError identifies the original item that failed in a batch operation.
type BatchError struct {
	Index int
	ID    string
	Err   error
}

func (e *BatchError) Error() string { return e.Err.Error() }
func (e *BatchError) Unwrap() error { return e.Err }

func batchError(index int, id string, err error) error {
	return &BatchError{Index: index, ID: id, Err: err}
}

// BatchInsert durably stores multiple records in a single group-commit WAL fsync.
// Metadata marshalling is done outside the lock for parallelism. Returned errors
// carry the original item index and ID.
func (db *Levara) BatchInsert(records []BatchItem) []error {
	// Phase 0: marshal metadata outside lock (CPU-bound, no db state needed).
	type prepared struct {
		index int
		rec   BatchItem
		bytes []byte
	}
	prepped := make([]prepared, 0, len(records))
	var errs []error
	for i, rec := range records {
		bytes, err := json.Marshal(rec.Data)
		if err != nil {
			errs = append(errs, batchError(i, rec.ID, fmt.Errorf("%s: marshal: %w", rec.ID, err)))
			continue
		}
		if len(rec.Vector) != db.dim {
			errs = append(errs, batchError(i, rec.ID, classifyError(ErrDimMismatch, "vector dim %d != expected %d", len(rec.Vector), db.dim)))
			continue
		}
		if err := validateWALRecord(OpInsert, rec.ID, rec.Vector, bytes, FileLocation{}); err != nil {
			errs = append(errs, batchError(i, rec.ID, err))
			continue
		}
		prepped = append(prepped, prepared{index: i, rec: rec, bytes: bytes})
	}

	if db.writes != nil {
		db.writes.enter()
		defer db.writes.leave()
	}
	// Phase 0b: write metadata to disk outside db.mu — DiskStore has its own
	// internal mutex. For a batch of 50 items this saves ~250μs of lock time
	// (50 × ~5μs per buffered Write).
	type diskPrep struct {
		index int
		rec   BatchItem
		bytes []byte
		loc   FileLocation
	}
	diskPrepped := make([]diskPrep, 0, len(prepped))
	for _, p := range prepped {
		loc, err := db.writeMetadata(p.rec.ID, p.bytes)
		if err != nil {
			errs = append(errs, batchError(p.index, p.rec.ID, fmt.Errorf("%s: disk: %w", p.rec.ID, err)))
			continue
		}
		diskPrepped = append(diskPrepped, diskPrep{index: p.index, rec: p.rec, bytes: p.bytes, loc: loc})
	}

	// Phase 1: arena + WAL + index maps under db.mu.
	db.lockMutation()
	toIndex := make([]pendingItem, 0, len(diskPrepped))
	committed := make([]diskPrep, 0, len(diskPrepped))
	var batchHeads map[string]struct{}

	for _, d := range diskPrepped {
		if err := db.archive.AdmitLive(d.rec.ID, d.bytes, batchHeads); err != nil {
			errs = append(errs, batchError(d.index, d.rec.ID, err))
			continue
		}
		idx, err := db.arena.Add(d.rec.Vector)
		if err != nil {
			errs = append(errs, batchError(d.index, d.rec.ID, fmt.Errorf("%s: arena: %w", d.rec.ID, err)))
			continue
		}
		if err := db.wal.WriteEntryNoFlush(OpInsert, d.rec.ID, d.rec.Vector, d.bytes, d.loc); err != nil {
			errs = append(errs, batchError(d.index, d.rec.ID, fmt.Errorf("%s: wal: %w", d.rec.ID, err)))
			continue
		}
		db.recordRebuild(OpInsert, d.rec.ID, idx, d.loc)
		db.applyReplacementLocked(d.rec.ID, d.bytes)
		if db.archive.IsAnchor(d.rec.ID) {
			if batchHeads == nil {
				batchHeads = make(map[string]struct{})
			}
			batchHeads[d.rec.ID] = struct{}{}
		}
		db.index[d.rec.ID] = idx
		if int(idx) >= len(db.revIndex) {
			ns := make([]string, int(idx)+1024)
			copy(ns, db.revIndex)
			db.revIndex = ns
		}
		db.revIndex[idx] = d.rec.ID
		db.metaLocs[idx] = d.loc
		// Copy: caller may reuse the input slice; arena.Add may have mutated it
		// in-place. See the matching note in Insert.
		vecCopy := make([]float32, len(d.rec.Vector))
		copy(vecCopy, d.rec.Vector)
		toIndex = append(toIndex, pendingItem{vector: vecCopy, id: d.rec.ID, idx: idx})
		committed = append(committed, d)
	}

	// Enqueue under db.mu so the (idx, arena) pairing is atomic with arena.Add
	// — see the matching note in Insert. A concurrent Clear() must observe
	// either an empty pending queue or the items already drained.
	if len(toIndex) > 0 {
		db.pendingMu.Lock()
		for _, item := range toIndex {
			if live, ok := db.index[item.id]; ok && live == item.idx {
				db.pendingVecs = append(db.pendingVecs, item)
			}
		}
		db.pendingMu.Unlock()
	}
	db.unlockMutation()

	// Group commit: fsync outside db.mu lock
	if err := db.wal.FlushAsync(); err != nil {
		for _, d := range committed {
			errs = append(errs, batchError(d.index, d.rec.ID, fmt.Errorf("wal flush: %w", err)))
		}
	}

	if len(toIndex) > 0 {
		db.signalIndexer()
	}

	return errs
}

// Get returns the vector and raw JSON metadata for the record with the given id.
// The third return value is false when the id is not found.
func (db *Levara) Get(id string) ([]float32, []byte, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	idx, exists := db.index[id]
	if !exists {
		return nil, nil, false
	}

	vec, _ := db.arena.Get(idx)
	metaLoc := db.metaLocs[idx]
	meta, err := db.disk.Read(metaLoc)
	if err != nil {
		return vec, nil, true
	}
	return vec, meta, true
}

// Search returns the topK nearest records to the query vector using HNSW beam search.
// Records not yet indexed (pending async HNSW insert) are covered by a brute-force fallback.
// Results are sorted by descending cosine similarity.
func (db *Levara) Search(query []float32, topK int) []VectroRecord {
	// Defense in depth (findings P2.4): the sharded search path
	// (Cluster.Search -> ShardHandler.Search -> here) reaches dist()/vek32.Dot
	// with no dim check, so a query whose dimension differs from this shard's
	// would panic "slices must be of equal length" and take down the process.
	// Search returns no error, so degrade to an empty result like the other
	// guard clauses rather than crashing.
	if len(query) != db.dim || topK <= 0 {
		return nil
	}

	normQ := normalizeVec(query)

	// Coherent snapshot: HNSW and pending are read under both locks in one
	// hold, so a record handed off between them by the indexer
	// (publish-into-HNSW, then unlink-from-pending) is seen exactly once —
	// never zero (lost visibility) and never twice (duplicate result).
	db.mu.RLock()
	defer db.mu.RUnlock()
	db.pendingMu.RLock()
	records := db.hnsw.Search(normQ, topK)
	var pending []pendingItem
	if n := len(db.pendingVecs); n > 0 {
		pending = make([]pendingItem, n)
		copy(pending, db.pendingVecs)
	}
	db.pendingMu.RUnlock()

	if len(pending) > 0 {
		seen := make(map[string]struct{}, len(records))
		for _, r := range records {
			seen[r.ID] = struct{}{}
		}
		bestPending := make([]VectroRecord, 0, topK)
		for _, p := range pending {
			if _, dup := seen[p.id]; dup {
				continue
			}
			seen[p.id] = struct{}{}
			candidate := VectroRecord{ID: p.id, Score: 1 - dist(normQ, p.vector), Data: json.RawMessage("{}")}
			if len(bestPending) < topK {
				bestPending = append(bestPending, candidate)
				continue
			}
			worst := 0
			for i := 1; i < len(bestPending); i++ {
				if bestPending[i].Score < bestPending[worst].Score {
					worst = i
				}
			}
			if candidate.Score > bestPending[worst].Score {
				bestPending[worst] = candidate
			}
		}
		records = append(records, bestPending...)
		sort.Slice(records, func(i, j int) bool {
			return records[i].Score > records[j].Score
		})
		if len(records) > topK {
			records = records[:topK]
		}
	}

	// Enrich from the same active revision as the graph and pending vectors.
	for i, rec := range records {
		if idx, ok := db.index[rec.ID]; ok {
			if loc, ok := db.metaLocs[idx]; ok {
				if meta, err := db.disk.Read(loc); err == nil {
					records[i].Data = meta
				}
			}
		}
	}

	return records
}

// Delete removes a record by ID (index + HNSW tombstone + WAL).
func (db *Levara) Delete(id string) error {
	return db.deletePublished(id, nil)
}

func (db *Levara) deletePublished(id string, published func()) error {
	if db.writes != nil {
		db.writes.enter()
		defer db.writes.leave()
	}
	db.lockMutation()
	err := db.deleteLocked(id)
	db.unlockMutation()
	if err != nil {
		return err
	}
	if published != nil {
		published()
	}
	if err := db.wal.FlushAsync(); err != nil {
		return fmt.Errorf("wal flush: %w", err)
	}
	return nil
}

func (db *Levara) deleteLocked(id string) error {
	_, ok := db.index[id]
	if !ok {
		return classifyError(ErrRecordNotFound, "record %q not found", id)
	}
	if err := db.wal.WriteEntryNoFlush(OpDelete, id, nil, nil, FileLocation{}); err != nil {
		return fmt.Errorf("wal delete: %w", err)
	}
	db.recordRebuild(OpDelete, id, 0, FileLocation{})
	db.applyReplacementLocked(id, nil)
	return nil
}

// Apply the logical retirements of one WAL frame while db.mu is held.
// No separate WAL operation is needed to retire a split archive's tails.
func (db *Levara) applyReplacementLocked(id string, data []byte) {
	db.archive.Apply(id, data, db.retireLocked)
	db.retireLocked(id)
}

func (db *Levara) retireLocked(id string) {
	idx, ok := db.index[id]
	if !ok {
		return
	}
	delete(db.index, id)
	db.revIndex[idx] = ""
	delete(db.metaLocs, idx)
	if db.hnsw != nil {
		db.hnsw.MarkDeleted(idx)
	} // The v3 prefix installs its graph after replay.
	db.removePendingByID(id)
}

func (db *Levara) removePendingByID(id string) {
	db.pendingMu.Lock()
	defer db.pendingMu.Unlock()
	db.pendingVecs = removePendingItemsByID(db.pendingVecs, id)
}

func removePendingItemsByID(items []pendingItem, id string) []pendingItem {
	if len(items) == 0 {
		return items
	}
	out := items[:0]
	for _, p := range items {
		if p.id != id {
			out = append(out, p)
		}
	}
	return out
}

// BatchDelete removes multiple records by ID.
func (db *Levara) BatchDelete(ids []string) []error {
	if db.writes != nil {
		db.writes.enter()
		defer db.writes.leave()
	}
	db.lockMutation()
	var errs []error
	var deleted []int
	for i, id := range ids {
		if err := db.deleteLocked(id); err != nil {
			errs = append(errs, batchError(i, id, err))
		} else {
			deleted = append(deleted, i)
		}
	}
	db.unlockMutation()
	if len(deleted) > 0 {
		if err := db.wal.FlushAsync(); err != nil {
			// Every buffered deletion has uncertain durability on a failed flush.
			for _, i := range deleted {
				errs = append(errs, batchError(i, ids[i], fmt.Errorf("wal flush: %w", err)))
			}
		}
	}
	return errs
}

// Close flushes WAL and disk store, ensuring all data is persisted.
// AllIDs returns all record IDs in the collection.
func (db *Levara) AllIDs() []string {
	db.mu.RLock()
	defer db.mu.RUnlock()
	ids := make([]string, 0, len(db.index))
	for id := range db.index {
		ids = append(ids, id)
	}
	return ids
}

// Count returns the number of records.
func (db *Levara) Count() int {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return len(db.index)
}

// SnapshotRecord holds one entry for Raft snapshot serialization.
type SnapshotRecord struct {
	ID     string          `json:"id"`
	Vector []float32       `json:"vector"`
	Data   json.RawMessage `json:"data"`
}

// AllRecords retains the legacy no-error signature. Durable snapshot publishers
// must use AllRecordsChecked to distinguish unavailable data from an empty store.
func (db *Levara) AllRecords() []SnapshotRecord {
	records, _ := db.AllRecordsChecked()
	return records
}

// AllRecordsChecked captures the complete inventory or returns a source error.
func (db *Levara) AllRecordsChecked() ([]SnapshotRecord, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.allRecordsLocked()
}

func (db *Levara) allRecordsLocked() ([]SnapshotRecord, error) {
	records := make([]SnapshotRecord, 0, len(db.index))
	for id, idx := range db.index {
		vec, err := db.arena.Get(idx)
		if err != nil || vec == nil {
			return nil, fmt.Errorf("snapshot vector unavailable for %q: %v", id, err)
		}
		metaLoc, exists := db.metaLocs[idx]
		if !exists || metaLoc.Offset < 0 || metaLoc.Length < 0 {
			return nil, fmt.Errorf("snapshot metadata location unavailable for %q", id)
		}
		var meta []byte
		if metaLoc.Length > 0 {
			meta, err = db.disk.Read(metaLoc)
			if err != nil {
				return nil, fmt.Errorf("snapshot metadata read for %q: %w", id, err)
			}
		}
		records = append(records, SnapshotRecord{
			ID: id, Vector: append([]float32(nil), vec...), Data: json.RawMessage(meta),
		})
	}
	return records, nil
}

// RestoreSnapshot replaces the complete durable state. Failed staging leaves the
// previous index and WAL intact; publication happens only after validation/fsync.
func (db *Levara) RestoreSnapshot(records []SnapshotRecord) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.restoreSnapshotLocked(records)
}

func (db *Levara) restoreSnapshotLocked(records []SnapshotRecord) error {
	arena := NewVectorArena(db.dim)
	hnsw := NewHNSWIndex(arena, db.hnswCfg)
	index := make(map[string]uint32, len(records))
	for _, record := range records {
		if len(record.Vector) != db.dim {
			return fmt.Errorf("snapshot vector dim %d != expected %d", len(record.Vector), db.dim)
		}
		if err := validateWALRecord(OpInsert, record.ID, record.Vector, record.Data, FileLocation{}); err != nil {
			return err
		}
		if _, exists := index[record.ID]; exists {
			return fmt.Errorf("duplicate snapshot ID %q", record.ID)
		}
		index[record.ID] = 0
	}
	reverse := make([]string, 0, len(records))
	locations := make(map[uint32]FileLocation, len(records))
	file, err := os.CreateTemp(filepath.Dir(db.wal.Path()), ".restore-*.wal")
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			_ = file.Close()
		}
		_ = os.Remove(file.Name())
	}()
	writer := bufio.NewWriter(file)
	var archive archivechunk.Index
	for _, record := range records {
		vector := append([]float32(nil), record.Vector...)
		offset, err := arena.Add(vector)
		if err != nil {
			return fmt.Errorf("snapshot %s: %w", record.ID, err)
		}
		loc, err := db.disk.Write(record.Data)
		if err != nil {
			return err
		}
		if err := writeWALEntryTo(writer, OpInsert, record.ID, vector, record.Data, loc); err != nil {
			return err
		}
		index[record.ID] = offset
		reverse = append(reverse, record.ID)
		locations[offset] = loc
		archive.Apply(record.ID, record.Data, nil) // Snapshot IDs are unique.
		hnsw.Add(vector, record.ID, offset)
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := db.wal.replaceFile(file); err != nil {
		return err
	}
	published = true
	db.arena, db.hnsw, db.index, db.revIndex, db.metaLocs, db.archive = arena, hnsw, index, reverse, locations, archive
	db.pendingMu.Lock()
	db.pendingVecs = nil
	db.pendingMu.Unlock()
	// A directory-sync error occurs after publication: callers must treat it as
	// uncertain crash durability, not as a rollback to the previous snapshot.
	dir, err := os.Open(filepath.Dir(db.wal.Path()))
	if err != nil {
		return fmt.Errorf("snapshot published; open directory: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("snapshot published; sync directory: %w", err)
	}
	return nil
}

// Clear removes only in-memory data. Use RestoreSnapshot for durable replacement.
func (db *Levara) Clear() {
	db.mu.Lock()
	defer db.mu.Unlock()
	// Delete all existing records
	for id := range db.index {
		delete(db.index, id)
	}
	db.index = make(map[string]uint32)
	db.revIndex = make([]string, 0, 10000)
	db.metaLocs = make(map[uint32]FileLocation)
	db.archive = archivechunk.Index{}
	db.arena = NewVectorArena(db.dim)
	db.hnsw = NewHNSWIndex(db.arena, db.hnswCfg)
	// Drain any pending indexer items — their idx values reference the
	// previous arena and would panic GetNoLock once the indexer drains them
	// against the freshly-allocated empty arena.
	db.pendingMu.Lock()
	db.pendingVecs = nil
	db.pendingMu.Unlock()
}

func (db *Levara) Close() error {
	db.closeOnce.Do(func() {
		close(db.indexSignal)
	})
	if err := db.wal.Close(); err != nil {
		_ = db.disk.Close()
		return fmt.Errorf("wal close: %w", err)
	}
	return db.disk.Close()
}

// Checkpoint compacts the WAL by writing only live records to a fresh file.
// This eliminates deleted entries and reduces recovery time.
// Must be called when no writes are in progress (holds db.mu for full duration).
func (db *Levara) Checkpoint() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.checkpointLocked()
}

// checkpointIfWALGrewBy checkpoints after more than threshold bytes have been
// appended since startup or the last successful checkpoint. The decision and
// compaction share db.mu so concurrent checks cannot compact the same growth.
func (db *Levara) checkpointIfWALGrewBy(threshold int64) (bool, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	info, err := os.Stat(db.wal.Path())
	if err != nil {
		return false, err
	}
	if info.Size() < db.walCheckpointBaseline {
		// The WAL was replaced or truncated outside this checkpoint path.
		db.walCheckpointBaseline = info.Size()
		return false, nil
	}
	if info.Size()-db.walCheckpointBaseline <= threshold {
		return false, nil
	}
	if err := db.checkpointLocked(); err != nil {
		return false, err
	}
	return true, nil
}

// checkpointLocked compacts the WAL while db.mu is held.
func (db *Levara) checkpointLocked() error {

	records, err := db.allRecordsLocked()
	if err != nil {
		return fmt.Errorf("checkpoint source: %w", err)
	}
	walPath := db.wal.Path()
	tmpPath := walPath + ".compact"

	// Create new WAL file
	tmpFile, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("checkpoint: create tmp: %w", err)
	}
	writer := bufio.NewWriter(tmpFile)

	// Write the checked complete inventory; never compact away unreadable data.
	count := 0
	for _, record := range records {
		metaLoc := db.metaLocs[db.index[record.ID]]
		if err := writeWALEntryTo(writer, OpInsert, record.ID, record.Vector, record.Data, metaLoc); err != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return fmt.Errorf("checkpoint: write entry %s: %w", record.ID, err)
		}
		count++
	}
	// Flush and sync
	if err := writer.Flush(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("checkpoint: flush: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("checkpoint: sync: %w", err)
	}
	if err := db.wal.replaceFile(tmpFile); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("checkpoint: replace: %w", err)
	}
	if err := db.syncCheckpointLocked(); err != nil {
		return err
	}
	fmt.Printf("Checkpoint complete: %d live records written to compacted WAL\n", count)
	return nil
}

func (db *Levara) syncCheckpointLocked() error {
	walPath := db.wal.Path()
	dir, err := os.Open(filepath.Dir(walPath))
	if err != nil {
		return fmt.Errorf("checkpoint published; open directory: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("checkpoint published; sync directory: %w", err)
	}
	info, err := os.Stat(walPath)
	if err != nil {
		return fmt.Errorf("checkpoint published; stat WAL: %w", err)
	}
	db.walCheckpointBaseline = info.Size()
	return nil
}

// WALPath returns the collection's WAL file path (maintenance tooling).
func (db *Levara) WALPath() string { return db.wal.Path() }

// DiskPath returns the collection's metadata store file path (maintenance
// tooling): the open file's name.
func (db *Levara) DiskPath() string {
	if db.disk == nil || db.disk.file == nil {
		return ""
	}
	return db.disk.file.Name()
}
