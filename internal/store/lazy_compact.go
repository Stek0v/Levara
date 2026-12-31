package store

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// Both arena slots and metadata are append-only. Retain their addresses,
// not a second copy of the vectors or payloads. Preserve WAL order, including
// intermediate anchor replacements which may retire archive children.
type rebuildRecord struct {
	op   byte
	id   string
	slot uint32
	loc  FileLocation
}

func (db *Levara) recordRebuild(op byte, id string, slot uint32, loc FileLocation) {
	if db.rebuild != nil {
		db.rebuild = append(db.rebuild, rebuildRecord{op, id, slot, loc})
	}
}

// Caller holds cm.mu for reading. Release both locks while copying, then
// validate the handle before using it. DiskStore.Read serializes with Close.
func (cm *CollectionManager) compactGraph(name string, db *Levara, emptyOnly bool) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	n := len(db.index)
	if db.rebuild != nil || (emptyOnly && n != 0) || !db.compactionDueLocked() {
		return nil
	}
	source, graph := db.arena, db.hnsw
	records := make([]rebuildRecord, 0, n)
	for i, id := range db.revIndex {
		if id == "" {
			continue
		}
		old, ok := db.index[id]
		loc, found := db.metaLocs[old]
		if !ok || int(old) != i || !found || loc.Offset < 0 || loc.Length < 0 || loc.Length > 1<<20 {
			return fmt.Errorf("invalid live record at offset %d", i)
		}
		records = append(records, rebuildRecord{OpInsert, id, old, loc})
	}
	if len(records) != n {
		return fmt.Errorf("incomplete WAL inventory: got %d of %d", len(records), n)
	}
	stage := &Levara{
		arena:    NewVectorArena(db.dim),
		index:    make(map[string]uint32, n),
		revIndex: make([]string, 0, n),
		metaLocs: make(map[uint32]FileLocation, n),
	}
	// Bound unused space in the final page while both arenas are resident.
	stage.arena.vectorsPerPage = min(stage.arena.vectorsPerPage, 256)
	stage.hnsw = NewHNSWIndex(stage.arena, db.hnswCfg)
	stage.hnsw.fastReplace = db.hnsw.fastReplace

	// Keep a reference to the original directory for cleanup after rename.
	dir := filepath.Dir(db.wal.Path())
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	file, err := os.CreateTemp(dir, ".compact-*.wal")
	if err != nil {
		return err
	}
	published := false
	defer func() {
		db.rebuild = nil
		if !published {
			_ = file.Close()
			_ = root.Remove(filepath.Base(file.Name()))
		}
	}()
	writer := bufio.NewWriterSize(file, 64<<10)
	// Each pass hands off the entire delta under mu. No graph work or
	// file sync on the foreground path, even during sustained updates.
	for pass := 0; ; pass++ {
		db.rebuild = []rebuildRecord{}
		db.mu.Unlock()
		cm.mu.RUnlock()
		if pass == 0 && stage.hnsw.cfg.M0 > 0 {
			stage.hnsw.copyLiveLinks(graph, records)
		}
		err = stage.copyRebuild(writer, source, db.disk, records)
		// A known delta rules out publication. Carry both durability
		// barriers forward until the private WAL has caught up.
		db.mu.RLock()
		caughtUp := len(db.rebuild) == 0 && db.arena == source
		db.mu.RUnlock()
		if err == nil && caughtUp {
			err = file.Sync()
			if err == nil {
				// Cover buffered group commits on the original inode too.
				// Flush serializes with Close via wal.mu. Hold neither the
				// registry nor db.mu while waiting for admission or disk.
				err = db.wal.Flush()
			}
		}
		cm.mu.RLock()
		if cm.collections[name] != db || cm.lazy.lastUse[name] == nil {
			db.mu.Lock()
			return nil
		}
		db.mu.Lock()
		if err != nil {
			return err
		}
		if db.arena != source || (emptyOnly && len(db.index) != 0) {
			return nil
		}
		if len(db.rebuild) == 0 {
			break
		}
		// ponytail: abandon a non-converging build rather than stall writers.
		// The worker schedules another check on every successful mutation.
		if pass >= 8 {
			return nil
		}
		records = db.rebuild
	}
	if len(stage.index) != len(db.index) {
		return fmt.Errorf("incomplete rebuild: got %d of %d", len(stage.index), len(db.index))
	}
	if err := db.wal.replaceFile(file); err != nil {
		return err
	}
	// Rename committed the new offsets even if directory sync fails.
	published = true
	db.arena, db.hnsw, db.index, db.revIndex, db.metaLocs = stage.arena, stage.hnsw, stage.index, stage.revIndex, stage.metaLocs
	db.pendingMu.Lock()
	db.pendingVecs = nil
	db.pendingMu.Unlock()
	db.wal.snapshotPrefix = 0
	return db.syncCheckpointLocked()
}

// The initial inventory contains unique immutable slots. Keep their proximity
// edges, never follow the source's current ID map (a newer version may exist).
// Pre-registering these nodes makes Add a no-op during base replay. Subsequent
// WAL frames still retire and insert nodes normally.
func (h *HNSWIndex) copyLiveLinks(source *HNSWIndex, records []rebuildRecord) {
	// Reserve the live inventory once, independent of the number of holes.
	h.nodesByIdx = make([]*HNSWNode, 0, len(records))
	h.Nodes = make(map[string]*HNSWNode, len(records))
	nodes := make([]HNSWNode, len(records))
	offsets := make(map[uint32]uint32, len(records))
	for i, r := range records {
		offsets[r.slot] = uint32(i)
	}
	// Add is the only topology writer. Don't hold it during vector or file I/O.
	source.insertMu.Lock()
	for i, r := range records {
		node := &nodes[i]
		node.ID, node.ArenaOffset = r.id, uint32(i)
		old := source.nodeByOffset(r.slot)
		if old != nil {
			node.Layer = old.Layer
		}
		node.Connections = make([][]uint32, node.Layer+1)
		if old != nil {
			for layer, links := range old.Connections {
				kept := make([]uint32, 0, len(links))
				for _, target := range links {
					if dst, ok := offsets[target]; ok {
						kept = append(kept, dst)
					}
				}
				node.Connections[layer] = kept
			}
		}
		h.Nodes[r.id] = node
		h.registerNode(node)
	}
	source.insertMu.Unlock()
	// Also joins pending slots that had no node when the copy began.
	h.installBaseCycle()
	h.refreshEntryNodeLocked()
}

func (stage *Levara) copyRebuild(w *bufio.Writer, source *VectorArena, disk *DiskStore, records []rebuildRecord) error {
	buf := make([]float32, source.dim)
	for i, r := range records {
		// Let runnable readers and writers proceed between batches of
		// background work, including when all metadata is cached.
		if i > 0 && i%128 == 0 {
			runtime.Gosched()
		}
		var vector []float32
		var data []byte
		if r.op == OpDelete {
			stage.applyReplacementLocked(r.id, nil)
		} else {
			// Arena.Add can normalize in place. Reuse one private vector.
			source.mu.RLock()
			v, err := source.getUnsafeNoLock(r.slot)
			copy(buf, v)
			source.mu.RUnlock()
			vector = buf
			if err != nil {
				return err
			}
			if r.loc.Length > 0 {
				data, err = disk.Read(r.loc)
				if err != nil {
					return err
				}
			}
			if err := stage.insertInMemory(r.id, vector, r.loc, data); err != nil {
				return err
			}
		}
		if err := writeWALEntryTo(w, r.op, r.id, vector, data, r.loc); err != nil {
			return err
		}
	}
	return w.Flush()
}
