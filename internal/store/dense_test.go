package store

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
	"sync"
	"testing"
)

func TestDenseScreenDistance(t *testing.T) {
	rng := rand.New(rand.NewSource(43))
	for _, dim := range []int{1, 15, 16, 17, 31, 32, 33, 63, 128, 255, 256, 257, 768, 1024, 1537} {
		// Offset slices and poison the padding. A rounded-up load that
		// participates in the reduction must not escape detection.
		buf := make([]float32, 2*dim+64)
		for i := range buf {
			buf[i] = float32(math.NaN())
		}
		x, y := buf[1:dim+1], buf[dim+19:2*dim+19]
		for trial := range 32 {
			for i := range x {
				x[i], y[i] = rng.Float32()*2-1, rng.Float32()*2-1
				if trial == 0 {
					y[i] = x[i]
				}
				if trial == 1 {
					y[i] = -x[i]
				}
			}
			copy(x, normalizeVec(x))
			copy(y, normalizeVec(y))
			got, want := denseScreenDistance(x, y), dist(x, y)
			if !(math.Abs(float64(got-want)) <= 1e-6+2e-7*float64(dim)) {
				t.Fatalf("dim=%d trial=%d screen=%g exact=%g", dim, trial, got, want)
			}
		}
	}
}

func TestDenseScreenCloseScores(t *testing.T) {
	// All candidates lie close to the fifth score. The rejection filter
	// must not change the order or the actual scores returned to callers.
	const dim = 257
	h := NewHNSWIndex(NewVectorArena(dim), DefaultHNSWConfig())
	rng := rand.New(rand.NewSource(7))
	q := make([]float32, dim)
	for i := range q {
		q[i] = rng.Float32() - .5
	}
	q = normalizeVec(q)
	var want []float32
	for i := range 96 {
		v := append([]float32(nil), q...)
		v[0] += 0.125 - float32(i)*1e-6
		offset, err := h.Arena.Add(v)
		if err != nil {
			t.Fatal(err)
		}
		node := &HNSWNode{ID: fmt.Sprint(i), ArenaOffset: offset}
		h.registerNode(node)
		want = append(want, dist(q, h.vecNoLock(offset)))
	}
	sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
	got := h.completeTopK(q, 5, nil, &denseScan{})
	if len(got) != 5 {
		t.Fatal(len(got))
	}
	for i, sr := range got {
		if sr.d != want[i] || sr.d != dist(q, h.vecNoLock(sr.node.ArenaOffset)) {
			t.Fatalf("rank %d distance=%g want %g", i, sr.d, want[i])
		}
	}
}

func BenchmarkDenseSmallSearch(b *testing.B) {
	for _, dim := range []int{256, 768} {
		b.Run(fmt.Sprint(dim), func(b *testing.B) {
			rng := rand.New(rand.NewSource(42))
			h := NewHNSWIndex(NewVectorArena(dim), DefaultHNSWConfig())
			h.randFloat64 = rng.Float64
			vector := func() []float32 {
				v := make([]float32, dim)
				for i := range v {
					v[i] = rng.Float32() - .5
				}
				return v
			}
			for i := range 192 {
				v := vector()
				off, err := h.Arena.Add(v)
				if err != nil {
					b.Fatal(err)
				}
				h.Add(v, fmt.Sprint(i), off)
				if i >= 128 {
					h.MarkDeleted(off - 4)
				}
			}
			q := vector()
			for b.Loop() {
				h.Search(q, 5)
			}
		})
	}
}

func TestDenseSmallGraphBoundary(t *testing.T) {
	h := NewHNSWIndex(NewVectorArena(2), DefaultHNSWConfig())
	for i := range 257 {
		v := []float32{1, float32(i) / 256}
		off, err := h.Arena.Add(v)
		if err != nil {
			t.Fatal(err)
		}
		if i == 254 { // unpublished arena slot
			continue
		}
		h.Add(v, fmt.Sprint(i), off)
		if i == 253 {
			h.MarkDeleted(off)
		}
		if i >= 255 {
			got := h.Search([]float32{1, 1}, 5)
			want := []string{"255", "252", "251", "250", "249"}
			if i == 256 {
				want = []string{"256", "255", "252", "251", "250"}
			}
			if len(got) != len(want) {
				t.Fatal(len(got))
			}
			for j, id := range want {
				if got[j].ID != id {
					t.Fatalf("%d slots, rank %d: got %s want %s", i+1, j, got[j].ID, id)
				}
			}
		}
	}
}

