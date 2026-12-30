package store

import (
	"fmt"
	"math"
	"slices"
	"sync"
	"unsafe"
)

// PageSizeBytes is the size of each arena page in bytes (4 MB).
const PageSizeBytes = 4 * 1024 * 1024 // 4MB

// VectorArena is a paged memory pool for storing fixed-dimension float32 vectors.
//
// Vectors are stored contiguously within 4 MB pages. Each page holds
// PageSizeBytes / (dim * 4) vectors. This layout keeps hot vectors cache-local
// and avoids per-vector heap allocations.
//
// All vectors are L2-normalized on insertion so that dot-product distance is
// equivalent to cosine distance, which is required by the HNSW index.
type VectorArena struct {
	mu sync.RWMutex

	dim   int
	pages [][]byte

	// Metadata to trace position
	currentPageIdx int
	currentVecIdx  int
	vectorsPerPage int
	totalVectors   uint32
	balls          [][]arenaBall
	compactBlocks  int
	groupsOnce     sync.Once
	groups         map[uint16]*vectorGroup
	grouped        int
}

// NewVectorArena creates a VectorArena for vectors of the given dimension.
// No pages are allocated until the first [VectorArena.Add] call.
func NewVectorArena(dim int) *VectorArena {

	vecSizeBytes := dim * 4 // 4bytes per float32
	count := PageSizeBytes / vecSizeBytes

	return &VectorArena{

		dim:            dim,
		pages:          make([][]byte, 0),
		currentPageIdx: 0,
		currentVecIdx:  0,
		totalVectors:   0,
		vectorsPerPage: count,
	}
}

// Add L2-normalizes vector in-place, stores it in the arena, and returns its
// global index. The index is stable and used by [HNSWIndex] as ArenaOffset.
// Returns an error if the vector length does not match the arena dimension or
// if the vector contains NaN/Inf values.
func (a *VectorArena) Add(vector []float32) (uint32, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if len(vector) != a.dim {
		return 0, fmt.Errorf("vector dimension mismatch expected %d got %d", a.dim, len(vector))
	}

	var mag2 float64
	for _, v := range vector {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return 0, fmt.Errorf("vector contains NaN or Inf values")
		}
		mag2 += float64(v) * float64(v)
	}

	// L2-normalize so dot product == cosine similarity (required by HNSW dist).
	// Skip when the input is already unit length within float32 epsilon: a
	// second normalization would produce slightly different bits, which breaks
	// bit-exact WAL recovery comparisons (the WAL stores the post-normalize
	// vector, so replay re-feeds an already-unit vector through this path).
	if mag2 > 0 && math.Abs(mag2-1.0) > 1e-6 {
		invNorm := float32(1.0 / math.Sqrt(mag2))
		for i := range vector {
			vector[i] *= invNorm
		}
	}

	if a.currentVecIdx >= a.vectorsPerPage || len(a.pages) == 0 {
		// Allocate a new page
		newPage := make([]byte, a.dim*4*a.vectorsPerPage) // dim * 4bytes * vectorsPerPage
		a.pages = append(a.pages, newPage)

		if len(a.pages) > 1 {
			a.currentPageIdx++
		}
		a.currentVecIdx = 0
	}

	// 1. Calculate offset in bytes
	// (index * dim * 4bytes)
	offset := a.currentVecIdx * a.dim * 4

	// 2. Ensure we are writing to the LATEST page
	// Using len(a.pages)-1 is safer than trusting currentPageIdx if sync gets weird
	targetPage := a.pages[len(a.pages)-1]
	destination := targetPage[offset : offset+(a.dim*4)]

	// 3. Unsafe Copy
	// Note: This relies on architecture being Little Endian (Standard on x86/ARM)
	srcPtr := unsafe.Pointer(&vector[0])
	srcBytes := unsafe.Slice((*byte)(srcPtr), len(vector)*4)

	copy(destination, srcBytes)

	// 4. Calculate Global ID
	// Logic: (Completed Pages * Size) + Current Index
	globalId := uint32((len(a.pages)-1)*a.vectorsPerPage + a.currentVecIdx)

	a.currentVecIdx++
	a.totalVectors++
	if a.totalVectors%ballSize == 0 {
		a.finishBlock(int(a.totalVectors))
	}
	if a.groups != nil {
		if a.useBounds() {
			// The contiguous path takes precedence. Drop the entire index
			// under the exclusive lock, so a later rebuild includes every append.
			a.groups, a.grouped = nil, 0
			a.groupsOnce = sync.Once{}
		} else {
			a.groupVector(globalId, vector)
		}
	}

	return globalId, nil
}

// Get returns a copy of the vector at the given global index.
// Returns an error if index is out of range.
func (a *VectorArena) Get(index uint32) ([]float32, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()

	// 1. Calculate page and offset
	if index >= a.totalVectors {
		return nil, fmt.Errorf("index out of bounds")
	}

	pageIdx := int(index) / a.vectorsPerPage
	vecIdxInPage := int(index) % a.vectorsPerPage

	// 2. Calculate byte offset within the page
	offset := vecIdxInPage * a.dim * 4
	rawbytes := a.pages[pageIdx][offset : offset+(a.dim*4)]

	// 3. Convert bytes to []float32 (Zero copy view)
	// For safety making a copy now

	out := make([]float32, a.dim)

	ptr := unsafe.Pointer(&rawbytes[0])
	srcFloats := unsafe.Slice((*float32)(ptr), a.dim)

	// Convert bytes back to float32 slice
	copy(out, srcFloats)

	return out, nil
}

