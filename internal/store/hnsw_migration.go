package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

// MigrationGraph is private to one insert-only staging WAL. Sealed blocks
// retain only topology. The runtime still loads all vectors from the WAL.
type MigrationGraph struct {
	graph                 *HNSWIndex
	block                 *HNSWIndex
	lastEntry             *HNSWNode
	dim, count, blockRows int
}

// NewMigrationGraph leaves small collections on their normal replay path.
func NewMigrationGraph(dim, count int, cfg HNSWConfig) *MigrationGraph {
	if count <= exactScanSlots {
		return nil
	}
	// Two arena pages, independent of collection size (2730 rows at dim 768).
	return &MigrationGraph{graph: NewHNSWIndex(nil, cfg), dim: dim, count: count, blockRows: 2 * (PageSizeBytes / (4 * dim))}
}

// AddBatch consumes vectors in WAL order. Arena.Add normalizes in place, so
// the caller must finish writing and hashing the batch before handing it off.
func (m *MigrationGraph) AddBatch(ctx context.Context, batch []SnapshotRecord) error {
	for _, row := range batch {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.graph == nil || m.graph.Nodes[row.ID] != nil || len(m.graph.Nodes) >= m.count {
			return errors.New("expected unique inserts in migration WAL")
		}
		if m.block == nil {
			m.block = NewHNSWIndex(NewVectorArena(m.dim), m.graph.cfg)
		}
		b := m.block
		offset, err := b.Arena.Add(row.Vector)
		if err != nil {
			return err
		}
		b.Add(row.Vector, row.ID, offset)
		m.graph.Nodes[row.ID] = b.Nodes[row.ID]
		if len(b.nodesByIdx) == m.blockRows || len(m.graph.Nodes) == m.count {
			m.sealBlock()
		}
	}
	return nil
}

// Rebase once, including every upper-layer link. Exchanging the successors
// of two directed cycles produces one cycle. A final singleton is its own
// successor until the splice. No temporary self-link reaches the snapshot.
func (m *MigrationGraph) sealBlock() {
	h, b := m.graph, m.block
	base := uint32(len(h.nodesByIdx))
	for _, node := range b.nodesByIdx {
		node.ArenaOffset += base
		for _, links := range node.Connections {
			for i := range links {
				links[i] += base
			}
		}
	}
	entry := b.Nodes[b.EntryNodeID]
	if prev := m.lastEntry; prev != nil {
		if len(entry.Connections[0]) == 0 {
			entry.Connections[0] = []uint32{entry.ArenaOffset}
		}
		prev.Connections[0][0], entry.Connections[0][0] = entry.Connections[0][0], prev.Connections[0][0]
		// Give greedy descent a route between block entries as well. Preserve
		// both directions of the chain on layers shared by successive entries.
		for level := 1; level <= min(prev.Layer, entry.Layer); level++ {
			connect := func(from, to *HNSWNode) {
				links := from.Connections[level]
				from.Connections[level] = append([]uint32{to.ArenaOffset}, links[:min(len(links), h.cfg.M-1)]...)
			}
			connect(prev, entry)
			connect(entry, prev)
		}
	}
	h.nodesByIdx = append(h.nodesByIdx, b.nodesByIdx...)
	if entry.Layer > h.MaxLayer {
		h.EntryNodeID, h.MaxLayer = entry.ID, entry.Layer
	}
	m.lastEntry = entry
	m.block = nil
}

// Publish consumes the graph. The validator must not keep the construction
// graph alive while decoding the snapshot from disk.
func (m *MigrationGraph) Publish(ctx context.Context, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h := m.graph
	if h == nil || len(h.nodesByIdx) != m.count || !h.hasBaseCycle(h.Nodes[h.EntryNodeID], m.count) {
		return errors.New("incomplete migration graph")
	}
	f, err := os.Open(filepath.Join(dir, "meta.bin.wal"))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, hnswSnapshotFilename)
	cfg := h.cfg
	db := &Levara{dim: m.dim, hnswCfg: cfg, hnsw: h}
	if _, err = publishV3Snapshot(db, path, f, info.Size()); err != nil {
		return err
	}
	m.graph, m.lastEntry = nil, nil
	if err = ctx.Err(); err != nil {
		return err
	}
	_, err = validateV3SnapshotEnvelope(path, m.dim, cfg, f, info.Size(), false)
	return err
}
