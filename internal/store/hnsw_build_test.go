package store

import (
	"bytes"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"testing"
)

// Forget every sorted hint on the reference side. It must take the original
// stable full prune even for identical vectors and base-cycle splices.
func TestHNSWBuildMatchesFullPrune(t *testing.T) {
	for _, limit := range []int{1, 2, 4, 32} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			cfg := DefaultHNSWConfig()
			cfg.M0 = limit
			arena := NewVectorArena(4)
			fast, full := NewHNSWIndex(arena, cfg), NewHNSWIndex(arena, cfg)
			fast.randFloat64 = rand.New(rand.NewSource(7)).Float64
			full.randFloat64 = rand.New(rand.NewSource(7)).Float64
			rng := rand.New(rand.NewSource(43))
			for i := range 256 {
				v := []float32{1, 0, 0, 0}
				if i%3 != 0 {
					for j := range v {
						v[j] = float32(rng.Intn(3) - 1)
					}
				}
				offset, err := arena.Add(v)
				if err != nil {
					t.Fatal(err)
				}
				id := fmt.Sprint(i % 193)
				if prev := fast.Nodes[id]; prev != nil {
					fast.MarkDeleted(prev.ArenaOffset)
					full.MarkDeleted(prev.ArenaOffset)
				}
				for _, node := range full.nodesByIdx {
					node.sortedLayers = 0
				}
				fast.Add(v, id, offset)
				full.Add(v, id, offset)
				if fast.EntryNodeID != full.EntryNodeID || fast.MaxLayer != full.MaxLayer {
					t.Fatalf("entry diverged at insert %d", i)
				}
				for j, node := range fast.nodesByIdx {
					if !reflect.DeepEqual(node.Connections, full.nodesByIdx[j].Connections) {
						t.Fatalf("links diverged after insert %d at node %d", i, j)
					}
				}
			}
			assertBaseCycle(t, fast, 256, limit)
		})
	}
}

func TestReplayMetadataLocations(t *testing.T) {
	ds, err := NewDiskStore(filepath.Join(t.TempDir(), "meta.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer ds.Close()
	w := ds.replayWriter()
	var offset int64
	for _, size := range []int{3, 65534, 90000, 5} {
		data := bytes.Repeat([]byte{byte(size)}, size)
		loc, err := ds.appendMetadata(w, data)
		if err != nil || loc.Offset != offset || int(loc.Length) != size {
			t.Fatalf("offset %d: %+v %v", offset, loc, err)
		}
		offset += int64(size)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	loc, err := ds.Write([]byte("next"))
	if err != nil || loc.Offset != offset {
		t.Fatalf("first live append: %+v %v", loc, err)
	}
	last, err := ds.Read(FileLocation{Offset: offset - 5, Length: 5})
	if err != nil || !bytes.Equal(last, bytes.Repeat([]byte{5}, 5)) {
		t.Fatalf("last buffered record: %q %v", last, err)
	}
}