// GetUnsafe returns a zero-copy slice into the arena page.
// The caller MUST hold db.mu.RLock (or write lock) for the lifetime of the
// returned slice — the backing memory belongs to the arena.
func (a *VectorArena) GetUnsafe(index uint32) ([]float32, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.getUnsafeNoLock(index)
}

// getUnsafeNoLock returns a zero-copy arena slot while the caller holds a.mu.
func (a *VectorArena) getUnsafeNoLock(index uint32) ([]float32, error) {
	if index >= a.totalVectors {
		return nil, fmt.Errorf("index out of bounds")
	}
	pageIdx := int(index) / a.vectorsPerPage
	vecIdxInPage := int(index) % a.vectorsPerPage
	offset := vecIdxInPage * a.dim * 4
	rawbytes := a.pages[pageIdx][offset : offset+(a.dim*4)]
	return unsafe.Slice((*float32)(unsafe.Pointer(&rawbytes[0])), a.dim), nil
}

// GetNoLock returns a copy of the vector at index. The name is historical: it
// originally returned a zero-copy view assuming the caller held a mutually
// exclusive lock against arena.Add, but that invariant did not hold — HNSW.Add
// takes only the HNSW lock, while concurrent db.Insert callers take arena.mu
// and append pages without coordinating with HNSW. The race detector flagged
// this as a write-vs-read on page bytes (arena.go:109 vs vek32.Dot reads).
// Now we acquire arena.mu.RLock and copy the slot bytes, so callers can hold
// the result safely with no further synchronization.
func (a *VectorArena) GetNoLock(index uint32) []float32 {
	a.mu.RLock()
	defer a.mu.RUnlock()
	pageIdx := int(index) / a.vectorsPerPage
	vecIdxInPage := int(index) % a.vectorsPerPage
	// Defensive bounds check: if the arena was swapped out from under us
	// (e.g. Clear() during a Raft snapshot restore) a stale idx would index
	// past a.pages and panic. Returning nil lets HNSW callsites skip the
	// stale node — they already tolerate nil from nodeByOffset.
	if pageIdx < 0 || pageIdx >= len(a.pages) {
		return nil
	}
	page := a.pages[pageIdx]
	offset := vecIdxInPage * a.dim * 4
	if offset < 0 || offset+(a.dim*4) > len(page) {
		return nil
	}
	out := make([]float32, a.dim)
	src := unsafe.Slice((*float32)(unsafe.Pointer(&page[offset])), a.dim)
	copy(out, src)
	return out
}

// Returns the total number of vectors stored
func (a *VectorArena) Size() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return int(a.totalVectors)
}

// Each complete span of 64*2^level immutable slots is enclosed in a ball
// centred at its first vector. Including pending/deleted slots only loosens
// the bound. Replay rebuilds these summaries without changing the snapshot.
const ballSize = 64

type arenaBall struct{ radius, maxNorm2 float64 }

func squaredDistance(x, y []float32) float64 {
	var sum float64
	for i, v := range x {
		d := float64(v) - float64(y[i])
		sum += d * d
	}
	return sum
}

func normSquared(x []float32) float64 {
	var sum float64
	for _, v := range x {
		sum += float64(v) * float64(v)
	}
	return sum
}

// Called under a.mu. Radius >= 1 marks a loose span, never used to reject.
func (a *VectorArena) finishBlock(end int) {
	center, _ := a.getUnsafeNoLock(uint32(end - ballSize))
	var b arenaBall
	for i := end - ballSize; i < end; i++ {
		v, _ := a.getUnsafeNoLock(uint32(i))
		b.radius = max(b.radius, math.Sqrt(squaredDistance(center, v)))
		if b.radius >= 1 {
			break
		}
		b.maxNorm2 = max(b.maxNorm2, normSquared(v))
	}
	if b.radius < 1 {
		a.compactBlocks++
	}
	for level, width := 0, ballSize; ; level, width = level+1, width*2 {
		if level == len(a.balls) {
			a.balls = append(a.balls, nil)
		}
		a.balls[level] = append(a.balls[level], b)
		row := a.balls[level]
		if len(row)%2 != 0 {
			return
		}
		left := row[len(row)-2]
		if left.radius >= 1 || b.radius >= 1 {
			b.radius = 1
			continue
		}
		next, _ := a.getUnsafeNoLock(uint32(end - 2*width))
		b.radius = max(left.radius, math.Sqrt(squaredDistance(next, center))+b.radius)
		b.maxNorm2 = max(left.maxNorm2, b.maxNorm2)
		center = next
	}
}

