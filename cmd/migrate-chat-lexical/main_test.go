//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stek0v/levara/internal/archivechunk"
	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/bm25"
	"github.com/stek0v/levara/pkg/embcontract"
)

type fixture struct {
	cfg      config
	log      []diskChange
	wal      []store.SnapshotRecord
	rc       readyReceipt
	contract embcontract.Contract
}

func jsonBytes(t *testing.T, data any) []byte {
	t.Helper()
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	c := config{
		source: filepath.Join(root, "input.jsonl"), work: filepath.Join(root, "shadow"), name: "test",
		out: filepath.Join(root, "lexical", "stage.jsonl"), expected: 2,
	}
	if err := os.Mkdir(filepath.Dir(c.out), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(c.work, "collections", c.name), 0700); err != nil {
		t.Fatal(err)
	}
	contract := embcontract.Contract{Encoder: "test", Dim: 2, Metric: "cosine"}
	f := &fixture{cfg: c, contract: contract, rc: readyReceipt{SourceSHA: strings.Repeat("a", 64), Parents: 3, Chunks: 4, Version: contract.Fingerprint()}}
	add := func(id string, parts []string, lexical bool) {
		text := strings.Join(parts, "")
		fields := map[string]any{
			"text": text, "dataset_id": "private", "owner_id": "owner", "document_id": "document",
			"generation": json.Number("9007199254740993"), "tags": []string{"метка"},
			"room": "архив", "content_revision": json.Number("9007199254740995"),
			embcontract.MetadataVersionKey: "old", embcontract.MetadataContractKey: map[string]string{"encoder": "old"},
		}
		if lexical {
			f.log = append(f.log, diskChange{Op: "put", ID: id, Text: text, Metadata: string(jsonBytes(t, fields))})
		}
		start := 0
		for i, part := range parts {
			end := start + len(part)
			fields["text"] = part
			fields["archive_chunk"] = lineage{id, "text", i, len(parts), start, end}
			fields[embcontract.MetadataVersionKey] = f.rc.Version
			fields[embcontract.MetadataContractKey] = contract
			f.wal = append(f.wal, store.SnapshotRecord{ID: archivechunk.ID(id, i), Data: jsonBytes(t, fields), Vector: []float32{1, 0}})
			start = end
		}
	}
	f.log = append(f.log, diskChange{ID: "cleared", Text: "discard me", Metadata: "{}"}, diskChange{Op: "clear"})
	f.log = append(f.log, diskChange{Op: "put", ID: "deleted", Text: "discard me", Metadata: "{}"}, diskChange{Op: "delete", ID: "deleted"})
	f.log = append(f.log, diskChange{ID: "split", Text: "older", Metadata: "{}"})
	add("split", []string{"Заявка на доступ.\n", "Секретный пароль"}, true)
	add("outside", []string{"Закрытый чужой журнал"}, false)
	add("single", []string{"Обычная архивная запись"}, true)
	return f
}

