package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stek0v/levara/internal/archivechunk"
)

func archivePart(parent, tenant string, part, parts int) BatchItem {
	text := "ab"
	return BatchItem{ID: archivechunk.ID(parent, part), Vector: []float32{1, 0}, Data: map[string]any{
		"text": text, "tenant_id": tenant, "document_id": "doc", "access": map[string]any{"read": []string{tenant}},
		"archive_chunk": map[string]any{"parent_id": parent, "field": "text", "part": part, "parts": parts, "start_byte": len(text) * part, "end_byte": len(text) * (part + 1)},
	}}
}
func assertArchiveVisible(t *testing.T, db *Levara, anchor, tails bool) {
	t.Helper()
	for i := 0; i < 3; i++ {
		_, _, ok := db.Get(archivechunk.ID("a", i))
		if ok != ((i == 0 && anchor) || (i > 0 && tails)) {
			t.Fatalf("Get part %d visibility=%v", i, ok)
		}
	}
	for _, r := range db.Search([]float32{1, 0}, 16) {
		if !anchor && r.ID == "a" || !tails && (r.ID == archivechunk.ID("a", 1) || r.ID == archivechunk.ID("a", 2)) {
			t.Fatalf("stale search hit %s", r.ID)
		}
	}
	for i := 0; i < 3; i++ {
		_, raw, ok := db.Get(archivechunk.ID("b", i))
		if !ok || !bytes.Contains(raw, []byte(`"tenant_id":"other"`)) {
			t.Fatal("unrelated family or ACL changed")
		}
	}
}
func TestArchiveParentFrameLifecycle(t *testing.T) {
	for _, op := range []string{"upsert", "delete"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "meta.bin")
			snap := filepath.Join(dir, "pre.snapshot")
			fresh := filepath.Join(dir, "post.snapshot")
			db, err := NewLevara(2, path)
			if err != nil {
				t.Fatal(err)
			}
			var batch []BatchItem
			for i := 0; i < 3; i++ {
				batch = append(batch, archivePart("a", "owner", i, 3), archivePart("b", "other", i, 3))
			}
			if errs := db.BatchInsert(batch); len(errs) != 0 {
				t.Fatal(errs)
			}
			waitSnapshotIndexReady(t, db, 5*time.Second)
			prior, err := os.ReadFile(db.WALPath())
			if err != nil {
				t.Fatal(err)
			}
			if _, err = writeV3HNSWSnapshot(db, snap, prior); err != nil {
				t.Fatal(err)
			}
			upsert := op == "upsert"
			if upsert {
				err = db.Insert("a", []float32{0, 1}, map[string]string{"text": "new revision"})
			} else {
				err = db.Delete("a")
			}
			if err != nil {
				t.Fatal(err)
			}
			assertArchiveVisible(t, db, upsert, false)
			waitSnapshotIndexReady(t, db, 5*time.Second)
			now, err := os.ReadFile(db.WALPath())
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			err = WalkWALStrict(context.Background(), bytes.NewReader(now[len(prior):]), 2, int64(len(now)-len(prior)), func(actual byte, r SnapshotRecord) error {
				n++
				if r.ID != "a" || upsert != (actual == OpInsert) {
					t.Fatal("unexpected WAL frame")
				}
				return nil
			})
			if err != nil || n != 1 {
				t.Fatalf("expected one durable frame, got %d: %v", n, err)
			}
			if _, err = writeV3HNSWSnapshot(db, fresh, now); err != nil {
				t.Fatal(err)
			}
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			for _, snapPath := range []string{snap, fresh, ""} {
				if snapPath == "" {
					db, err = NewLevara(2, path)
				} else {
					db, err = openV3SnapshotLevara(2, path, snapPath, true)
				}
				if err != nil {
					t.Fatal(err)
				}
				assertArchiveVisible(t, db, upsert, false)
				if err = db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			// An incomplete final frame cannot retire any child. Recovery repairs it.
			crash := filepath.Join(t.TempDir(), "meta.bin")
			if err = os.WriteFile(crash+".wal", now[:len(now)-1], 0600); err != nil {
				t.Fatal(err)
			}
			db, err = NewLevara(2, crash)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			assertArchiveVisible(t, db, true, true)
		})
	}
}

