package store

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"math"
	"math/rand"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/viterin/vek/vek32"
)

// HNSWConfig holds tunable parameters for the HNSW graph construction and search.
// See [DefaultHNSWConfig] for recommended starting values.
type HNSWConfig struct {
	M              int     // max neighbors per node (default 16)
	M0             int     // max neighbors at layer 0 (default 2*M)
	EfConstruction int     // construction beam width; 0 preserves the legacy M/M0 breadth
	EfSearchMult   int     // efSearch = k * EfSearchMult (default 6)
	EfSearchMin    int     // minimum efSearch (default 48)
	LevelMult      float64 // level distribution parameter (default 1/ln(2))
}

// constructionBreadth normalizes the opt-in construction beam per layer. A
// zero value preserves the historical behavior, and a smaller explicit value
// never reduces the candidate set below the layer's neighbor capacity.
func (h *HNSWIndex) constructionBreadth(maxConn int) int {
	if h.cfg.EfConstruction <= maxConn {
		return maxConn
	}
	return h.cfg.EfConstruction
}

// DefaultHNSWConfig returns production-ready HNSW parameters: M=16, M0=32,
// legacy construction breadth, efSearchMult=6, and efSearchMin=48. These
// values preserve recall@10 >= 0.90 while keeping mixed search/write latency
// within the production SLO.
func DefaultHNSWConfig() HNSWConfig {
	return HNSWConfig{
		M:            16,
		M0:           32,
		EfSearchMult: 6,
		EfSearchMin:  48,
		LevelMult:    1.0 / 0.69,
	}
}

// HNSWNode is a single node in the HNSW graph. It stores the string ID, its
// maximum layer, and per-layer adjacency lists expressed as arena offsets for
// O(1) vector lookups without hash-map indirection.
type HNSWNode struct {
	ID           string
	Layer        int
	Connections  [][]uint32 // [Level][arenaOffset] — uint32 for zero-alloc lookups
	ArenaOffset  uint32
	sortedLayers uint32 // full lists pruned in this process, never assumed on snapshot load
	sync.RWMutex
}

// HNSWIndex uses a Hierarchical Navigable Small World graph for candidate
// retrieval. Search also checks the remaining published slots, so the worst
// case is linear in the number of arena slots for a fixed vector dimension.
//
// Insertions ([HNSWIndex.Add]) are serialized by insertMu.
// Searches ([HNSWIndex.Search]) acquire the read lock and may run concurrently.
// Deletions are tombstone-only ([HNSWIndex.MarkDeleted]); the graph structure is
// not modified.
type HNSWIndex struct {
	EntryNodeID     string
	Nodes           map[string]*HNSWNode
	nodesByIdx      []*HNSWNode // direct lookup by ArenaOffset — no map hashing
	MaxLayer        int
	Arena           *VectorArena
	cfg             HNSWConfig
	randFloat64     func() float64
	deletedSet      sync.Map // per-instance tombstone set (arena offset → struct{})
	hasTombstones   atomic.Bool
	legacyBaseLinks bool // strongly connected legacy snapshot; preserve its exact topology until the first insert
	fastReplace     bool // small lazy snapshot, set before the indexer starts
	insertMu        sync.Mutex
	insertVisited   []uint64 // scratch protected by insertMu
	memoMu          sync.Mutex
	memo            map[[32]byte]densePrefix
	sync.RWMutex
}

// visitedPool recycles visited sets to avoid per-search map allocations
var visitedPool = sync.Pool{
	New: func() any {
		return make(map[uint32]struct{}, 128)
	},
}

func acquireVisited() map[uint32]struct{} {
	m := visitedPool.Get().(map[uint32]struct{})
	for k := range m {
		delete(m, k)
	}
	return m
}

func releaseVisited(m map[uint32]struct{}) {
	visitedPool.Put(m)
}

// NewHNSWIndex returns a new HNSW Index Tree with the given config.
func NewHNSWIndex(arena *VectorArena, cfg HNSWConfig) *HNSWIndex {
	return &HNSWIndex{
		Nodes:       make(map[string]*HNSWNode),
		nodesByIdx:  make([]*HNSWNode, 0, 4096),
		MaxLayer:    -1,
		Arena:       arena,
		cfg:         cfg,
		randFloat64: rand.Float64,
	}
}