func TestDenseSpanBounds(t *testing.T) {
	const dim = 33
	a := NewVectorArena(dim)
	h := NewHNSWIndex(a, DefaultHNSWConfig())
	rng := rand.New(rand.NewSource(1729))
	random := func() []float32 {
		v := make([]float32, dim)
		for i := range v {
			v[i] = rng.Float32() - .5
		}
		return normalizeVec(v)
	}
	anchor := random()
	for i := range 16*ballSize + 7 {
		v := append([]float32(nil), anchor...)
		if i >= 8*ballSize && i%ballSize == 0 {
			v = random()
			anchor = v
			v = append([]float32(nil), v...)
		}
		for j := range v {
			v[j] += .02 * (rng.Float32() - .5)
		}
		if i == 12*ballSize {
			clear(v)
		}
		off, err := a.Add(v)
		if err != nil {
			t.Fatal(err)
		}
		if i == 31 {
			continue
		}
		h.registerNode(&HNSWNode{ID: fmt.Sprint(i), ArenaOffset: off})
		if i%29 == 0 {
			h.MarkDeleted(off)
		}
	}
	q := append([]float32(nil), h.vecNoLock(0)...)
	for i := range q {
		q[i] *= -1.0004
	}
	if n := a.skipSpan(q, normSquared(q), 0, len(h.nodesByIdx), .05); n < 8*ballSize {
		t.Fatalf("skipped %d, want at least eight blocks", n)
	}
	for trial := range 128 {
		if trial > 0 {
			q = random()
		}
		var want []float32
		for i, node := range h.nodesByIdx {
			if node != nil && !h.isDeleted(uint32(i)) {
				want = append(want, dist(q, h.vecNoLock(uint32(i))))
			}
		}
		sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
		got := h.completeTopK(q, 5, nil, &denseScan{})
		if len(got) != 5 {
			t.Fatal(len(got))
		}
		for j, sr := range got {
			if sr.d != want[j] {
				t.Fatalf("query %d rank %d: %v != %v", trial, j, sr.d, want[j])
			}
		}
	}
}

func TestDenseIsolatedBlock(t *testing.T) {
	a := NewVectorArena(2)
	for i := range 3 * ballSize {
		v := []float32{1, 0}
		if i >= ballSize && i%2 == 1 {
			v[0] = -1
		}
		if _, err := a.Add(v); err != nil {
			t.Fatal(err)
		}
	}
	if a.useBounds() {
		t.Fatal("one tight block switched the whole index to sparse visitation")
	}
}

func TestDensePrefixPublication(t *testing.T) {
	a := NewVectorArena(8)
	h := NewHNSWIndex(a, DefaultHNSWConfig())
	q := []float32{1, 1, 1, 1, 1, 1, 1, 1}
	add := func(id string, x float32) uint32 {
		v := append([]float32(nil), q...)
		v[0] = x
		off, err := a.Add(v)
		if err != nil {
			t.Fatal(err)
		}
		if id != "" {
			h.Add(v, id, off)
		}
		return off
	}
	hole := add("", 1)
	for i := 1; i <= 2048; i++ {
		add(fmt.Sprint(i), float32(i+3))
	}
	check := func(id string) {
		t.Helper()
		rows := h.Search(q, 5)
		if len(rows) != 5 || rows[0].ID != id {
			t.Fatalf("want %s first, got %v", id, rows)
		}
		if p := h.memo[denseKey(normalizeVec(q), 5)]; p.end != len(h.nodesByIdx) {
			t.Fatalf("prefix %d", p.end)
		}
	}
	check("1")
	check("1")
	best := add("tail", 2)
	check("tail")
	h.MarkDeleted(best)
	check("1")
	add("tail", 3)
	check("tail")
	h.Add(h.vecNoLock(hole), "hole", hole)
	check("hole")
	if len(h.Search(q, 10)) != 10 {
		t.Fatal("k not respected")
	}
	q[0] = 44
	if got := h.Search(q, 5); len(got) != 5 || got[0].ID != "41" {
		t.Fatal(got)
	}
}

