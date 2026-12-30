package bm25_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stek0v/levara/internal/archivechunk"
	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/bm25"
)

func TestArchiveLexicalCurrentAfterReplacementAndRestart(t *testing.T) {
	for _, mutation := range []string{"delete", "replace"} {
		t.Run(mutation, func(t *testing.T) {
			dir := t.TempDir()
			cm, err := store.NewCollectionManager(2, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cm != nil {
					cm.Close()
				}
			}()
			if err := cm.Create("archive"); err != nil {
				t.Fatal(err)
			}
			db, err := cm.Get("archive")
			if err != nil {
				t.Fatal(err)
			}
			idx := bm25.NewIndex()
			// A legacy BM25-only hit ranks below both archive parts.
			idx.Add("legacy", "запрос "+strings.Repeat("шум ", 6), `{"room":"old"}`)
			cursor := 0
			var family []store.BatchItem
			for i, text := range []string{"запрос запрос заголовок", "запрос запрос запрос секрет"} {
				id := archivechunk.ID("anchor", i)
				meta, err := json.Marshal(map[string]any{"text": text, "owner": "a", "archive_chunk": map[string]any{
					"parent_id": "anchor", "field": "text", "part": i, "parts": 2, "start_byte": cursor, "end_byte": cursor + len(text),
				}})
				if err != nil {
					t.Fatal(err)
				}
				family = append(family, store.BatchItem{ID: id, Vector: []float32{1, 0}, Data: json.RawMessage(meta)})
				idx.Add(id, text, string(meta))
				cursor += len(text)
			}
			if errs := db.BatchInsert(family); len(errs) != 0 {
				t.Fatal(errs)
			}
			check := func(wantArchive bool) {
				t.Helper()
				for _, russian := range []bool{false, true} {
					hits := idx.SearchCurrent("archive", "запрос", 2, russian, cm)
					if wantArchive {
						if len(hits) != 2 || hits[0].ID == "legacy" || hits[1].ID == "legacy" {
							t.Fatalf("missing live archive hits: %+v", hits)
						}
					} else if len(hits) != 1 || hits[0].ID != "legacy" {
						t.Fatalf("stale archive or unfilled result: %+v", hits)
					}
				}
			}
			check(true)
			if mutation == "delete" {
				err = cm.Delete("archive", "anchor")
			} else {
				err = db.Insert("anchor", []float32{0, 1}, map[string]string{"text": "replacement", "owner": "different"})
			}
			if err != nil {
				t.Fatal(err)
			}
			check(false)
			sidecar := filepath.Join(t.TempDir(), "archive.jsonl")
			if err := bm25.SaveSnapshot(sidecar, idx); err != nil {
				t.Fatal(err)
			}
			if err = cm.Close(); err != nil {
				t.Fatal(err)
			}
			cm, err = store.NewCollectionManager(2, dir)
			if err != nil {
				t.Fatal(err)
			}
			idx, err = bm25.LoadSnapshot(sidecar)
			if err != nil {
				t.Fatal(err)
			}
			check(false)
		})
	}
}

// Older WALs could contain a lone tail before live insertion enforced an anchor.
func TestArchiveLexicalRejectsHistoricalOrphan(t *testing.T) {
	dir := t.TempDir()
	coll := filepath.Join(dir, "collections", "archive")
	if err := os.MkdirAll(coll, 0700); err != nil {
		t.Fatal(err)
	}
	wal, err := store.OpenWal(filepath.Join(coll, "meta.bin.wal"))
	if err != nil {
		t.Fatal(err)
	}
	id := archivechunk.ID("anchor", 1)
	meta := `{"text":"word","archive_chunk":{"parent_id":"anchor","field":"text","part":1,"parts":2,"start_byte":3,"end_byte":7}}`
	if err := wal.WriteEntry(store.OpInsert, id, []float32{1, 0}, []byte(meta), store.FileLocation{Length: int32(len(meta))}); err != nil {
		t.Fatal(err)
	}
	if err := wal.Close(); err != nil {
		t.Fatal(err)
	}
	cm, err := store.NewCollectionManager(2, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cm.Close()
	if !cm.HasRecord("archive", id) {
		t.Fatal("historical tail fixture was not replayed")
	}
	idx := bm25.NewIndex()
	idx.Add(id, "word", meta)
	if hits := idx.SearchCurrent("archive", "word", 1, false, cm); len(hits) != 0 {
		t.Fatalf("orphaned hit: %+v", hits)
	}
}

type matchingRecords struct{}

func (matchingRecords) RecordMetadataMatches(string, string, string) bool { return true }

func TestArchiveLexicalValidatesLineageAndBody(t *testing.T) {
	tests := []struct {
		name, id, metadata string
		current            bool
	}{
		{"legacy lexical-only", "plain", `{"note":"\\u0041"}`, true},
		{"non-object legacy", "plain", `diagnostic text`, true},
		{"valid unsplit", "single", `{"text":"word","archive_chunk":{"parent_id":"single","field":"text","part":0,"parts":1,"start_byte":0,"end_byte":4}}`, true},
		{"missing native lineage", "single", `{"text":"word","archive_chunk":null}`, false},
		{"missing zero field", "single", `{"text":"word","archive_chunk":{"parent_id":"single","field":"text","parts":1,"start_byte":0,"end_byte":4}}`, false},
		{"wrong body", "single", `{"text":"lost","archive_chunk":{"parent_id":"single","field":"text","part":0,"parts":1,"start_byte":0,"end_byte":4}}`, false},
		{"wrong anchor", "other", `{"text":"word","archive_chunk":{"parent_id":"single","field":"text","part":0,"parts":1,"start_byte":0,"end_byte":4}}`, false},
		{"escaped marker", "single", `{"text":"word","archive_\u0063hunk":null}`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			idx := bm25.NewIndex()
			idx.Add(tc.id, "word", tc.metadata)
			if got := len(idx.SearchCurrent("col", "word", 1, false, matchingRecords{})) == 1; got != tc.current {
				t.Fatalf("current=%v, want %v", got, tc.current)
			}
		})
	}
}
