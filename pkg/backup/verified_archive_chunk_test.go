package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stek0v/levara/internal/archivechunk"
	"github.com/stek0v/levara/internal/store"
)

func TestVerifiedArchiveCascadeMatchesCompactedIndex(t *testing.T) {
	dir := t.TempDir()
	rel := "collections/archive/meta.bin.wal"
	path := filepath.Join(dir, "data", "collections", "archive", "meta.bin")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := store.NewLevara(2, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var family []store.BatchItem
	for i := 0; i < 3; i++ {
		id := archivechunk.ID("parent", i)
		m := map[string]any{"text": "x", "tenant_id": "owner", "archive_chunk": map[string]any{"parent_id": "parent", "field": "text", "part": i, "parts": 3, "start_byte": i, "end_byte": i + 1}}
		family = append(family, store.BatchItem{ID: id, Vector: []float32{1, 0}, Data: m})
	}
	if errs := db.BatchInsert(family); len(errs) != 0 {
		t.Fatal(errs)
	}
	if err := db.Insert("parent", []float32{0, 1}, map[string]string{"text": "replacement"}); err != nil {
		t.Fatal(err)
	}
	proof := func() IndexProof {
		t.Helper()
		info, err := os.Stat(db.WALPath())
		if err != nil {
			t.Fatal(err)
		}
		result, err := verifyIndexes(context.Background(), dir, VerifiedManifest{Dimension: 2, Files: []InventoryFile{{Root: "data", Path: rel, Size: info.Size()}}}, VerifiedOptions{MaxRows: 50})
		if err != nil {
			t.Fatal(err)
		}
		return result["data/"+rel]
	}
	before := proof()
	if before.Records != 1 {
		t.Fatalf("uncompacted proof counts retired tails: %+v", before)
	}
	if err = db.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if after := proof(); before != after {
		t.Fatalf("compacted proof %+v differs from replay %+v", after, before)
	}
}
