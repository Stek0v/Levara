package store

import "io"

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/stek0v/levara/internal/archivechunk"
)

const v3SnapshotVersion = 1

var errV3SnapshotMismatch = errors.New("v3 HNSW snapshot mismatch")

type v3SnapshotNode struct {
	ID          string     `json:"id"`
	Layer       int        `json:"layer"`
	Offset      uint32     `json:"offset"`
	Connections [][]uint32 `json:"connections"`
	Deleted     bool       `json:"deleted,omitempty"`
}

type v3SnapshotFile struct {
	Magic          string           `json:"magic"`
	Version        int              `json:"version"`
	Dimension      int              `json:"dimension"`
	Config         HNSWConfig       `json:"config"`
	WALPrefixBytes int64            `json:"wal_prefix_bytes"`
	WALPrefixSHA   string           `json:"wal_prefix_sha256"`
	EntryNodeID    string           `json:"entry_node_id"`
	EntryOffset    uint32           `json:"entry_offset"`
	MaxLayer       int              `json:"max_layer"`
	Nodes          []v3SnapshotNode `json:"nodes"`
	PayloadSHA     string           `json:"payload_sha256"`
}

type v3SnapshotWriteStats struct {
	SnapshotBytes int64
	PeakTempBytes int64
}

func writeV3HNSWSnapshot(db *Levara, snapshotPath string, walPrefix []byte) (v3SnapshotWriteStats, error) {
	return publishV3Snapshot(db, snapshotPath, bytes.NewReader(walPrefix), int64(len(walPrefix)))
}

func publishV3Snapshot(db *Levara, snapshotPath string, wal io.Reader, size int64) (v3SnapshotWriteStats, error) {
	digest, err := snapshotWALDigest(wal, size, db.dim)
	if err != nil {
		return v3SnapshotWriteStats{}, err
	}
	return publishV3SnapshotWithDigest(db, snapshotPath, size, digest)
}

func publishV3SnapshotWithDigest(db *Levara, snapshotPath string, size int64, digest string) (v3SnapshotWriteStats, error) {
	dir := filepath.Dir(snapshotPath)
	dirInfo, err := os.Lstat(dir)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return v3SnapshotWriteStats{}, errors.New("snapshot directory must be a real directory")
	}
	if info, err := os.Lstat(snapshotPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return v3SnapshotWriteStats{}, errors.New("snapshot destination is a symlink")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return v3SnapshotWriteStats{}, err
	}
	tmp, err := os.CreateTemp(dir, ".hnsw-snapshot-*")
	if err != nil {
		return v3SnapshotWriteStats{}, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	written, err := streamV3Graph(tmp, db, size, digest)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return v3SnapshotWriteStats{}, err
	}
	if err := os.Rename(tmpName, snapshotPath); err != nil {
		return v3SnapshotWriteStats{}, err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return v3SnapshotWriteStats{}, err
	}
	err = directory.Sync()
	_ = directory.Close()
	if err != nil {
		return v3SnapshotWriteStats{}, err
	}
	return v3SnapshotWriteStats{SnapshotBytes: written, PeakTempBytes: written}, nil
}

type v3WALNodeState struct {
	ID      string
	Deleted bool
}

func snapshotMismatch(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errV3SnapshotMismatch, fmt.Sprintf(format, args...))
}