// normalizeVec returns an L2-normalized copy of v.
func normalizeVec(v []float32) []float32 {
	var mag2 float32
	for _, x := range v {
		mag2 += x * x
	}
	if mag2 == 0 || (mag2 > 0.999 && mag2 < 1.001) {
		return v // already unit-length (or zero)
	}
	inv := float32(1.0 / math.Sqrt(float64(mag2)))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

// randomLevel generates a level for a new node (Geometric Distribution)
func (h *HNSWIndex) randomLevel() int {
	lvl := 0
	for h.randFloat64() < 0.5 {
		lvl++
	}
	return lvl
}

// dist computes cosine distance using SIMD-optimized dot product via vek.
// Vectors MUST be L2-normalized (Arena normalizes on insert).
// For unit vectors: dot product = cosine similarity, so this is cosine distance.
// Lower values = more similar. Identical → 0, orthogonal → 1, opposite → 2.
func dist(v1, v2 []float32) float32 {
	return 1 - vek32.Dot(v1, v2)
}

// distScalar uses four independent accumulators. Its rounding can differ from dist.
func distScalar(v1, v2 []float32) float32 {
	n := len(v1)
	var d0, d1, d2, d3 float32

	i := 0
	for ; i+3 < n; i += 4 {
		d0 += v1[i] * v2[i]
		d1 += v1[i+1] * v2[i+1]
		d2 += v1[i+2] * v2[i+2]
		d3 += v1[i+3] * v2[i+3]
	}
	for ; i < n; i++ {
		d0 += v1[i] * v2[i]
	}
	return 1 - (d0 + d1 + d2 + d3)
}

// nodeByOffset returns node by ArenaOffset via direct slice lookup.
func (h *HNSWIndex) nodeByOffset(offset uint32) *HNSWNode {
	if int(offset) < len(h.nodesByIdx) {
		return h.nodesByIdx[offset]
	}
	return nil
}

// registerNode indexes a node for O(1) lookup by ArenaOffset.
func (h *HNSWIndex) registerNode(node *HNSWNode) {
	idx := int(node.ArenaOffset)
	if idx >= len(h.nodesByIdx) {
		h.nodesByIdx = append(h.nodesByIdx, make([]*HNSWNode, idx+1-len(h.nodesByIdx))...)
	} else { // Publishing into a previously searched hole invalidates every prefix.
		clear(h.memo)
	}
	h.nodesByIdx[idx] = node
}

func (h *HNSWIndex) refreshEntryNodeLocked() {
	var entry *HNSWNode
	for _, node := range h.nodesByIdx {
		if node == nil || h.isDeleted(node.ArenaOffset) {
			continue
		}
		if entry == nil || node.Layer > entry.Layer {
			entry = node
		}
	}
	if entry == nil {
		h.EntryNodeID = ""
		h.MaxLayer = -1
		return
	}
	h.EntryNodeID = entry.ID
	h.MaxLayer = entry.Layer
}

// vecFn abstracts arena access during graph traversal.
type vecFn func(offset uint32) []float32

func (h *HNSWIndex) vecNoLock(offset uint32) []float32 {
	v, _ := h.Arena.getUnsafeNoLock(offset)
	return v
}

// Only reject candidates clearly outside the cutoff. As in completeTopK,
// the slack covers both reduction orders on normalized vectors. Distances
// admitted to either heap always use the original dot product.
func outside768Beam(query, vector []float32, cutoff float32) bool {
	const slack = 1e-6 + 768*2e-7
	return runtime.GOARCH == "arm64" && len(query) == 768 &&
		denseScreenDistance(query, vector) > cutoff+slack
}

// searchLayer finds the closest node to query in a specific layer (greedy)
func (h *HNSWIndex) searchLayer(query []float32, entryPoint *HNSWNode, layer int, getVec vecFn) *HNSWNode {
	curr := entryPoint
	currVec := getVec(curr.ArenaOffset)
	if currVec == nil {
		return curr
	}
	minDist := dist(query, currVec)

	for {
		changed := false
		curr.RLock()
		// Defensive bounds check: under concurrent Clear() the captured hnsw may
		// briefly carry an entry-node pointer whose Layer (and thus
		// len(Connections)) is smaller than the layer we are searching at.
		// Treat that as "no friends here" and let the caller fall through.
		var friends []uint32
		if layer < len(curr.Connections) {
			friends = curr.Connections[layer]
		}
		curr.RUnlock()

		for _, fOffset := range friends {
			friendNode := h.nodeByOffset(fOffset)
			if friendNode == nil {
				continue
			}
			fVec := getVec(friendNode.ArenaOffset)
			if fVec == nil {
				continue
			}
			if outside768Beam(query, fVec, minDist) {
				continue
			}
			d := dist(query, fVec)
			if d < minDist {
				minDist = d
				curr = friendNode
				changed = true
			}
		}

		if !changed {
			break
		}
	}
	return curr
}

const exactScanSlots = 256

// Add inserts a new node to the HNSW graph with M-neighbor connections.
func (h *HNSWIndex) Add(vector []float32, id string, idx uint32) {
	// Only one insertion mutates graph topology at a time. Searches keep the
	// shared index lock while this writer traverses and updates node-local links.
	h.insertMu.Lock()
	defer h.insertMu.Unlock()

	h.RLock()
	existing, exists := h.Nodes[id]
	if exists && !h.isDeleted(existing.ArenaOffset) {
		h.RUnlock()
		return
	}
	h.RUnlock()

	level := h.randomLevel()
	newNode := &HNSWNode{
		ID:          id,
		Layer:       level,
		Connections: make([][]uint32, level+1),
		ArenaOffset: idx,
	}
	h.Lock()
	if h.legacyBaseLinks {
		h.installBaseCycle()
		h.legacyBaseLinks = false
	}
	if existing, exists := h.Nodes[id]; exists {
		if !h.isDeleted(existing.ArenaOffset) {
			h.Unlock()
			return
		}
		delete(h.Nodes, id)
		if h.EntryNodeID == id {
			h.refreshEntryNodeLocked()
		}
	}
	curr := h.Nodes[h.EntryNodeID]
	maxLayer := h.MaxLayer
	if curr == nil && existing != nil {
		// Replacing the last live entry: splice into the tombstoned graph
		// before publishing the replacement as the new live entry.
		curr, maxLayer = existing, existing.Layer
	}
	if curr == nil {
		h.Nodes[id] = newNode
		h.registerNode(newNode)
		h.EntryNodeID = id
		h.MaxLayer = level
		h.Unlock()
		return
	}
	h.Nodes[id] = newNode
	h.registerNode(newNode)
	if h.fastReplace && existing != nil && len(h.nodesByIdx) <= exactScanSlots {
		// Search scans these slots exactly. Splice after the retired node
		// under the exclusive lock so the base cycle survives later growth.
		next := existing.ArenaOffset
		if links := existing.Connections[0]; len(links) != 0 {
			next, links[0] = links[0], idx
		} else {
			existing.Connections[0] = []uint32{idx}
		}
		newNode.Layer = 0
		newNode.Connections = [][]uint32{{next}}
		if h.MaxLayer < 0 {
			h.EntryNodeID, h.MaxLayer = id, 0
		}
		h.Unlock()
		return
	}
	h.Unlock()

	// Arena slots are immutable. Existing graph structure stays registered under
	// the shared lock; node-local locks protect adjacency updates from Search.
	h.RLock()
	h.Arena.mu.RLock()
	getVec := h.vecNoLock
	if curr != nil && getVec(curr.ArenaOffset) != nil {
		for l := maxLayer; l > level; l-- {
			curr = h.searchLayer(vector, curr, l, getVec)
		}

		// Keep dense visitation cheap for normal builds. Fall back to the
		// sparse query path above 128 KiB to bound clearing work per layer.
		var visited []uint64
		if len(h.nodesByIdx) <= 1<<20 {
			words := (len(h.nodesByIdx) + 63) / 64
			if words > len(h.insertVisited) {
				h.insertVisited = append(h.insertVisited, make([]uint64, words-len(h.insertVisited))...)
			}
			visited = h.insertVisited
		}
		startLayer := min(level, maxLayer, len(curr.Connections)-1)
		for l := startLayer; l >= 0; l-- {
			maxConn := h.cfg.M
			if l == 0 {
				maxConn = h.cfg.M0
			}
			neighbors := h.beamSearch(vector, curr, l, h.constructionBreadth(maxConn), getVec, false, visited, nil)
			if len(neighbors) > maxConn {
				neighbors = neighbors[:maxConn]
			}
			if len(neighbors) > 0 {
				h.linkNeighbors(newNode, vector, l, neighbors, maxConn, getVec)
				curr = neighbors[0].node
			}
		}
	}
	h.Arena.mu.RUnlock()
	h.RUnlock()

	// Promote the fully linked node to entry only after construction.
	h.Lock()
	if curr != nil && level > h.MaxLayer {
		h.MaxLayer = level
		h.EntryNodeID = id
	}
	h.Unlock()
}

// linkNeighbors splices the new node into the directed cycle in slot zero of
// each base-layer adjacency list. Replacing anchor -> successor with
// anchor -> new -> successor keeps every node reachable from any layer descent,
// even when every proximity backlink to an outlier is pruned.
func (h *HNSWIndex) linkNeighbors(node *HNSWNode, vector []float32, layer int, neighbors []searchResult, limit int, getVec vecFn) {
	links := make([]uint32, 0, len(neighbors))
	anchorIndex := 0
	if layer == 0 {
		// Prefer a short link on both sides of the splice. If we always pick
		// the nearest predecessor its successor can be far from the new node.
		var successor uint32
		var bestDistance float32
		for i, neighbor := range neighbors {
			next := neighbor.node.ArenaOffset // the old graph may be a singleton
			if old := neighbor.node.Connections[0]; len(old) > 0 {
				next = old[0]
			}
			d := neighbor.d
			if nextVec := getVec(next); nextVec != nil {
				d += dist(vector, nextVec)
			}
			if i == 0 || d < bestDistance {
				bestDistance = d
				anchorIndex = i
				successor = next
			}
		}
		links = append(links, successor)
	}
	for _, neighbor := range neighbors {
		offset := neighbor.node.ArenaOffset
		if len(links) < limit && (layer != 0 || offset != links[0]) {
			links = append(links, offset)
		}
	}
	node.Lock()
	node.Connections[layer] = links
	node.Unlock()

	for i, neighbor := range neighbors {
		other := neighbor.node
		other.Lock()
		old := other.Connections[layer]
		anchor := layer == 0 && i == anchorIndex
		if len(old) == limit && limit > 0 && other.sortedLayers&(uint32(1)<<layer) != 0 &&
			insertSortedLink(other, layer, node.ArenaOffset, anchor, getVec) {
			other.Unlock()
			continue
		}
		if anchor {
			// Readers may still be traversing old after releasing the node lock.
			other.Connections[layer] = append([]uint32{node.ArenaOffset}, old...)
		} else {
			other.Connections[layer] = append(old, node.ArenaOffset)
		}
		if len(other.Connections[layer]) > limit {
			h.pruneConnections(other, layer, limit, getVec)
		}
		other.Unlock()
	}
}

// insertSortedLink merges a single backlink into a previously pruned list.
// Slot zero of the base layer is protected. A splice promotes the new node
// to that slot and competes the displaced successor ahead of equal distances.
func insertSortedLink(node *HNSWNode, layer int, offset uint32, anchor bool, getVec vecFn) bool {
	old := node.Connections[layer]
	first := 0
	if layer == 0 {
		first = 1
	}
	candidate := offset
	if anchor {
		candidate = old[0]
	}
	center, vector := getVec(node.ArenaOffset), getVec(candidate)
	if center == nil || vector == nil {
		return false
	}
	d := dist(center, vector)
	if math.IsNaN(float64(d)) {
		return false
	}
	lo, hi := first, len(old)
	for lo < hi {
		mid := (lo + hi) / 2
		md := dist(center, getVec(old[mid]))
		if md < d || (!anchor && md == d) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == len(old) && !anchor {
		return true
	}
	// Searches may still traverse old after releasing the node lock.
	next := make([]uint32, len(old))
	copy(next, old[:lo])
	if anchor {
		next[0] = offset
	}
	if lo < len(old) {
		next[lo] = candidate
		copy(next[lo+1:], old[lo:])
	}
	node.Connections[layer] = next
	return true
}

// pruneConnections keeps the protected base-layer successor and the closest remaining neighbors.
func (h *HNSWIndex) pruneConnections(node *HNSWNode, layer, maxConn int, getVec vecFn) {
	conns := node.Connections[layer]
	if len(conns) <= maxConn {
		return
	}

	nodeVec := getVec(node.ArenaOffset)
	if nodeVec == nil {
		return
	}

	type scored struct {
		offset uint32
		d      float32
	}
	mask := uint32(1) << layer
	node.sortedLayers &^= mask
	items := make([]scored, 0, len(conns))
	for _, offset := range conns {
		cn := h.nodeByOffset(offset)
		if cn == nil {
			continue
		}
		cnVec := getVec(cn.ArenaOffset)
		if cnVec == nil {
			continue
		}
		d := dist(nodeVec, cnVec)
		if math.IsNaN(float64(d)) {
			mask = 0
		}
		items = append(items, scored{offset, d})
	}

	if len(items) <= maxConn {
		newConns := make([]uint32, len(items))
		for i, s := range items {
			newConns[i] = s.offset
		}
		node.Connections[layer] = newConns
		return
	}

	// Insertion sort — optimal for small N (M=16..33)
	first := 0
	if layer == 0 {
		first = 1
	}
	for i := first + 1; i < len(items); i++ {
		key := items[i]
		j := i - 1
		for j >= first && items[j].d > key.d {
			items[j+1] = items[j]
			j--
		}
		items[j+1] = key
	}

	newConns := make([]uint32, maxConn)
	for i := 0; i < maxConn; i++ {
		newConns[i] = items[i].offset
	}
	node.Connections[layer] = newConns
	node.sortedLayers |= mask
}

// searchLayerTopK performs beam search at the given layer using heap-based
// candidate/result management with pooled visited maps.
func (h *HNSWIndex) searchLayerTopK(query []float32, entry *HNSWNode, layer, ef int, getVec vecFn, liveOnly bool) []searchResult {
	return h.beamSearch(query, entry, layer, ef, getVec, liveOnly, nil, nil)
}

func (h *HNSWIndex) beamSearch(query []float32, entry *HNSWNode, layer, ef int, getVec vecFn, liveOnly bool, bits []uint64, visited map[uint32]struct{}) []searchResult {
	if ef <= 0 {
		return nil
	}
	if bits == nil {
		if visited == nil {
			visited = acquireVisited()
			defer releaseVisited(visited)
		}
		visited[entry.ArenaOffset] = struct{}{}
	} else {
		clear(bits)
		bits[entry.ArenaOffset/64] = 1 << (entry.ArenaOffset % 64)
	}

	entryVec := getVec(entry.ArenaOffset)
	if entryVec == nil {
		return nil
	}
	entryDist := dist(query, entryVec)

	candidates := srMinHeap{{entry, entryDist}}
	results := srMaxHeap{}
	if !liveOnly || !h.isDeleted(entry.ArenaOffset) {
		results.Push(searchResult{entry, entryDist})
	}

	for candidates.Len() > 0 {
		best := candidates.Pop()

		if results.Len() >= ef && best.d > results.Peek().d {
			break
		}

		best.node.RLock()
		var friends []uint32
		if layer < len(best.node.Connections) {
			friends = best.node.Connections[layer]
		}
		best.node.RUnlock()

		for _, fOffset := range friends {
			if bits != nil {
				word, mask := fOffset/64, uint64(1)<<(fOffset%64)
				if int(word) >= len(bits) || bits[word]&mask != 0 {
					continue
				}
				bits[word] |= mask
			} else {
				if _, seen := visited[fOffset]; seen {
					continue
				}
				visited[fOffset] = struct{}{}
			}
			fNode := h.nodeByOffset(fOffset)
			if fNode == nil {
				continue
			}
			fVec := getVec(fNode.ArenaOffset)
			if fVec == nil {
				continue
			}
			if results.Len() >= ef && outside768Beam(query, fVec, results.Peek().d) {
				continue
			}
			fDist := dist(query, fVec)

			competitive := results.Len() < ef || fDist < results.Peek().d
			if !competitive {
				continue
			}
			// Tombstones can be the only path between live nodes, but must
			// never displace a live match from the bounded result heap.
			candidates.Push(searchResult{fNode, fDist})
			if !liveOnly || !h.isDeleted(fOffset) {
				if results.Len() < ef {
					results.Push(searchResult{fNode, fDist})
				} else {
					results.Replace(searchResult{fNode, fDist})
				}
			}
		}
	}

	out := make([]searchResult, results.Len())
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = results.Pop()
	}
	return out
}

// MarkDeleted marks an arena offset as deleted (tombstone).
// Search will skip deleted records. Thread-safe.
func (h *HNSWIndex) MarkDeleted(arenaOffset uint32) {
	h.deletedSet.Store(arenaOffset, struct{}{})
	h.hasTombstones.Store(true)
}

// isDeleted checks if an arena offset is tombstoned.
func (h *HNSWIndex) isDeleted(arenaOffset uint32) bool {
	_, ok := h.deletedSet.Load(arenaOffset)
	return ok
}

// A concentration of mass on a few coordinates creates a blind spot in
// mixed graphs: dense nodes prune links to these directions, and a beam
// can stop before it follows the base cycle to them. For unit q, ||q||₁²
// estimates effective support. The choice of scoring method must not depend
// on how many arena pages (including holes and tombstones) are in use.
func (h *HNSWIndex) concentratedQuery(q []float32) bool {
	if len(q) != h.Arena.dim {
		return false
	}
	var mass float32
	for _, v := range q {
		mass += float32(math.Abs(float64(v)))
		if mass*mass*16 > float32(len(q)) {
			return false
		}
	}
	return mass > 0
}

// A prior exact top k stays sufficient for an immutable prefix while its
// winners are live. Deleting any other row cannot improve its rank. The
// index read lock excludes hole publication and protects the prefix length.
type densePrefix struct {
	end int
	top []searchResult
}

func denseKey(q []float32, k int) [32]byte {
	buf := make([]byte, 0, 4*len(q)+1)
	buf = append(buf, byte(k))
	for _, v := range q {
		buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(v))
	}
	return sha256.Sum256(buf)
}

