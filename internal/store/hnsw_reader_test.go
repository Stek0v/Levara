package store

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestV3StreamReaderInputs(t *testing.T) {
	cfg := DefaultHNSWConfig()
	path := filepath.Join(t.TempDir(), "hnsw.snapshot")
	file := v3SnapshotFile{Magic: "levara-hnsw", Version: v3SnapshotVersion, Dimension: 2,
		Config: cfg, WALPrefixSHA: sha256String(nil), MaxLayer: -1}
	check := func(data []byte, valid bool) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		_, _, err := loadV3HNSWSnapshot(path, NewVectorArena(2), 2, cfg, nil, false)
		if valid && err != nil || !valid && !errors.Is(err, errV3SnapshotMismatch) {
			t.Fatalf("valid=%t, err=%v", valid, err)
		}
	}
	for _, nodes := range [][]v3SnapshotNode{nil, {}} {
		file.Nodes = nodes
		writeV3SnapshotEnvelope(t, path, file)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		check(data, true)
		reordered := bytes.Replace(data, []byte(`"magic":"levara-hnsw","version":1`),
			[]byte(`"version": 1, "magic": "levara-hnsw"`), 1)
		check(reordered, true)
		check(append(bytes.Clone(data), []byte("{}")...), false)
		check(data[:len(data)-2], false)
		check(bytes.Replace(data, []byte(`"nodes":`), []byte(`"nodes":null,"nodes":`), 1), false)
		check(bytes.Replace(data, []byte(`"nodes":`), []byte(`"extra":1,"nodes":`), 1), false)
	}
	writeV3SnapshotEnvelope(t, path, file)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	check(bytes.Replace(data, []byte(`"magic":`), append([]byte(`"magic":`), bytes.Repeat([]byte{' '}, maxV3JSONValue)...), 1), false)
}

func TestV3StreamReaderRecheck(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "hnsw.snapshot")
	cfg := DefaultHNSWConfig()
	wal := startupTestFrame(t, OpInsert, "first", []float32{1, 0}, nil, FileLocation{})
	file := v3SnapshotFile{Magic: "levara-hnsw", Version: v3SnapshotVersion, Dimension: 2,
		Config: cfg, WALPrefixBytes: int64(len(wal)), WALPrefixSHA: sha256String(wal),
		EntryNodeID: "first", Nodes: []v3SnapshotNode{{ID: "first", Connections: [][]uint32{{}}}}}
	writeV3SnapshotEnvelope(t, path, file)
	src, err := os.CreateTemp(root, "wal")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.Write(wal); err != nil {
		t.Fatal(err)
	}
	loaded, err := validateV3SnapshotEnvelope(path, 2, cfg, src, int64(len(wal)), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Nodes) != 0 || len(loaded.graph.nodesByIdx) != 1 {
		t.Fatal("snapshot retained decoded rows alongside the runtime graph")
	}
	// Enabling tail replay must not let length or hash mismatches
	// through the exact-prefix path. Use the reopened WAL descriptor.
	reopened := &WAL{file: src}
	if size, err := loaded.prepareReplay(path, reopened, 2, true); err != nil || size != int64(len(wal)) {
		t.Fatalf("exact: size=%d err=%v", size, err)
	}
	if _, err := src.WriteAt(wal[:3], int64(len(wal))); err != nil {
		t.Fatal(err)
	}
	if size, err := loaded.prepareReplay(path, reopened, 2, true); err != nil || size != int64(len(wal)) {
		t.Fatalf("repair new incomplete tail: size=%d err=%v", size, err)
	}
	if _, err := src.WriteAt([]byte{wal[0] ^ 1}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := loaded.prepareReplay(path, reopened, 2, true); !errors.Is(err, errV3SnapshotMismatch) {
		t.Fatalf("same-length WAL change accepted: %v", err)
	}
	if _, err := src.WriteAt(wal, 0); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] = ' ' // Semantically identical JSON, different bytes after recovery.
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loaded.prepareReplay(path, reopened, 2, true); !errors.Is(err, errV3SnapshotMismatch) {
		t.Fatalf("snapshot replacement accepted: %v", err)
	}
	if err := walkSnapshotSection(bytes.NewReader(wal), 2, int64(len(wal)+1), func(byte, SnapshotRecord) error { return nil }); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("accepted EOF on an early frame boundary: %v", err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := validateV3SnapshotEnvelope(path, 2, cfg, src, int64(len(wal)), false); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("WAL I/O error misclassified: %v", err)
	}
	file.Nodes[0].Offset = ^uint32(0)
	writeV3SnapshotEnvelope(t, path, file)
	if _, err := validateV3SnapshotEnvelope(path, 2, cfg, bytes.NewReader(wal), int64(len(wal)), false); !errors.Is(err, errV3SnapshotMismatch) {
		t.Fatalf("untrusted offset accepted: %v", err)
	}
}
