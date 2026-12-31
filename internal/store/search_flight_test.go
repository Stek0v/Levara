package store

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"
	"testing/synctest"
)

func TestCollectionSearchFlightTail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const dim = 65
		cm := new(CollectionManager)
		arena := NewVectorArena(dim)
		db := &Levara{dim: dim, hnsw: NewHNSWIndex(arena, DefaultHNSWConfig())}
		vector := make([]float32, dim)
		vector[dim-1] = -1
		db.pendingVecs = []pendingItem{{id: "other", vector: vector}}

		// Hold an existing flight under the original byte encoding. The
		// last coordinate alone distinguishes the two search requests.
		h := sha256.New()
		h.Write([]byte("v1\x00docs"))
		if err := binary.Write(h, binary.LittleEndian, uint64(1)); err != nil {
			t.Fatal(err)
		}
		query := make([]float32, dim)
		query[dim-1] = 1
		idx, err := arena.Add(query)
		if err != nil {
			t.Fatal(err)
		}
		db.hnsw.Add(query, "indexed", idx)
		if err := binary.Write(h, binary.LittleEndian, query); err != nil {
			t.Fatal(err)
		}
		release := make(chan struct{})
		original := []VectroRecord{{ID: "joined", Data: []byte("{}")}}
		done := cm.searchGroup.DoChan(string(h.Sum(nil)), func() (any, error) {
			<-release
			return original, nil
		})
		type result struct {
			records []VectroRecord
			err     error
		}
		search := func(v []float32) <-chan result {
			out := make(chan result, 1)
			go func() {
				r, err := cm.searchGraph(db, "docs", v, 1, "v1")
				out <- result{r, err}
			}()
			return out
		}
		same, different := search(query), search(vector)
		synctest.Wait()
		close(release)
		<-done
		a, b := <-same, <-different
		if a.err != nil || b.err != nil || len(a.records) != 1 || len(b.records) != 1 ||
			a.records[0].ID != "joined" || b.records[0].ID != "other" {
			t.Fatalf("unexpected flights: %+v, %+v", a, b)
		}
		if cap(b.records) != len(b.records) {
			t.Fatal("pending merge exposed records past top-k")
		}
		a.records[0].Data[0] = '!'
		if string(original[0].Data) != "{}" {
			t.Fatal("joined search shared mutable metadata")
		}
	})
}
