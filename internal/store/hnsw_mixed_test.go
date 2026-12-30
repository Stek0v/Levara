package store

import (
	"fmt"
	"math/rand"
	"sort"
	"testing"
)

func TestHNSWMixedRecall(t *testing.T) {
	const dim = 128
	arena := NewVectorArena(dim)
	h := NewHNSWIndex(arena, DefaultHNSWConfig())
	h.randFloat64 = rand.New(rand.NewSource(7)).Float64
	rng := rand.New(rand.NewSource(43))
	add := func(id string, v []float32) uint32 {
		offset, err := arena.Add(v)
		if err != nil {
			t.Fatal(err)
		}
		h.Add(v, id, offset)
		return offset
	}
	for i := range dim {
		v := make([]float32, dim)
		v[i] = -1
		add(fmt.Sprint(i), v)
	}
	// An arena slot awaiting publication must not participate in top-k.
	pending := make([]float32, dim)
	pending[0] = -1
	if _, err := arena.Add(pending); err != nil {
		t.Fatal(err)
	}
	for i := range 1024 {
		v := make([]float32, dim)
		for j := range v {
			v[j] = float32(rng.Intn(19) - 9)
		}
		add(fmt.Sprint(i+dim), v)
	}
	h.MarkDeleted(0)
	add("0", pending)
	for i := range dim + 64 {
		q := make([]float32, dim)
		if i >= dim || i%2 != 0 {
			for j := range q {
				q[j] = float32(rng.NormFloat64()) * 0.006
			}
		}
		if i < dim {
			q[i] = -1
		}
		q = normalizeVec(q)
		got := h.Search(q, 5)
		if len(got) != 5 || (i < dim && got[0].ID != fmt.Sprint(i)) {
			t.Fatalf("query %d: %v", i, got)
		}
		scores := make([]float32, 0, len(h.Nodes))
		for _, node := range h.Nodes {
			scores = append(scores, 1-dist(q, h.vecNoLock(node.ArenaOffset)))
		}
		sort.Slice(scores, func(i, j int) bool { return scores[i] > scores[j] })
		seen := map[string]bool{}
		for j, row := range got {
			if seen[row.ID] || row.Score != scores[j] {
				t.Fatalf("query %d rank %d: %v want score %g", i, j, row, scores[j])
			}
			seen[row.ID] = true
		}
	}
	h.MarkDeleted(h.Nodes["0"].ArenaOffset)
	for _, row := range h.Search(pending, 10) {
		if row.ID == "0" {
			t.Fatal("deleted replacement returned")
		}
	}
}

// A large gap can come from inserts that never reached the graph. Neither
// the gap nor crossing the old eight-page cutoff should change the ranking.
func TestHNSWSearchAcrossPageLimit(t *testing.T) {
	const dim = 256
	cfg := DefaultHNSWConfig()
	cfg.EfSearchMin, cfg.EfSearchMult = 1, 1
	h := NewHNSWIndex(NewVectorArena(dim), cfg)
	axis := make([]float32, dim)
	axis[13] = -1
	dense := make([]float32, dim)
	for i := range dense {
		dense[i] = 1
	}
	// Cycle entry -> far -> target -> entry. With ef=1 the graph
	// drops the far neighbor before it can reach the target.
	far := append([]float32(nil), dense...)
	for i := range far {
		far[i] = -1
	}
	far[13] = 1
	target := append([]float32(nil), dense...)
	target[13] = -16
	for i, v := range [][]float32{make([]float32, dim), far, target} {
		off, err := h.Arena.Add(v)
		if err != nil {
			t.Fatal(err)
		}
		node := &HNSWNode{ID: fmt.Sprint(i), ArenaOffset: off, Connections: [][]uint32{{(off + 1) % 3}}}
		h.registerNode(node)
		h.Nodes[node.ID] = node
	}
	h.EntryNodeID, h.MaxLayer = "0", 0
	limit := 8 * h.Arena.vectorsPerPage
	h.nodesByIdx = append(h.nodesByIdx, make([]*HNSWNode, limit-3)...)
	for range 2 {
		for i, q := range [][]float32{axis, dense} {
			if got := h.Search(q, 1); len(got) != 1 || got[0].ID != "2" {
				t.Errorf("slots=%d dense=%t got %v", len(h.nodesByIdx), i == 1, got)
			}
		}
		h.nodesByIdx = append(h.nodesByIdx, nil)
	}
	h.MarkDeleted(2)
	if got := h.Search(dense, 5); len(got) != 2 || got[0].ID != "0" || got[1].ID != "1" {
		t.Fatalf("live matches: %v", got)
	}
}