func validateV3SnapshotEnvelope(snapshotPath string, dim int, cfg HNSWConfig, wal io.ReaderAt, size int64, allowTail bool) (*v3Read, error) {
	file, err := readV3Graph(snapshotPath, dim, cfg)
	if err != nil {
		return nil, err
	}
	if !file.validPrefix(size, allowTail) {
		return nil, snapshotMismatch("WAL prefix length")
	}
	if err := file.checkPayload(); err != nil {
		return nil, err
	}
	sum := sha256.New()
	prefix := io.TeeReader(io.NewSectionReader(wal, 0, file.WALPrefixBytes), sum)
	states := make([]v3WALNodeState, 0, file.count)
	active := make(map[string]uint32, file.count)
	var archive archivechunk.Index
	retire := func(id string) {
		if old, ok := active[id]; ok {
			states[old].Deleted = true
			delete(active, id)
		}
	}
	err = walkSnapshotSection(prefix, dim, file.WALPrefixBytes, func(op byte, record SnapshotRecord) error {
		archive.Apply(record.ID, record.Data, retire)
		retire(record.ID)
		if op == OpInsert {
			offset := uint32(len(states))
			states = append(states, v3WALNodeState{ID: record.ID})
			active[record.ID] = offset
		}
		return nil
	})
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return nil, err
		}
		return nil, snapshotMismatch("WAL prefix frame boundary: %v", err)
	}
	if hex.EncodeToString(sum.Sum(nil)) != file.WALPrefixSHA {
		return nil, snapshotMismatch("WAL prefix digest")
	}
	h := file.graph
	ordered := h.nodesByIdx
	if file.count > 0 && uint64(ordered[file.count-1].ArenaOffset) >= uint64(len(states)) {
		return nil, snapshotMismatch("node offset out of range")
	}
	// A pending insert can be retired before the async indexer sees it.
	// Only allocate sparse slots from the validated WAL, never a JSON offset.
	// Strict order plus the last-offset check proves dense rows already
	// occupy their final slots. Never overwrite an unvalidated offset.
	if file.count != len(states) {
		h.nodesByIdx = make([]*HNSWNode, len(states))
	}
	h.Nodes = make(map[string]*HNSWNode, file.count)
	for _, node := range ordered {
		offset := node.ArenaOffset
		want := states[offset]
		if node.ID != want.ID || h.isDeleted(offset) != want.Deleted {
			return nil, snapshotMismatch("node identity or tombstone mismatch at offset %d", offset)
		}
		if !want.Deleted && node.Layer > file.MaxLayer {
			return nil, snapshotMismatch("active layer exceeds entry max layer")
		}
		h.nodesByIdx[offset] = node
		h.Nodes[node.ID] = node
	}
	for offset, state := range states {
		if !state.Deleted && h.nodesByIdx[offset] == nil {
			return nil, snapshotMismatch("active WAL offset %d missing from graph", offset)
		}
	}
	if file.count == 0 {
		if file.EntryNodeID != "" || file.MaxLayer != -1 {
			return nil, snapshotMismatch("nonempty entry for empty graph")
		}
	} else {
		entry := h.Nodes[file.EntryNodeID]
		if entry == nil || file.EntryNodeID == "" || entry.ArenaOffset != file.EntryOffset || entry.Layer != file.MaxLayer {
			return nil, snapshotMismatch("entry node mismatch")
		}
		offset, live := active[file.EntryNodeID]
		if h.isDeleted(file.EntryOffset) == live || live && offset != file.EntryOffset {
			return nil, snapshotMismatch("entry node does not match final WAL state")
		}
	}
	// One generation per layer avoids a fresh duplicate-edge map per node.
	seen := make([]uint32, len(states))
	var generation uint32
	for _, node := range ordered {
		for level, layer := range node.Connections {
			limit := cfg.M
			if level == 0 {
				limit = cfg.M0
			}
			if len(layer) > limit {
				return nil, snapshotMismatch("degree exceeds config")
			}
			generation++
			for _, target := range layer {
				if uint64(target) >= uint64(len(states)) {
					return nil, snapshotMismatch("layer target out of range")
				}
				other := h.nodesByIdx[target]
				if other == nil || other == node || other.Layer < level {
					return nil, snapshotMismatch("invalid layer target")
				}
				if seen[target] == generation {
					return nil, snapshotMismatch("duplicate layer edge")
				}
				seen[target] = generation
			}
		}
	}
	return file, nil
}

// A cycle in slot zero needs no new on-disk fields. Checking its length also
// recognizes snapshots written by the old closest-neighbor-only pruner.
func (h *HNSWIndex) hasBaseCycle(entry *HNSWNode, count int) bool {
	if count <= 1 {
		return true
	}
	node := entry
	for step := 1; step <= count; step++ {
		links := node.Connections[0]
		if len(links) == 0 {
			return false
		}
		node = h.nodeByOffset(links[0])
		if node == entry {
			return step == count
		}
	}
	return false
}

