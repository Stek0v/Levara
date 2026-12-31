//go:build darwin || linux

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/stek0v/levara/internal/store"
)

func testOrigin(t *testing.T, failAt *atomic.Int64, onEmbed ...func(int64)) string {
	t.Helper()
	var seen atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Content    string
			AddSpecial bool `json:"add_special"`
			Input      []string
			Model      string
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			http.Error(w, "bad", 400)
			return
		}
		switch r.URL.Path {
		case "/tokenize":
			if !in.AddSpecial || !strings.HasPrefix(in.Content, documentPrompt) {
				t.Error("wrong tokenization prompt")
			}
			json.NewEncoder(w).Encode(map[string]any{"tokens": make([]int, 2+utf8.RuneCountInString(in.Content))})
		case "/v1/embeddings":
			if in.Model != contract.Encoder {
				t.Error("wrong wire model")
			}
			n := seen.Add(1)
			for _, notify := range onEmbed {
				notify(n)
			}
			if failAt.Load() == n {
				http.Error(w, "temporary", http.StatusServiceUnavailable)
				return
			}
			var data []map[string]any
			tokens := 0
			for i := len(in.Input) - 1; i >= 0; i-- {
				text := in.Input[i]
				if !strings.HasPrefix(text, documentPrompt) || strings.Contains(text, "STALE") {
					t.Error("embedded wrong source revision")
				}
				n := 2 + utf8.RuneCountInString(text)
				if n > 64 {
					t.Errorf("%d-token oversize input", n)
				}
				tokens += n
				v := make([]float32, contract.Dim)
				v[n%contract.Dim] = 1
				data = append(data, map[string]any{"index": i, "embedding": v})
			}
			json.NewEncoder(w).Encode(map[string]any{"model": contract.Encoder, "data": data, "usage": map[string]int{"prompt_tokens": tokens}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s.URL
}
func fixture(t *testing.T) (config, string) {
	t.Helper()
	tmp := t.TempDir()
	c := config{Work: filepath.Join(tmp, "job"), Source: filepath.Join(tmp, "source.wal"), Name: "chat-imports-v2", Dim: 2, Expected: 66, Batch: 4, Tokens: 64}
	w, err := store.OpenWal(c.Source)
	if err != nil {
		t.Fatal(err)
	}
	put := func(id string, meta any) {
		b, _ := json.Marshal(meta)
		if err := w.WriteEntryNoFlush(store.OpInsert, id, []float32{0, 1}, b, store.FileLocation{Length: int32(len(b))}); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(id string) {
		if err := w.WriteEntryNoFlush(store.OpDelete, id, nil, nil, store.FileLocation{}); err != nil {
			t.Fatal(err)
		}
	}
	put("gone", map[string]string{"text": "STALE"})
	remove("gone")
	put("last", map[string]string{"text": "STALE"})
	remove("last")
	for i := 0; i < 64; i++ {
		put(fmt.Sprint("ordinary", i), map[string]string{"text": fmt.Sprintf("короткий текст %d", i)})
	}
	put("entity", map[string]string{"type": "entity", "name": "ООО Пример", "description": "название организации"})
	text := strings.Repeat(" текст\n\t🪿𐐷я <bos> ", 32) + "хвост  "
	put("last", map[string]any{"text": text, "owner_id": "owner", "room": "private", "tags": []string{"secret"}, "generation": int64(9007199254740993), "parent_id": "original-parent", "embedding_contract": "old", "embedding_version": "old"})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return c, text
}
func TestResumeAndVerifyNativeArchive(t *testing.T) {
	c, text := fixture(t)
	var failure atomic.Int64
	failure.Store(18)
	c.Origin = testOrigin(t, &failure)
	src, err := os.ReadFile(c.Source)
	if err != nil {
		t.Fatal(err)
	}
	if err = run(context.Background(), c); err == nil {
		t.Fatal("expected interrupted second checkpoint")
	}
	if _, err = os.Stat(filepath.Join(c.Work, "READY.json")); !os.IsNotExist(err) {
		t.Fatal("incomplete job published")
	}
	wal := filepath.Join(c.Work, "collections", c.Name, "meta.bin.wal")
	f, err := os.OpenFile(wal, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("torn WAL frame"))
	f.Close()
	failure.Store(-1)
	if err = run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(wal)
	c.Verify = true
	c.Origin = ""
	if err = run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(wal)
	now, _ := os.ReadFile(c.Source)
	if string(before) != string(after) || string(src) != string(now) {
		t.Fatal("source or verified shadow changed")
	}
	var got receipt
	b, err := os.ReadFile(filepath.Join(c.Work, "READY.json"))
	if err != nil || json.Unmarshal(b, &got) != nil || got.Parents != 66 || got.SplitParents != 1 || got.Chunks <= 66 {
		t.Fatalf("bad receipt %+v %v", got, err)
	}
	manager, err := store.NewCollectionManager(contract.Dim, c.Work)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	db, err := manager.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	if int64(db.Count()) != got.Chunks {
		t.Fatalf("native retrieval count=%d, receipt=%d", db.Count(), got.Chunks)
	}
	if _, _, ok := db.Get("gone"); ok {
		t.Fatal("deleted source resurrected")
	}
	var joined strings.Builder
	for i := 0; ; i++ {
		v, b, ok := db.Get(childID("last", i))
		if !ok {
			break
		}
		var meta struct {
			Text, Room     string
			Generation     int64
			OriginalParent string `json:"parent_id"`
			Link           link   `json:"archive_chunk"`
		}
		if err = json.Unmarshal(b, &meta); err != nil || meta.Generation != 9007199254740993 || meta.Room != "private" || meta.OriginalParent != "original-parent" || meta.Link.Parent != "last" || meta.Link.Part != i || v[(2+utf8.RuneCountInString(documentPrompt+meta.Text))%len(v)] != 1 {
			t.Fatalf("incorrect native result part %d", i)
		}
		joined.WriteString(meta.Text)
	}
	if joined.String() != text {
		t.Fatal("lost text on native open")
	}
}
func TestFailClosed(t *testing.T) {
	c, _ := fixture(t)
	var failure atomic.Int64
	c.Origin = testOrigin(t, &failure)
	if err := os.Mkdir(c.Work, 0700); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), c); err == nil {
		t.Fatal("claimed a foreign directory")
	}
	if entries, _ := os.ReadDir(c.Work); len(entries) != 0 {
		t.Fatal("modified foreign directory")
	}
	c.Work += "wrongcount"
	c.Expected--
	if err := run(context.Background(), c); err == nil {
		t.Fatal("accepted incorrect source count")
	}
	c.Work += "tail"
	c.Expected++
	f, _ := os.OpenFile(c.Source, os.O_APPEND|os.O_WRONLY, 0)
	f.Write([]byte{7, 9})
	f.Close()
	if err := run(context.Background(), c); err == nil {
		t.Fatal("accepted incomplete source WAL")
	}
	if _, err := localProvider("http://192.0.2.1:8080"); err == nil {
		t.Fatal("allowed archive egress")
	}
}
func TestRejectChangedSourceAndShadow(t *testing.T) {
	c, _ := fixture(t)
	var failure atomic.Int64
	c.Origin = testOrigin(t, &failure)
	if err := run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	c.Verify = true
	path := filepath.Join(c.Work, "collections", c.Name, "meta.bin.wal")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A finite positive float can be changed without breaking the native format.
	corrupt := append([]byte(nil), original...)
	corrupt[4+1+4+len("ordinary0")+4] ^= 1
	if err := os.WriteFile(path, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), c); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("changed vector was not rejected by checksum: %v", err)
	}
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(c.Source, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{0}); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), c); err == nil || !strings.Contains(err.Error(), "source/configuration changed") {
		t.Fatalf("accepted a different snapshot: %v", err)
	}
}