func (h *HNSWIndex) denseTopK(q []float32, k, ef int, curr *HNSWNode) []searchResult {
	// On small graphs the exact pass is cheaper than traversing a beam
	// first. Count physical slots, including gaps and replaced vectors.
	if len(h.nodesByIdx) <= exactScanSlots {
		return h.completeTopK(q, k, nil, &denseScan{})
	}

	var key [32]byte
	var prev densePrefix
	cache := len(h.nodesByIdx) >= 2048 && k <= 16
	if cache {
		key = denseKey(q, k)
		h.memoMu.Lock()
		prev = h.memo[key]
		h.memoMu.Unlock()
		for _, sr := range prev.top {
			if h.isDeleted(sr.node.ArenaOffset) {
				prev = densePrefix{}
				break
			}
		}
		if prev.end == len(h.nodesByIdx) {
			return prev.top
		}
	}

	scan := denseScan{start: prev.end}
	seeds := prev.top
	if prev.end == 0 {
		getVec := h.vecNoLock
		for l := h.MaxLayer; l > 0; l-- {
			curr = h.searchLayer(q, curr, l, getVec)
		}
		if h.Arena.useBounds() || h.Arena.useGroups() {
			scan.seen = acquireVisited()
			defer releaseVisited(scan.seen)
		} else {
			scan.bits = make([]uint64, (len(h.nodesByIdx)+63)/64)
		}
		seeds = h.beamSearch(q, curr, 0, max(k, ef), getVec, h.hasTombstones.Load(), scan.bits, scan.seen)
	}
	top := h.completeTopK(q, k, seeds, &scan)
	if cache {
		h.memoMu.Lock()
		if h.memo == nil {
			h.memo = make(map[[32]byte]densePrefix)
		}
		// Bound both the number of digests and retained top-k slices per index.
		if _, exists := h.memo[key]; !exists && len(h.memo) >= 512 {
			clear(h.memo)
		}
		h.memo[key] = densePrefix{len(h.nodesByIdx), top}
		h.memoMu.Unlock()
	}
	return top
}

