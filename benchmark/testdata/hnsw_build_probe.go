// Build only via go test -overlay as an internal/store test. See project_build.py.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"
)

func TestBuildProbe(t *testing.T) {
	dim, err := strconv.Atoi(os.Getenv("BUILD_DIM"))
	if err != nil {
		t.Fatal(err)
	}
	seed, err := strconv.ParseInt(os.Getenv("BUILD_SEED"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	wal, err := os.Open(os.Getenv("BUILD_WAL"))
	if err != nil {
		t.Fatal(err)
	}
	defer wal.Close()
	info, err := wal.Stat()
	if err != nil {
		t.Fatal(err)
	}
	arena := NewVectorArena(dim)
	var ids []string
	err = WalkWALStrict(context.Background(), wal, dim, info.Size(), func(op byte, row SnapshotRecord) error {
		if op != OpInsert {
			return fmt.Errorf("expected insert")
		}
		ids = append(ids, row.ID)
		_, err := arena.Add(row.Vector)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHNSWIndex(arena, DefaultHNSWConfig())
	h.randFloat64 = rand.New(rand.NewSource(seed)).Float64
	barrier := func() {
		if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	fmt.Println("ready")
	barrier()
	reverse := os.Getenv("BUILD_ORDER") == "reverse"
	start := time.Now()
	for j := range ids {
		i := j
		if reverse {
			i = len(ids) - 1 - j
		}
		id := ids[i]
		h.Add(arena.GetNoLock(uint32(i)), id, uint32(i))
	}
	fmt.Printf("built %.3f\n", float64(time.Since(start))/float64(time.Millisecond))
	barrier()
	if len(h.Nodes) != len(ids) || !h.hasBaseCycle(h.Nodes[h.EntryNodeID], len(ids)) {
		t.Fatal("incomplete graph")
	}
	if os.Getenv("BUILD_QUALITY") != "" {
		measureMixed(t, h, ids, barrier)
		return
	}
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	for _, node := range h.nodesByIdx[:len(ids)] {
		if node == nil {
			t.Fatal("missing node")
		}
		if err := enc.Encode(node); err != nil {
			t.Fatal(err)
		}
	}
	hits := 0
	for i, id := range ids[:256] {
		for _, match := range h.Search(arena.GetNoLock(uint32(i)), 5) {
			if match.ID == id {
				hits++
				break
			}
		}
	}
	fmt.Printf("result %d %s %d %x %d\n", len(ids), h.EntryNodeID, h.MaxLayer, hash.Sum(nil), hits)
}

func measureMixed(t *testing.T, h *HNSWIndex, ids []string, barrier func()) {
	// Count dense-to-basis edges separately from the protected cycle.
	cycle, links, upper := 0, 0, 0
	digest := sha256.New()
	encoder := json.NewEncoder(digest)
	for i, node := range h.nodesByIdx {
		if err := encoder.Encode(node); err != nil {
			t.Fatal(err)
		}
		if i < 256 {
			continue
		}
		for level, neighbors := range node.Connections {
			for j, target := range neighbors {
				if target >= 256 {
					continue
				}
				switch {
				case level > 0:
					upper++
				case j == 0:
					cycle++
				default:
					links++
				}
			}
		}
	}
	fmt.Printf("graph %x %d %d %d %d\n", digest.Sum(nil), cycle, links, upper, len(ids))
	rng := rand.New(rand.NewSource(314159))
	for _, kind := range []string{"basis", "near", "dense_self", "held_out"} {
		queries := make([][]float32, 256)
		var truth [256][5]float32
		var nearest [256]float32
		for i := range queries {
			q := make([]float32, 256)
			switch kind {
			case "basis":
				q[i] = 1
			case "near":
				for j := range q {
					q[j] = float32(rng.NormFloat64()) * 0.005
				}
				q[i] += 1
			case "dense_self":
				// Use the same records even as the scale run adds more vectors.
				copy(q, h.vecNoLock(uint32(min(len(ids), 16384)-1-i)))
			case "held_out":
				for j := range q {
					q[j] = float32(rng.NormFloat64())
				}
			}
			q = normalizeVec(q)
			queries[i] = q
			// Independent exhaustive top five. Compare distances to allow ties.
			best := &truth[i]
			for j := range best {
				best[j] = 3
			}
			for offset := range ids {
				d := dist(q, h.vecNoLock(uint32(offset)))
				if d >= best[4] {
					continue
				}
				j := 4
				for j > 0 && d < best[j-1] {
					best[j] = best[j-1]
					j--
				}
				best[j] = d
			}
			nearest[i] = best[0]
		}
		var answers [256][]VectroRecord
		runtime.GC()
		fmt.Println("ready", kind)
		barrier()
		start := time.Now()
		for i, q := range queries {
			answers[i] = h.Search(q, 5)
		}
		fmt.Println("done", time.Since(start).Microseconds())
		barrier()
		top, hits := 0, 0
		for i, rows := range answers {
			if len(rows) != 5 {
				t.Fatal(len(rows))
			}
			seen := map[string]bool{}
			for j, row := range rows {
				if seen[row.ID] || j > 0 && row.Score > rows[j-1].Score {
					t.Fatal("invalid rank")
				}
				seen[row.ID] = true
				d := dist(queries[i], h.vecNoLock(h.Nodes[row.ID].ArenaOffset))
				if j == 0 && d == truth[i][0] {
					top++
				}
				for pos, want := range truth[i] {
					if d == want {
						hits++
						truth[i][pos] = -1
						break
					}
				}
			}
		}
		var rr float64
		for i, q := range queries {
			for j, row := range h.Search(q, 10) {
				if dist(q, h.vecNoLock(h.Nodes[row.ID].ArenaOffset)) == nearest[i] {
					rr += 1 / float64(j+1)
					break
				}
			}
		}
		fmt.Println("hits", top, hits, rr/float64(len(queries)))
	}
}
