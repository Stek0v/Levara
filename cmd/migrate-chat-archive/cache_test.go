//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/stek0v/levara/internal/store"
)

func TestArchiveReuseAcrossParentsAndRecovery(t *testing.T) {
	for _, test := range []struct {
		name      string
		damage    string
		wantCalls int64
	}{
		{"reuse committed input", "", 3},
		{"reference in torn tail", "UPDATE archive_vectors SET vec_offset=999999999", 4},
		{"reference inside another value", "UPDATE archive_vectors SET vec_offset=vec_offset+4", 4},
		{"old job without tables", "DROP TABLE archive_vectors; DROP TABLE archive_splits", 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			c := config{Work: filepath.Join(tmp, "job"), Source: filepath.Join(tmp, "source.wal"), Name: "archive", Dim: 2, Expected: 66, Batch: 1, Tokens: 64}
			wal, err := store.OpenWal(c.Source)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < c.Expected; i++ {
				text := "одинаковый ввод"
				if i == 65 {
					text = "другой ввод"
				}
				id := fmt.Sprintf("parent-%d", i)
				meta, _ := json.Marshal(map[string]string{"text": text, "owner_id": fmt.Sprintf("user-%d", i), "dataset_id": id})
				if err := wal.WriteEntryNoFlush(store.OpInsert, id, []float32{0, 1}, meta, store.FileLocation{Length: int32(len(meta))}); err != nil {
					t.Fatal(err)
				}
			}
			if err := wal.Close(); err != nil {
				t.Fatal(err)
			}
			var fail, calls atomic.Int64
			fail.Store(2)
			upstream, err := url.Parse(testOrigin(t, &fail, func(n int64) { calls.Store(n) }))
			if err != nil {
				t.Fatal(err)
			}
			proxy := httputil.NewSingleHostReverseProxy(upstream)
			c.GGUF = filepath.Join(tmp, "fixture.gguf")
			weights := []byte("fixture weights")
			if err := os.WriteFile(c.GGUF, weights, 0600); err != nil {
				t.Fatal(err)
			}
			digest := fmt.Sprintf("%x", sha256.Sum256(weights))
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/props" {
					_ = json.NewEncoder(w).Encode(map[string]string{"model_alias": contract.Encoder, "model_path": c.GGUF, "build_info": "fixture-v1"})
					return
				}
				proxy.ServeHTTP(w, r)
			}))
			defer host.Close()
			c.Origin = host.URL
			if err := runWithGGUF(ctx, c, digest); err == nil {
				t.Fatal("expected interruption after first committed group")
			}
			db, err := sql.Open("sqlite3", filepath.Join(c.Work, "state.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			var parents, end int64
			if err := db.QueryRow("SELECT parents,wal_bytes FROM progress").Scan(&parents, &end); err != nil || parents != 64 {
				t.Fatalf("checkpoint parents=%d, err=%v", parents, err)
			}
			var refs int
			if err := db.QueryRow("SELECT COUNT(*) FROM archive_vectors").Scan(&refs); err != nil || refs != 1 {
				t.Fatalf("expected one vector reference for 64 distinct source parents, got %d: %v", refs, err)
			}
			if test.damage != "" {
				if _, err := db.Exec(test.damage); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(c.Work, "collections", c.Name, "meta.bin.wal")
			before, err := os.ReadFile(path)
			if err != nil || int64(len(before)) <= end {
				t.Fatalf("missing uncommitted tail: %d / %d %v", len(before), end, err)
			}
			fail.Store(0)
			if err := runWithGGUF(ctx, c, digest); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != test.wantCalls {
				t.Fatalf("%d provider calls, want %d", calls.Load(), test.wantCalls)
			}
			after, err := os.ReadFile(path)
			if err != nil || int64(len(after)) < end || !bytes.Equal(before[:end], after[:end]) {
				t.Fatal("recovery changed previously committed output")
			}
			cm, err := store.NewCollectionManager(contract.Dim, c.Work)
			if err != nil {
				t.Fatal(err)
			}
			defer cm.Close()
			index, err := cm.Get(c.Name)
			if err != nil {
				t.Fatal(err)
			}
			var reference []float32
			for _, i := range []int{0, 12, 64} {
				id := fmt.Sprintf("parent-%d", i)
				vec, raw, ok := index.Get(childID(id, 0))
				var meta struct {
					Owner   string `json:"owner_id"`
					Dataset string `json:"dataset_id"`
					Link    link   `json:"archive_chunk"`
				}
				if !ok || json.Unmarshal(raw, &meta) != nil || meta.Owner != fmt.Sprintf("user-%d", i) || meta.Dataset != id || meta.Link.Parent != id {
					t.Fatalf("wrong authority or parent on %q: %s", id, raw)
				}
				if reference != nil && !reflect.DeepEqual(reference, vec) {
					t.Fatal("identical inputs must reuse the same vector")
				}
				reference = vec
			}
		})
	}
}

func TestArchiveCacheScopesRequireAttestedBuildAndSelectedWeights(t *testing.T) {
	file := filepath.Join(t.TempDir(), "local.gguf")
	if err := os.WriteFile(file, []byte("ABC"), 0600); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("ABC")))
	var build atomic.Value
	build.Store("first-build")
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"model_alias": contract.Encoder, "model_path": file, "build_info": build.Load().(string)})
	}))
	defer host.Close()
	p, err := localProvider(host.URL)
	if err != nil {
		t.Fatal(err)
	}
	scope := func(path string) [sha256.Size]byte {
		s, err := p.reuseScope(context.Background(), path, digest, 64)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := scope(file)
	unpinned := scope("")
	if scope(file) != first || scope("") == unpinned {
		t.Fatal("only a pinned file and attested runtime may share across process restarts")
	}
	build.Store("second-build")
	if scope(file) == first {
		t.Fatal("different llama builds shared an ABI")
	}
	if _, err := p.reuseScope(context.Background(), file, pinnedGGUF, 64); err == nil {
		t.Fatal("accepted explicit weights with the wrong SHA")
	}
}

func TestArchiveCacheSplitsValidateRangesAndABI(t *testing.T) {
	if cacheScope(1024) == cacheScope(2048) {
		t.Fatal("token limit missing from cache ABI")
	}
	if decodeRanges([]byte{1, 1, 1, 1}, "я", 64) != nil ||
		decodeRanges([]byte{2, 65}, "я", 64) != nil ||
		decodeRanges([]byte{0xff}, "я", 64) != nil {
		t.Fatal("accepted corrupt cached tokenization")
	}
}