// A legacy graph is safe for exact read-only use if all base-layer nodes
// can reach the entry and the entry can reach them. Upper-layer descent may
// start a search at any of those nodes, including a tombstone.
func (h *HNSWIndex) baseStronglyConnected(entry *HNSWNode, count int) bool {
	reachesAll := func(incoming [][]uint32) bool {
		seen := make([]bool, len(h.nodesByIdx))
		seen[entry.ArenaOffset] = true
		work := []uint32{entry.ArenaOffset}
		for i := 0; i < len(work); i++ {
			links := h.nodeByOffset(work[i]).Connections[0]
			if incoming != nil {
				links = incoming[work[i]]
			}
			for _, target := range links {
				if !seen[target] {
					seen[target] = true
					work = append(work, target)
				}
			}
		}
		return len(work) == count
	}
	if !reachesAll(nil) {
		return false
	}
	incoming := make([][]uint32, len(h.nodesByIdx))
	for _, node := range h.nodesByIdx {
		if node != nil {
			for _, target := range node.Connections[0] {
				incoming[target] = append(incoming[target], node.ArenaOffset)
			}
		}
	}
	return reachesAll(incoming)
}

// installBaseCycle migrates a validated legacy topology in offset order. Splice
// beside a prior proximity neighbor where available. Preserve the relative
// order of remaining links and evict at most one neighbor per base-layer node.
// Runs only before publication or under the exclusive index lock, once per load.
func (h *HNSWIndex) installBaseCycle() {
	next := make([]uint32, len(h.nodesByIdx))
	var previous *HNSWNode
	for _, node := range h.nodesByIdx {
		if node == nil {
			continue
		}
		offset := node.ArenaOffset
		if previous == nil {
			next[offset] = offset
		} else {
			anchor := previous.ArenaOffset
			for _, target := range node.Connections[0] {
				if target < offset {
					anchor = target
					break
				}
			}
			next[offset], next[anchor] = next[anchor], offset
		}
		previous = node
	}
	for offset, node := range h.nodesByIdx {
		if node == nil || next[offset] == uint32(offset) {
			continue
		}
		links := node.Connections[0]
		target := next[offset]
		pos := slices.Index(links, target)
		if pos == -1 {
			if len(links) < h.cfg.M0 {
				links = append(links, target)
			}
			pos = len(links) - 1
		}
		copy(links[1:pos+1], links[:pos])
		links[0] = target
		node.Connections[0] = links
	}
}

func (file *v3Read) attach(arena *VectorArena) (*HNSWIndex, error) {
	h := file.graph
	if arena.Size() != len(h.nodesByIdx) {
		return nil, snapshotMismatch("arena size %d != graph size %d", arena.Size(), len(h.nodesByIdx))
	}
	h.Arena = arena
	h.EntryNodeID, h.MaxLayer = file.EntryNodeID, file.MaxLayer
	entry := h.Nodes[h.EntryNodeID]
	if h.cfg.M0 > 0 && !h.hasBaseCycle(entry, file.count) {
		if h.baseStronglyConnected(entry, file.count) {
			h.legacyBaseLinks = true
		} else {
			h.installBaseCycle()
		}
	}
	return h, nil
}

func loadV3HNSWSnapshot(snapshotPath string, arena *VectorArena, dim int, cfg HNSWConfig, wal []byte, allowTail bool) (*HNSWIndex, int64, error) {
	file, err := validateV3SnapshotEnvelope(snapshotPath, dim, cfg, bytes.NewReader(wal), int64(len(wal)), allowTail)
	if err != nil {
		return nil, 0, err
	}
	h, err := file.attach(arena)
	return h, file.WALPrefixBytes, err
}

// validateV3SnapshotEnvelope already walked the entire covered prefix
// with the strict frame decoder. Only an uncovered tail can need repair.
// Check the reopened descriptor and require an exact length on the fast
// path, even if the caller normally allows tails. Both paths rehash the
// snapshot and WAL prefix before truncating the metadata store.
func (file *v3Read) prepareReplay(path string, wal *WAL, dim int, allowTail bool) (int64, error) {
	info, err := wal.file.Stat()
	if err != nil {
		return 0, err
	}
	if info.Size() == file.WALPrefixBytes {
		return file.recheck(path, wal.file, false)
	}
	if err := wal.prepareRecovery(dim); err != nil {
		return 0, err
	}
	return file.recheck(path, wal.file, allowTail)
}