type denseScan struct {
	start int
	bits  []uint64
	seen  map[uint32]struct{}
}

// completeTopK checks published slots not scored by the base-layer beam.
// Its sorted candidates contain the best k live visited rows (ef >= k).
// A pending arena row is merged by the DB. No second copy of the vectors.
func (h *HNSWIndex) completeTopK(query []float32, k int, seeds []searchResult, scan *denseScan) []searchResult {
	var best srMaxHeap
	for _, sr := range seeds[:min(k, len(seeds))] {
		best.Push(sr)
	}
	// Unit vectors bound the sum of absolute products by one. Allow for
	// both float32 reduction orders and the arena normalization tolerance.
	slack := float32(1e-6) + float32(len(query))*2e-7
	pivot := 0
	var rest float64
	var tail float32
	if scan == nil {
		// Concentrated query. Bound the omitted dot product by the norm
		// of the remaining query coordinates (Cauchy-Schwarz).
		for i, x := range query {
			if math.Abs(float64(x)) > math.Abs(float64(query[pivot])) {
				pivot = i
			}
		}
		for i, x := range query {
			if i != pivot {
				rest += float64(x) * float64(x)
			}
		}
		tail = float32(math.Sqrt(rest)) + slack
	}
	deleted := h.hasTombstones.Load()
	start := 0
	var offsets []uint32
	var q2 float64
	var bits []uint64
	var seen map[uint32]struct{}
	if scan != nil {
		bits, seen = scan.bits, scan.seen
		start = scan.start
		if h.Arena.useBounds() {
			q2 = normSquared(query)
		} else if start == 0 && len(best) == k && h.Arena.useGroups() {
			offsets = h.Arena.groupCandidates(query, best.Peek().d+slack, len(h.nodesByIdx))
		}
	}
	limit := len(h.nodesByIdx)
	if offsets != nil {
		limit = len(offsets)
	}
	for start < limit {
		end := limit
		if q2 > 0 {
			if start%ballSize == 0 && end-start >= ballSize && len(best) == k {
				if skip := h.Arena.skipSpan(query, q2, start, end, best.Peek().d+slack); skip > 0 {
					start += skip
					continue
				}
			}
			end = min(end, start+ballSize-start%ballSize)
		}
		for j := start; j < end; j++ {
			i := j
			if offsets != nil {
				i = int(offsets[j])
			}
			node := h.nodesByIdx[i]
			if bits != nil && bits[i/64]&(1<<(i%64)) != 0 {
				continue
			}
			if seen != nil {
				if _, ok := seen[uint32(i)]; ok {
					continue
				}
			}
			if node == nil {
				continue
			}
			if deleted && h.isDeleted(uint32(i)) {
				continue
			}
			v := h.vecNoLock(uint32(i))
			if v == nil {
				continue
			}
			var d float32
			if scan == nil {
				d = 1 - query[pivot]*v[pivot]
				if rest != 0 {
					if len(best) == k && d-tail > best.Peek().d {
						continue
					}
					d = dist(query, v)
				}
			} else {
				// On arm64 vek uses a serial reduction. Only the rejection
				// filter may use a different reduction order.
				if runtime.GOARCH == "arm64" && len(best) == k && denseScreenDistance(query, v) > best.Peek().d+slack {
					continue
				}
				d = dist(query, v)
			}
			if len(best) < k {
				best.Push(searchResult{node, d})
			} else if d < best.Peek().d {
				best.Replace(searchResult{node, d})
			}
		}
		start = end
	}
	out := make([]searchResult, len(best))
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = best.Pop()
	}
	return out
}