// A few isolated tight blocks cannot repay sparse visitation on a mostly
// unstructured collection. This choice affects work only, never ranking.
func (a *VectorArena) useBounds() bool {
	return a.compactBlocks > 0 && a.compactBlocks*2 >= len(a.balls[0])
}

// Return the largest aligned span that cannot improve the kth distance.
// 1-q·v <= kth implies ||q-v||² <= ||q||²+||v||²-2+2*kth.
// The caller pads kth for float32 dot-product rounding. Use float64 for
// geometry and leave a further margin for rounding in the triangle bound.
func (a *VectorArena) skipSpan(q []float32, q2 float64, start, end int, kth float32) int {
	if a.balls[0][start/ballSize].radius >= 1 {
		return 0
	}
	center, _ := a.getUnsafeNoLock(uint32(start))
	distance := math.Sqrt(squaredDistance(q, center))
	skip := 0
	for level, width := 0, ballSize; width <= end-start && start%width == 0; level, width = level+1, width*2 {
		b := a.balls[level][start/width]
		gap := distance - b.radius
		if !(b.radius < 1 && gap > 0 && gap*gap > q2+b.maxNorm2-2+2*float64(kth)+1e-8) {
			break
		}
		skip = width
	}
	return skip
}

// Twelve fixed signed projections partition directions without training
// or insertion-order-dependent centroids. A hash collision only widens
// the box. Never discard a group just because its key differs from q.
func directionKey(v []float32) uint16 {
	var p [12]float64
	for i, x := range v {
		if i/len(p)%2 == 0 {
			p[i%len(p)] += float64(x)
		} else {
			p[i%len(p)] -= float64(x)
		}
	}
	var key uint16
	for i, x := range p {
		if x > 0 {
			key |= 1 << i
		}
	}
	return key
}

const minGroupSize = 32

type vectorGroup struct {
	offsets   []uint32
	low, high []float32
	maxNorm2  float64
	loose     bool
}

func (g *vectorGroup) include(v []float32) {
	for i, x := range v {
		g.low[i] = min(g.low[i], x)
		g.high[i] = max(g.high[i], x)
	}
	g.maxNorm2 = max(g.maxNorm2, normSquared(v))
}

// Under a.mu. Defer allocation of coordinate bounds until the group
// can amortize their cost. A box diagonal never shrinks on append.
func (a *VectorArena) groupVector(off uint32, v []float32) {
	key := directionKey(v)
	g := a.groups[key]
	if g == nil {
		g = &vectorGroup{}
		a.groups[key] = g
	}
	g.offsets = append(g.offsets, off)
	if g.loose {
		return
	}
	switch n := len(g.offsets); {
	case n < minGroupSize:
		return
	case n == minGroupSize:
		g.low = append([]float32(nil), v...)
		g.high = append([]float32(nil), v...)
		for _, id := range g.offsets {
			x, _ := a.getUnsafeNoLock(id)
			g.include(x)
		}
		a.grouped += n
	default:
		g.include(v)
		a.grouped++
	}
	if squaredDistance(g.low, g.high) >= 4 {
		a.grouped -= len(g.offsets)
		*g = vectorGroup{offsets: g.offsets, loose: true}
	}
}

// Readers hold a.mu.RLock throughout search. Publish the complete index
// once to concurrent readers. Writers cannot append or reset it meanwhile.
func (a *VectorArena) ensureGroups() {
	a.groupsOnce.Do(func() {
		a.groups = make(map[uint16]*vectorGroup)
		for i := uint32(0); i < a.totalVectors; i++ {
			v, _ := a.getUnsafeNoLock(i)
			a.groupVector(i, v)
		}
	})
}

func (a *VectorArena) useGroups() bool {
	if a.totalVectors < 2048 || a.useBounds() {
		return false
	}
	a.ensureGroups()
	return a.grouped*2 >= int(a.totalVectors)
}

// The closest point in the box lower-bounds the distance to every
// member. Only exclude boxes outside the padded kth distance. Small
// and loose groups always participate. nil requests a sequential scan.
func (a *VectorArena) groupCandidates(q []float32, kth float32, end int) []uint32 {
	limit := normSquared(q) - 2 + 2*float64(kth) + 1e-8
	var keep [][]uint32
	count := 0
	for _, g := range a.groups {
		if g.low != nil {
			var lower float64
			for i, x := range q {
				d := float64(x) - float64(min(max(x, g.low[i]), g.high[i]))
				lower += d * d
			}
			if lower > limit+g.maxNorm2 {
				continue
			}
		}
		count += len(g.offsets)
		if count > end/2 {
			return nil
		}
		keep = append(keep, g.offsets)
	}
	// Screen survivors against the initial padded cutoff. It can only
	// tighten as the heap improves. Sort just the contenders to preserve
	// scan tie order. A non-nil empty slice means every group was rejected.
	offsets := make([]uint32, 0)
	for _, ids := range keep {
		for _, id := range ids {
			if int(id) >= end {
				break
			} // unpublished arena tail
			v, _ := a.getUnsafeNoLock(id)
			if denseScreenDistance(q, v) > kth {
				continue
			}
			offsets = append(offsets, id)
		}
	}
	slices.Sort(offsets)
	return offsets
}