func TestCancellationAndLowDiskResume(t *testing.T) {
	c, _ := fixture(t)
	var failure atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Origin = testOrigin(t, &failure, func(n int64) {
		if n == 18 {
			cancel()
		}
	})
	if err := run(ctx, c); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation in the second group, got %v", err)
	}
	wal := filepath.Join(c.Work, "collections", c.Name, "meta.bin.wal")
	db, err := sql.Open("sqlite3", filepath.Join(c.Work, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	var q progress
	err = db.QueryRow("SELECT parents,children,wal_bytes,hash_state FROM progress").Scan(&q.parents, &q.children, &q.walBytes, &q.state)
	db.Close()
	if err != nil || q.parents != 64 || q.children != 64 {
		t.Fatalf("checkpoint parents=%d children=%d err=%v", q.parents, q.children, err)
	}
	f, err := os.Open(wal)
	if err != nil {
		t.Fatal(err)
	}
	_, err = validatePrefix(f, q)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(wal)
	c.MinFree = ^uint64(0)
	if err := run(context.Background(), c); err == nil || !strings.Contains(err.Error(), "available bytes") {
		t.Fatalf("expected pre-write low-space stop, got %v", err)
	}
	after, _ := os.ReadFile(wal)
	if string(before) != string(after) {
		t.Fatal("low-space stop changed the shadow")
	}
	c.MinFree = 1
	if err := run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
}

func TestRejectTruncatedUsage(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"model": contract.Encoder, "data": []any{map[string]int{"index": 0}}, "usage": map[string]int{"prompt_tokens": 3}})
	}))
	defer s.Close()
	p, _ := localProvider(s.URL)
	if _, err := p.vectors(context.Background(), []output{{text: "привет", tokens: 10}}); err == nil {
		t.Fatal("silently accepted truncation")
	}
}