func (f *fixture) write(t *testing.T) {
	t.Helper()
	var source bytes.Buffer
	enc := json.NewEncoder(&source)
	for _, change := range f.log {
		if err := enc.Encode(change); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(f.cfg.source, source.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.cfg.work, "collections", f.cfg.name)
	walpath := filepath.Join(dir, "meta.bin.wal")
	w, err := store.OpenWal(walpath)
	if err != nil {
		t.Fatal(err)
	}
	var offset int64
	for _, r := range f.wal {
		if err := w.WriteEntry(store.OpInsert, r.ID, r.Vector, r.Data, store.FileLocation{Offset: offset, Length: int32(len(r.Data))}); err != nil {
			t.Fatal(err)
		}
		offset += int64(len(r.Data))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(walpath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	f.rc.ShadowSHA = hex.EncodeToString(sum[:])
	meta := store.CollectionMeta{Name: f.cfg.name, EmbeddingModel: f.contract.Encoder, EmbeddingDim: f.contract.Dim, EmbeddingContract: &f.contract, EmbeddingVersion: f.rc.Version, RecordCount: int(f.rc.Chunks), DistanceMetric: f.contract.Metric}
	if err := os.WriteFile(filepath.Join(dir, "collection_meta.json"), jsonBytes(t, meta), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.cfg.work, "READY.json"), jsonBytes(t, f.rc), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSparseLexicalProjection(t *testing.T) {
	f := newFixture(t)
	f.write(t)
	got, err := run(context.Background(), f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(f.cfg.out)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	if got.Documents != 3 || got.SplitParents != 1 || got.Parents != 2 || got.Operations != 7 || got.OutputSHA != hex.EncodeToString(digest[:]) || got.ShadowSHA != f.rc.ShadowSHA {
		t.Fatalf("unexpected report: %+v", got)
	}
	st, err := os.Stat(f.cfg.out)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("output permissions", err)
	}
	idx, err := bm25.LoadSnapshotStrict(context.Background(), bytes.NewReader(raw), int64(len(raw)), 3)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, d := range idx.Documents() {
		seen[d.ID] = true
		fields, err := object([]byte(d.Metadata))
		if err != nil || fields["text"] != d.Text || fields["generation"] != json.Number("9007199254740993") || fields["owner_id"] != "owner" || fields["embedding_version"] != f.rc.Version {
			t.Fatalf("incorrect projected metadata for %s", d.ID)
		}
	}
	if !reflect.DeepEqual(seen, map[string]bool{"split": true, archivechunk.ID("split", 1): true, "single": true}) {
		t.Fatal(seen)
	}
	hits := idx.SearchRussian("пароль", 3)
	if len(hits) != 1 || hits[0].ID != archivechunk.ID("split", 1) {
		t.Fatalf("incorrect localized lexical hit %+v", hits)
	}
	if len(idx.Search("журнал", 3)) != 0 {
		t.Fatal("an ineligible native document was indexed")
	}
	if _, err := run(context.Background(), f.cfg); err == nil {
		t.Fatal("replaced existing output")
	}
	reread, _ := os.ReadFile(f.cfg.out)
	if !bytes.Equal(raw, reread) {
		t.Fatal("existing output changed")
	}
}

func TestRejectUnprovenProjection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(*fixture)
		after  func(*fixture)
	}{
		{name: "wrong lexical source count", before: func(f *fixture) { f.cfg.expected = 3 }},
		{name: "unmatched live ID", before: func(f *fixture) { f.log[6].ID = "foreign" }},
		{name: "lexical text mismatch", before: func(f *fixture) { f.log[6].Text += "?" }},
		{name: "original lexical metadata mismatch", before: func(f *fixture) { f.log[6].Metadata = strings.Replace(f.log[6].Metadata, "owner_id", "other_key", 1) }},
		{name: "additional native ACL", before: func(f *fixture) {
			f.wal[1].Data = bytes.Replace(f.wal[1].Data, []byte(`"owner_id":`), []byte(`"read_policy":"new","owner_id":`), 1)
		}},
		{name: "wrong child embedding contract", before: func(f *fixture) {
			f.wal[1].Data = bytes.Replace(f.wal[1].Data, []byte(`"encoder":"test"`), []byte(`"encoder":"other"`), 1)
		}},
		{name: "unsafe numeric revision", before: func(f *fixture) {
			f.log[6].Metadata = strings.Replace(f.log[6].Metadata, "9007199254740993", "9007199254740992", 1)
		}},
		{name: "child ID mismatch", before: func(f *fixture) { f.wal[1].ID = archivechunk.ID("another", 1) }},
		{name: "missing last child", before: func(f *fixture) { f.wal = append(f.wal[:1], f.wal[2:]...); f.rc.Chunks-- }},
		{name: "offset mismatch", before: func(f *fixture) {
			f.wal[1].Data = bytes.Replace(f.wal[1].Data, []byte(`"start_byte":`), []byte(`"start_byte":1,"unused":`), 1)
		}},
		{name: "reordered chunks", before: func(f *fixture) { f.wal[0], f.wal[1] = f.wal[1], f.wal[0] }},
		{name: "missing READY", after: func(f *fixture) {
			if err := os.Remove(filepath.Join(f.cfg.work, "READY.json")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "stale READY", after: func(f *fixture) {
			f.rc.ShadowSHA = strings.Repeat("f", 64)
			if err := os.WriteFile(filepath.Join(f.cfg.work, "READY.json"), jsonBytes(t, f.rc), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "truncated lexical record", after: func(f *fixture) {
			fd, err := os.OpenFile(f.cfg.source, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer fd.Close()
			if _, err := fd.WriteString("{"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "write collision", after: func(f *fixture) {
			if err := os.Symlink(f.cfg.source, f.cfg.out); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.before != nil {
				tc.before(f)
			}
			f.write(t)
			if tc.after != nil {
				tc.after(f)
			}
			_, err := run(context.Background(), f.cfg)
			if err == nil {
				t.Fatal("accepted inconsistent input")
			}
			if tc.name != "write collision" {
				if _, err := os.Lstat(f.cfg.out); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected output %v", err)
				}
			}
			files, err := filepath.Glob(filepath.Join(filepath.Dir(f.cfg.out), ".lexical-*"))
			if err != nil || len(files) > 0 {
				t.Fatal("left staging file", files, err)
			}
		})
	}
}
