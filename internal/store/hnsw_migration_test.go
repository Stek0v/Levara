package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func TestMigrationGraphRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultHNSWConfig()
	cfg.EfSearchMult, cfg.EfSearchMin = 8, 64
	const count = exactScanSlots + 1
	if NewMigrationGraph(768, count-1, cfg) != nil {
		t.Fatal("built a graph for the exact-scan path")
	}
	m := NewMigrationGraph(768, count, cfg)
	// Four full windows plus a singleton exercise rebasing, bridge links,
	// cycle closure and the last-block edge case.
	m.blockRows = 64
	path := filepath.Join(dir, "meta.bin")
	snapshot := filepath.Join(dir, hnswSnapshotFilename)
	wal, err := OpenWal(path + ".wal")
	if err != nil {
		t.Fatal(err)
	}
	defer wal.Close()
	for i := range count {
		v := make([]float32, 768)
		v[i] = 2
		id := fmt.Sprint(i)
		if err := wal.WriteEntryNoFlush(OpInsert, id, v, []byte("{}"), FileLocation{Offset: int64(2 * i), Length: 2}); err != nil {
			t.Fatal(err)
		}
		if err := m.AddBatch(t.Context(), []SnapshotRecord{{ID: id, Vector: v}}); err != nil {
			t.Fatal(err)
		}
	}
	if err = wal.Close(); err != nil {
		t.Fatal(err)
	}
	if err = m.Publish(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	db, err := openV3SnapshotLevara(768, path, snapshot, false, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !db.hnsw.hasBaseCycle(db.hnsw.Nodes[db.hnsw.EntryNodeID], count) {
		t.Fatal("disconnected base cycle")
	}
	q := make([]float32, 768)
	q[21] = 1
	if hits := db.Search(q, 1); len(hits) != 1 || hits[0].ID != "21" || hits[0].Score != 1 {
		t.Fatalf("wrong result: %v", hits)
	}
	for _, i := range []int{0, 63, 64, 127, 128, 255, 256} {
		v := make([]float32, 768)
		v[i] = 1
		if hits := db.Search(v, 1); len(hits) != 1 || hits[0].ID != fmt.Sprint(i) {
			t.Fatalf("missing row %d: %v", i, hits)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	// An extra valid WAL frame must not be certified by the old graph.
	wal, err = OpenWal(path + ".wal")
	if err != nil {
		t.Fatal(err)
	}
	if err = wal.WriteEntryNoFlush(OpInsert, "later", q, []byte("{}"), FileLocation{}); err != nil {
		t.Fatal(err)
	}
	if err = wal.Close(); err != nil {
		t.Fatal(err)
	}
	tail, err := openV3SnapshotLevara(768, path, snapshot, true, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := tail.index["later"]; !ok {
		t.Error("missing WAL tail")
	}
	if err = tail.Close(); err != nil {
		t.Fatal(err)
	}
	if err = m.Publish(t.Context(), dir); err == nil {
		t.Fatal("reused a consumed migration graph")
	}
	f, err := os.Open(path + ".wal")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = validateV3SnapshotEnvelope(snapshot, 768, cfg, f, st.Size(), false); !errors.Is(err, errV3SnapshotMismatch) {
		t.Fatalf("accepted extra WAL frame: %v", err)
	}
}

func TestMigrationGraphRefusesPartialBuild(t *testing.T) {
	m := NewMigrationGraph(768, 512, DefaultHNSWConfig())
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	batch := []SnapshotRecord{{ID: "one", Vector: make([]float32, 768)}}
	if err := m.AddBatch(ctx, batch); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := m.AddBatch(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	if err := m.AddBatch(t.Context(), batch); err == nil {
		t.Fatal("accepted duplicate")
	}
	if err := m.Publish(t.Context(), dir); err == nil {
		t.Fatal("published incomplete graph")
	}
	if _, err := os.Stat(filepath.Join(dir, hnswSnapshotFilename)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestHNSW768ScreenMatchesUnscreenedGraph(t *testing.T) {
	if runtime.GOARCH != "arm64" {
		t.Skip("ARM64 distance screen")
	}
	cfg := DefaultHNSWConfig()
	// ARM64's reference dot reduction is serial. A trailing zero leaves
	// scores unchanged but disables the 768-only screen on the control.
	a := NewHNSWIndex(NewVectorArena(768), cfg)
	b := NewHNSWIndex(NewVectorArena(769), cfg)
	a.randFloat64 = rand.New(rand.NewSource(42)).Float64
	b.randFloat64 = rand.New(rand.NewSource(42)).Float64
	rng := rand.New(rand.NewSource(3))
	var q []float32
	for i := range 320 {
		v := make([]float32, 768)
		for j := range v {
			v[j] = rng.Float32() - 0.5
		}
		if i%4 == 0 {
			v[0] = 1e4
		} // close scores and ties
		for _, h := range []*HNSWIndex{a, b} {
			x := make([]float32, h.Arena.dim)
			copy(x, v)
			offset, err := h.Arena.Add(x)
			if err != nil {
				t.Fatal(err)
			}
			h.Add(x, fmt.Sprint(i), offset)
		}
		q = v
	}
	for i, node := range a.nodesByIdx {
		if !reflect.DeepEqual(node.Connections, b.nodesByIdx[i].Connections) {
			t.Fatalf("node %d differs", i)
		}
	}
	if !reflect.DeepEqual(a.Search(q, 10), b.Search(append(q, 0), 10)) {
		t.Fatal("scores differ")
	}
}

func TestMigrationGraphWindowBound(t *testing.T) {
	m := NewMigrationGraph(768, 10000, DefaultHNSWConfig())
	if m.blockRows*768*4 > 8<<20 {
		t.Fatal("vector window exceeds two pages")
	}
	m.blockRows = 32
	b := make([]SnapshotRecord, 32)
	for i := range b {
		b[i] = SnapshotRecord{ID: fmt.Sprint(i), Vector: make([]float32, 768)}
	}
	if err := m.AddBatch(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if m.block != nil || m.graph.Arena != nil || len(m.graph.nodesByIdx) != len(b) {
		t.Fatal("sealed block retained vectors or lost nodes")
	}
	if err := m.AddBatch(t.Context(), b[:1]); err == nil {
		t.Fatal("duplicate across windows")
	}
}