// Search finds and returns the k closest nodes to the query vector.
//
// Locking: Search holds the shared index and arena locks for traversal. Add
// serializes insertions separately, builds links under the same shared locks,
// and takes the exclusive index lock only to remove or publish a node.
func (h *HNSWIndex) Search(query []float32, k int) []VectroRecord {
	if len(query) == 0 || k <= 0 {
		return nil
	}
	// Normalize query so dot-product distance works correctly.
	normQ := normalizeVec(query)

	h.RLock()
	defer h.RUnlock()
	h.Arena.mu.RLock()
	defer h.Arena.mu.RUnlock()

	entryID := h.EntryNodeID

	if entryID == "" || len(query) != h.Arena.dim {
		return nil
	}

	efSearch := k * h.cfg.EfSearchMult
	if efSearch < h.cfg.EfSearchMin {
		efSearch = h.cfg.EfSearchMin
	}

	curr := h.Nodes[entryID]
	if curr == nil {
		return nil
	}
	var topResults []searchResult
	if h.concentratedQuery(normQ) {
		topResults = h.completeTopK(normQ, k, nil, nil)
	} else {
		topResults = h.denseTopK(normQ, k, efSearch, curr)
	}

	records := make([]VectroRecord, 0, min(k, len(topResults)))
	for _, sr := range topResults {
		if h.isDeleted(sr.node.ArenaOffset) {
			continue // Skip tombstoned records
		}
		records = append(records, VectroRecord{
			ID:    sr.node.ID,
			Score: 1 - sr.d,
			Data:  json.RawMessage("{}"),
		})
		if len(records) == k {
			break
		}
	}
	return records
}
