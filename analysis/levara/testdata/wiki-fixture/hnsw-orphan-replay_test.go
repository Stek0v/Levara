// Run with the companion hnsw-orphan-replay.py against the pinned legacy builder.
package store

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

const orphanID = "vec_3f159bbc01b897e1384efd4cbc329b06"

type pruneProbe struct {
	Neighbor             uint32  `json:"neighbor_offset"`
	BeforePrune          int     `json:"degree_after_append"`
	ProposedRank         int     `json:"rank_by_neighbor_distance"`
	ProposedDistance     float32 `json:"proposed_distance"`
	AfterPrune           int     `json:"degree_after_prune"`
	FarthestKeptDistance float32 `json:"farthest_kept_distance"`
	Retained             bool    `json:"retained"`
}

type orphanStep struct {
	Insert   uint32   `json:"insert_offset"`
	Entry    uint32   `json:"entry_offset"`
	Incoming []uint32 `json:"incoming_l0"`
	Outgoing int      `json:"outgoing_l0_count"`
}

func TestFrozenOrphanReplay(t *testing.T) {
	read := func(path string) []byte {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	wal := read("meta.bin.wal")
	original := read("hnsw.snapshot")
	var graph v3SnapshotFile
	if err := json.Unmarshal(original, &graph); err != nil {
		t.Fatal(err)
	}
	if sha256String(original) != "0862c2e33b3ad55a4cf459f4f84a2900023a6782b18f83850fdc1848177d55e2" ||
		sha256String(wal) != graph.WALPrefixSHA || len(graph.Nodes) != 197 {
		t.Fatal("wrong fixture")
	}

	arena := NewVectorArena(graph.Dimension)
	h := NewHNSWIndex(arena, graph.Config)
	var probes []pruneProbe
	var steps []orphanStep
	// Read the locked neighbor list on either side of the legacy prune.
	observeOrphan = func(id string, neighbor *HNSWNode, layer int, idx uint32, getVec vecFn, after bool) {
		if id != orphanID {
			return
		}
		if layer != 0 {
			t.Fatal("unexpected target height")
		}
		links := neighbor.Connections[layer]
		v := getVec(neighbor.ArenaOffset)
		if !after {
			if links[len(links)-1] != idx {
				t.Fatal("missing proposed backlink")
			}
			d := dist(v, getVec(idx))
			rank := 1
			for _, old := range links[:len(links)-1] {
				if dist(v, getVec(old)) <= d {
					rank++
				} // older links win ties in stable pruning
			}
			probes = append(probes, pruneProbe{Neighbor: neighbor.ArenaOffset, BeforePrune: len(links), ProposedRank: rank, ProposedDistance: d})
			return
		}
		p := &probes[len(probes)-1]
		if p.Neighbor != neighbor.ArenaOffset {
			t.Fatal("mispaired prune probe")
		}
		p.AfterPrune = len(links)
		p.Retained = slices.Contains(links, idx)
		for _, kept := range links {
			p.FarthestKeptDistance = max(p.FarthestKeptDistance, dist(v, getVec(kept)))
		}
		if p.BeforePrune != 33 || p.ProposedRank != 33 || p.AfterPrune != 32 || p.Retained ||
			p.FarthestKeptDistance >= p.ProposedDistance {
			t.Fatalf("unexpected prune: %+v", p)
		}
	}
	defer func() { observeOrphan = nil }()

	n := 0
	err := WalkWALStrict(context.Background(), bytes.NewReader(wal), graph.Dimension, int64(len(wal)), func(op byte, row SnapshotRecord) error {
		if n >= len(graph.Nodes) {
			t.Fatal("excess WAL rows")
		}
		node := graph.Nodes[n]
		if op != OpInsert || node.Deleted || node.ID != row.ID || int(node.Offset) != n {
			t.Fatalf("bad row %d", n)
		}
		offset, err := arena.Add(row.Vector)
		if err != nil {
			return err
		}
		if offset != node.Offset {
			t.Fatalf("wrong arena offset at %d", n)
		}
		draws := 0
		h.randFloat64 = func() float64 {
			draws++
			if draws <= node.Layer {
				return .25
			}
			return .75
		}
		h.Add(row.Vector, row.ID, offset)
		if draws != node.Layer+1 {
			t.Fatalf("wrong height at %d", n)
		}
		if target := h.Nodes[orphanID]; target != nil {
			step := orphanStep{Insert: offset, Entry: h.Nodes[h.EntryNodeID].ArenaOffset, Incoming: []uint32{}, Outgoing: len(target.Connections[0])}
			for _, other := range h.nodesByIdx[:n+1] {
				if slices.Contains(other.Connections[0], target.ArenaOffset) {
					step.Incoming = append(step.Incoming, other.ArenaOffset)
				}
			}
			steps = append(steps, step)
		}
		n++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != len(graph.Nodes) || len(probes) != 32 || len(steps) != 5 {
		t.Fatal("incomplete replay")
	}
	db := &Levara{dim: graph.Dimension, hnsw: h, hnswCfg: graph.Config}
	rebuilt := filepath.Join(t.TempDir(), "hnsw.snapshot")
	if _, err := writeV3HNSWSnapshot(db, rebuilt, wal); err != nil {
		t.Fatal(err)
	}
	out := read(rebuilt)
	if !bytes.Equal(out, original) {
		t.Fatalf("snapshot mismatch: %s", sha256String(out))
	}
	lists, edges := 0, 0
	for _, node := range graph.Nodes {
		for _, links := range node.Connections {
			lists++
			edges += len(links)
		}
	}
	report := map[string]any{
		"baseline_hnsw_go_sha256": "43f33ef7de8bd70b6b07035fe75cc5e2dfeb4fc8cc6f8cc3d880de4d19aa85c1",
		"archive_sha256":          "c61b9a43ddac9ea7b7c6b7da2153804e12deb53500ef41f9ef43d8dbe2e76fa4",
		"wal_sha256":              sha256String(wal), "original_snapshot_sha256": sha256String(original), "replayed_snapshot_sha256": sha256String(out),
		"method": "Sequential native Add using WAL ID, vector and arena offset order, fixed snapshot heights and config. Neighbor lists are observed around the reciprocal prune. Adjacency is never supplied to the builder. The complete native snapshot is compared byte-for-byte.",
		"scope":  "Deterministic reconstruction with the stored heights. The archive contains no trace of the original execution.",
		"nodes":  n, "ordered_adjacency_lists": lists, "directed_edges_all_layers": edges, "target_id": orphanID, "target_offset": h.Nodes[orphanID].ArenaOffset,
		"target_layer": h.Nodes[orphanID].Layer, "target_backlink_proposals": probes, "target_after_each_remaining_insert": steps,
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(os.Getenv("ORPHAN_REPORT"), append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
}