func TestArchiveRestoreAndBatchReinsert(t *testing.T) {
	db, err := NewLevara(2, filepath.Join(t.TempDir(), "meta.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Snapshot order is arbitrary. Children may precede the anchor.
	var snapshot []SnapshotRecord
	for _, i := range []int{2, 1, 0} {
		r := archivePart("p", "owner", i, 3)
		meta, _ := json.Marshal(r.Data)
		snapshot = append(snapshot, SnapshotRecord{ID: r.ID, Vector: r.Vector, Data: meta})
	}
	if err = db.RestoreSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	// Re-embedding the same anchor leaves the family attached.
	anchor := archivePart("p", "owner", 0, 3)
	anchor.Data.(map[string]any)["embedding_version"] = "another"
	if err = db.Insert(anchor.ID, anchor.Vector, anchor.Data); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 3; i++ {
		if _, _, ok := db.Get(archivechunk.ID("p", i)); !ok {
			t.Fatalf("lost sibling %d", i)
		}
	}
	// One pending tail is re-embedded, then its parent is replaced in the same batch.
	updated := BatchItem{ID: "p", Vector: []float32{0, 1}, Data: map[string]string{"text": "external"}}
	tail := archivePart("p", "owner", 1, 3)
	tail.Data.(map[string]any)["embedding_version"] = "another"
	if errs := db.BatchInsert([]BatchItem{tail, updated}); len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, hit := range db.Search([]float32{1, 0}, 10) {
		if strings.HasPrefix(hit.ID, archivechunk.Prefix) {
			t.Fatalf("stale batch-pending tail %s", hit.ID)
		}
	}
	for i := 1; i < 3; i++ {
		if _, _, ok := db.Get(archivechunk.ID("p", i)); ok {
			t.Fatalf("tail %d survived batch", i)
		}
	}
	if errs := db.BatchInsert([]BatchItem{archivePart("p", "new", 0, 2), archivePart("p", "new", 1, 2)}); len(errs) > 0 {
		t.Fatal(errs)
	}
	if errs := db.BatchDelete([]string{"p"}); len(errs) > 0 {
		t.Fatal(errs)
	}
	if db.Count() != 0 {
		t.Fatal("reinserted parent left tails")
	}
}

func TestArchiveRejectsLateTailBeforeWALAndAfterRestart(t *testing.T) {
	for _, op := range []string{"delete", "plain replacement", "same scope new head", "replace then late tail in batch"} {
		t.Run(op, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "meta.bin")
			db, err := NewLevara(2, path)
			if err != nil {
				t.Fatal(err)
			}
			head, tail := archivePart("p", "owner", 0, 2), archivePart("p", "owner", 1, 2)
			if errs := db.BatchInsert([]BatchItem{head, tail}); len(errs) != 0 {
				t.Fatal(errs)
			}
			if err := db.Insert(tail.ID, []float32{0, 1}, tail.Data); err != nil {
				t.Fatalf("re-embedding a current part: %v", err)
			}
			plain := BatchItem{ID: head.ID, Vector: head.Vector, Data: map[string]string{"text": "replacement"}}
			switch op {
			case "delete":
				err = db.Delete(head.ID)
			case "plain replacement":
				err = db.Insert(plain.ID, plain.Vector, plain.Data)
			case "same scope new head":
				head.Data.(map[string]any)["text"] = "xy"
				err = db.Insert(head.ID, head.Vector, head.Data)
			case "replace then late tail in batch":
				extra := BatchItem{ID: "unrelated", Vector: head.Vector, Data: map[string]string{"text": "another record"}}
				errs := db.BatchInsert([]BatchItem{plain, tail, extra})
				if len(errs) != 1 {
					t.Fatalf("expected one per-item error, got %v", errs)
				}
				if e, ok := errs[0].(*BatchError); !ok || e.ID != tail.ID || e.Index != 1 {
					t.Fatalf("unexpected batch error %#v", errs[0])
				}
				if _, _, ok := db.Get(extra.ID); !ok {
					t.Fatal("unrelated batch item lost")
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(db.WALPath())
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Insert(tail.ID, tail.Vector, tail.Data); err == nil {
				t.Fatal("late single tail accepted")
			}
			if errs := db.BatchInsert([]BatchItem{tail}); len(errs) != 1 {
				t.Fatalf("late batch tail: %v", errs)
			}
			after, err := os.ReadFile(db.WALPath())
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("rejected tail changed the WAL: %v", err)
			}
			if _, _, ok := db.Get(tail.ID); ok {
				t.Fatal("rejected tail is visible")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := NewLevara(2, path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if _, _, ok := reopened.Get(tail.ID); ok {
				t.Fatal("rejected tail reappeared after restart")
			}
			if _, _, ok := reopened.Get(head.ID); ok != (op != "delete") {
				t.Fatal("wrong parent state after restart")
			}
		})
	}
}

func TestArchiveTailReembedRequiresOriginalSource(t *testing.T) {
	db, err := NewLevara(2, filepath.Join(t.TempDir(), "meta.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	head, tail := archivePart("p", "owner", 0, 2), archivePart("p", "owner", 1, 2)
	if errs := db.BatchInsert([]BatchItem{head, tail}); len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, field := range []string{"text", "tenant_id", "embedding_version", "archive_chunk"} {
		bad := archivePart("p", "owner", 1, 2)
		bad.Data.(map[string]any)[field] = "xy"
		if err := db.Insert(bad.ID, bad.Vector, bad.Data); err == nil {
			t.Fatalf("accepted modified %s", field)
		}
	}
	_, raw, found := db.Get(tail.ID)
	want, err := json.Marshal(tail.Data)
	if err != nil || !found || !bytes.Equal(raw, want) {
		t.Fatalf("invalid tail overwrote the current record: %s (%v)", raw, err)
	}
}

func TestArchiveSearchSeesOneParentRevision(t *testing.T) {
	db, err := NewLevara(2, filepath.Join(t.TempDir(), "meta.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	done := make(chan struct{})
	reader := make(chan error, 1)
	go func() {
		for {
			select {
			case <-done:
				reader <- nil
				return
			default:
			}
			plain, tail := false, false
			for _, row := range db.Search([]float32{1, 0}, 16) {
				if bytes.Equal(row.Data, []byte("{}")) {
					reader <- fmt.Errorf("search returned retired metadata for %s", row.ID)
					return
				}
				plain = plain || bytes.Contains(row.Data, []byte(`"plain"`))
				tail = tail || strings.HasPrefix(row.ID, archivechunk.Prefix)
			}
			if plain && tail {
				reader <- fmt.Errorf("a replacement ranked alongside the old tail")
				return
			}
		}
	}()
	for i := 0; i < 15; i++ {
		if errs := db.BatchInsert([]BatchItem{archivePart("p", "owner", 0, 3), archivePart("p", "owner", 1, 3), archivePart("p", "owner", 2, 3)}); len(errs) != 0 {
			t.Error(errs)
			break
		}
		if err = db.Insert("p", []float32{1, 0}, map[string]string{"text": "plain"}); err != nil {
			t.Error(err)
			break
		}
	}
	close(done)
	if err = <-reader; err != nil {
		t.Fatal(err)
	}
}

func TestArchiveMalformedOrUnrelatedMetadata(t *testing.T) {
	db, err := NewLevara(2, filepath.Join(t.TempDir(), "meta.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Historic snapshots can contain unrelated or malformed records. Preserve
	// them during recovery even though live writes now check the anchor.
	var historical []SnapshotRecord
	for _, tc := range []struct {
		id     string
		part   int
		tenant string
	}{{"p", 0, "owner"}, {"p", 1, "owner"}, {"p", 2, "other"}} {
		r := archivePart(tc.id, tc.tenant, tc.part, 1<<30)
		meta, err := json.Marshal(r.Data)
		if err != nil {
			t.Fatal(err)
		}
		historical = append(historical, SnapshotRecord{ID: r.ID, Vector: r.Vector, Data: meta})
	}
	if err = db.RestoreSnapshot(historical); err != nil {
		t.Fatal(err)
	}
	other := archivePart("p", "owner", 3, 1<<30)
	if err = db.Insert("wrong-id", other.Vector, other.Data); err != nil {
		t.Fatal(err)
	}
	if err = db.Delete("p"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := db.Get(archivechunk.ID("p", 1)); ok {
		t.Fatal("real tail remained")
	}
	for _, id := range []string{"wrong-id", archivechunk.ID("p", 2)} {
		if _, _, ok := db.Get(id); !ok {
			t.Fatal("retired unrelated ID/ACL", id)
		}
	}
}