func openV3SnapshotLevara(dim int, storagePath, snapshotPath string, allowTail bool, configs ...HNSWConfig) (*Levara, error) {
	cfg := DefaultHNSWConfig()
	if len(configs) > 0 {
		cfg = configs[0]
	}
	source, err := os.Open(storagePath + ".wal")
	if err != nil {
		return nil, err
	}
	info, err := source.Stat()
	if err != nil {
		source.Close()
		return nil, err
	}
	file, err := validateV3SnapshotEnvelope(snapshotPath, dim, cfg, source, info.Size(), allowTail)
	source.Close()
	if err != nil {
		return nil, err
	}
	wal, err := OpenWal(storagePath + ".wal")
	if err != nil {
		return nil, err
	}
	failWAL := func(err error) (*Levara, error) { _ = wal.Close(); return nil, err }
	walSize, err := file.prepareReplay(snapshotPath, wal, dim, allowTail)
	if err != nil {
		return failWAL(err)
	}
	ds, err := NewDiskStore(storagePath)
	if err != nil {
		return failWAL(err)
	}
	fail := func(err error) (*Levara, error) { _ = wal.Close(); _ = ds.Close(); return nil, err }
	if err := ds.Truncate(); err != nil {
		return fail(err)
	}
	// The snapshot count includes retired rows. Bound the reservation on
	// deletion-heavy logs while avoiding map growth for small collections.
	reserve := min(file.count, 2048)
	db := &Levara{index: make(map[string]uint32, reserve), revIndex: make([]string, len(file.graph.nodesByIdx)), arena: NewVectorArena(dim), metaLocs: make(map[uint32]FileLocation, reserve), disk: ds, dim: dim, wal: wal, hnswCfg: cfg, indexSignal: make(chan struct{}, 1)}
	// Use smaller fixed pages for a short graph, including an empty
	// snapshot with a WAL tail. Keep offsets stable as the collection grows.
	const tinyRows = 128
	if len(db.revIndex) <= tinyRows {
		db.arena.vectorsPerPage = min(db.arena.vectorsPerPage, 2*tinyRows)
	}
	metadata := ds.replayWriter()
	prefixLength := file.WALPrefixBytes
	apply := func(op byte, record SnapshotRecord, graph bool) error {
		switch op {
		case OpInsert:
			loc, err := ds.appendMetadata(metadata, record.Data)
			if err != nil {
				return err
			}
			if graph {
				return db.insertInMemory(record.ID, record.Vector, loc, record.Data)
			}
			idx, err := db.arena.Add(record.Vector)
			if err != nil {
				return err
			}
			db.applyReplacementLocked(record.ID, record.Data)
			db.index[record.ID] = idx
			for int(idx) >= len(db.revIndex) {
				db.revIndex = append(db.revIndex, make([]string, 1024)...)
			}
			db.revIndex[idx], db.metaLocs[idx] = record.ID, loc
		case OpDelete:
			db.applyReplacementLocked(record.ID, nil)
		}
		return nil
	}
	if err := walkSnapshotSection(io.NewSectionReader(wal.file, 0, prefixLength), dim, prefixLength, func(op byte, record SnapshotRecord) error { return apply(op, record, false) }); err != nil {
		return fail(err)
	}
	snapshot, err := file.attach(db.arena)
	if err != nil {
		return fail(err)
	}
	db.hnsw = snapshot
	if tail := walSize - prefixLength; tail > 0 {
		if err := walkSnapshotSection(io.NewSectionReader(wal.file, prefixLength, tail), dim, tail, func(op byte, record SnapshotRecord) error {
			return apply(op, record, true)
		}); err != nil {
			return fail(err)
		}
	}
	if err := metadata.Flush(); err != nil {
		return fail(err)
	}
	// Count physical rows after tail replay, including retired offsets.
	wal.smallBatch = db.arena.totalVectors <= tinyRows
	db.hnsw.fastReplace = wal.smallBatch && cfg.M0 > 0
	if wal.smallBatch && ds.pos > 0 && ds.pos <= 32<<10 {
		// Avoid a pread per search hit. On a short read keep using the file.
		ds.prefix, _ = ds.Read(FileLocation{Length: int32(ds.pos)})
	}
	wal.snapshotPrefix = prefixLength
	db.walCheckpointBaseline = walSize
	go db.indexerLoop()
	return db, nil
}

func openV3SnapshotOrRebuild(dim int, storagePath, snapshotPath string, allowTail bool, configs ...HNSWConfig) (*Levara, bool, error) {
	db, err := openV3SnapshotLevara(dim, storagePath, snapshotPath, allowTail, configs...)
	if err == nil {
		return db, true, nil
	}
	if !errors.Is(err, errV3SnapshotMismatch) {
		return nil, false, err
	}
	cfg := DefaultHNSWConfig()
	if len(configs) > 0 {
		cfg = configs[0]
	}
	db, err = NewLevara(dim, storagePath, cfg)
	return db, false, err
}

func sha256String(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