func TestDenseGroupsAcrossPermutations(t *testing.T) {
	const dim, n = 12, 2061
	rng := rand.New(rand.NewSource(42))
	center := func(cluster int) []float32 {
		v := make([]float32, dim)
		for j := range v {
			v[j] = 1
			if cluster&(1<<(j%3)) != 0 {
				v[j] = -1
			}
		}
		return v
	}
	rows := make([][]float32, n)
	for i := range rows {
		v := center(i % 8)
		for j := range v {
			v[j] += 0.18 * (rng.Float32() - .5)
		}
		rows[i] = v
	}
	for _, order := range [][]int{rng.Perm(n), rng.Perm(n)} {
		a := NewVectorArena(dim)
		h := NewHNSWIndex(a, DefaultHNSWConfig())
		for _, id := range order {
			v := append([]float32(nil), rows[id]...)
			off, err := a.Add(v)
			if err != nil {
				t.Fatal(err)
			}
			h.Add(v, fmt.Sprint(id), off)
			if id%53 == 0 {
				h.MarkDeleted(off)
			}
		}
		if !a.useGroups() || a.useBounds() || a.grouped != n || len(a.groups) != 8 {
			t.Fatalf("groups=%d covered=%d", len(a.groups), a.grouped)
		}
		for cluster := range 8 {
			q := normalizeVec(center(cluster))
			ids := a.groupCandidates(q, .025, n)
			if len(ids) != len(a.groups[directionKey(q)].offsets) || len(ids) < 250 {
				t.Fatalf("unexpected candidate count %d", len(ids))
			}
			for j, id := range ids {
				if order[id]%8 != cluster || j > 0 && id <= ids[j-1] {
					t.Fatalf("wrong cluster or scan order at %d", id)
				}
			}
			got := h.Search(q, 5)
			var want []float32
			for i := range n {
				if !h.isDeleted(uint32(i)) {
					want = append(want, dist(q, h.vecNoLock(uint32(i))))
				}
			}
			sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
			if len(got) != 5 {
				t.Fatal(got)
			}
			for j, r := range got {
				if r.Score != 1-want[j] {
					t.Fatalf("rank %d score %v want %v", j, r.Score, 1-want[j])
				}
			}
		}
		// Unpublished tail in the same partial bitmap word, then a group
		// made too broad by points with the same projection signs.
		q := normalizeVec(center(0))
		add := func(v []float32) {
			if _, err := a.Add(v); err != nil {
				t.Fatal(err)
			}
		}
		add(center(0))
		ids := a.groupCandidates(q, .025, n)
		if len(ids) == 0 || ids[len(ids)-1] >= n {
			t.Fatal("unpublished tail escaped")
		}
		for j := range 6 {
			v := center(0)
			v[j] = 100
			add(v)
		}
		g := a.groups[directionKey(q)]
		if !g.loose || g.low != nil || a.grouped != int(a.totalVectors)-len(g.offsets) {
			t.Fatal("wide box not retired")
		}
		for id := uint32(n + 1); id < a.totalVectors; id++ {
			ids = a.groupCandidates(h.vecNoLock(id), .025, int(a.totalVectors))
			if len(ids) != 1 || ids[0] != id {
				t.Fatalf("loose group lost outlier %d: %v", id, ids)
			}
		}
		if a.groupCandidates(q, 2, int(a.totalVectors)) != nil {
			t.Fatal("expected full scan for wide cutoff")
		}
	}
}

func TestDenseLazyGroups(t *testing.T) {
	a := NewVectorArena(12)
	h := NewHNSWIndex(a, DefaultHNSWConfig())
	q := []float32{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}
	appendRows := func(n int, compact bool) {
		for i := range n {
			v := append([]float32(nil), q...)
			if !compact && i%2 == 0 {
				for j := range v {
					v[j] = -1
				}
			}
			off, err := a.Add(v)
			if err != nil {
				t.Fatal(err)
			}
			h.Add(v, fmt.Sprint(off), off)
		}
	}
	appendRows(2047, false)
	if len(h.Search(q, 5)) != 5 || a.groups != nil {
		t.Fatal("small search built groups")
	}
	appendRows(1, false)
	if a.groups != nil {
		t.Fatal("append built groups")
	}
	// Race the first published group index, not a memo hit.
	start := make(chan struct{})
	var readers sync.WaitGroup
	for i := range 12 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			query := append([]float32(nil), q...)
			query[i] += .01
			<-start
			if rows := h.Search(query, 5); len(rows) != 5 || rows[4].Score < .99 {
				t.Errorf("incomplete first search %v", rows)
			}
		}()
	}
	close(start)
	readers.Wait()
	if a.grouped != 2048 || len(a.groups) != 2 {
		t.Fatalf("grouped=%d keys=%d", a.grouped, len(a.groups))
	}
	appendRows(2048, true)
	if !a.useBounds() || len(h.Search(q, 6)) != 6 || a.groups != nil || a.grouped != 0 {
		t.Fatal("unused groups retained or rebuilt")
	}
	appendRows(64, false)
	if a.useBounds() || a.groups != nil {
		t.Fatal("expected lazy transition")
	}
	if len(h.Search(q, 7)) != 7 || a.grouped != 4160 {
		t.Fatalf("missing transition rows: %d", a.grouped)
	}
}
