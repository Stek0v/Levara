package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

type fullCloseWriter struct{}

func (fullCloseWriter) Write([]byte) (int, error) { return 0, syscall.ENOSPC }

func TestPersonalCloseMixedErrors(t *testing.T) {
	cm := lazyFixture(t, true)
	value := bytes.Repeat([]byte("x"), 80<<10)
	vec := []float32{0, 1}
	for _, name := range []string{"a", "b"} {
		if err := cm.Insert(name, "acked", vec, value); err != nil {
			t.Fatal(err)
		}
		db, release, err := cm.Acquire(name)
		if err != nil {
			t.Fatal(err)
		}
		func() { defer release(); waitSnapshotIndexReady(t, db, 3*time.Second) }()
	}
	// Fail a final buffered write after the last acknowledged frame in A.
	wal := cm.collections["a"].wal
	wal.writer.Reset(fullCloseWriter{})
	if err := wal.writer.WriteByte(0); err != nil {
		t.Fatal(err)
	}
	// Force the independent snapshot rename in B to fail on disk.
	path := filepath.Join(cm.basePath, "b", hnswSnapshotFilename)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	fatal, warning := cm.CloseWithSnapshotWarnings()
	if !errors.Is(fatal, syscall.ENOSPC) || errors.Is(fatal, errSnapshotPublish) ||
		!errors.Is(warning, errSnapshotPublish) || errors.Is(warning, syscall.ENOSPC) {
		t.Fatalf("mandatory: %v, snapshot: %v", fatal, warning)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewCollectionManagerWithOptions(2, filepath.Dir(cm.basePath), CollectionManagerOptions{Lazy: true, HNSWSnapshots: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	for _, name := range []string{"a", "b"} {
		db, release, err := reopened.Acquire(name)
		if err != nil {
			t.Fatal(err)
		}
		v, data, ok := db.Get("acked")
		release()
		if !ok || !bytes.Equal(data, value) || !slices.Equal(v, vec) {
			t.Fatalf("lost acknowledged record in %s", name)
		}
	}
}

func TestPersonalCloseAfterFailedEviction(t *testing.T) {
	cm := lazyFixture(t, true)
	db, release, err := cm.Acquire("a")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := db.wal.file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := cm.EvictIdle(time.Now().Add(time.Hour)); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("eviction: %v", err)
	}
	if fatal, warning := cm.CloseWithSnapshotWarnings(); !errors.Is(fatal, os.ErrClosed) || warning != nil {
		t.Fatalf("lost close error after eviction: %v, %v", fatal, warning)
	}
}

func TestPersonalCloseCorruptWAL(t *testing.T) {
	cm := lazyFixture(t, true)
	if err := cm.Insert("a", "acked", []float32{0, 1}, bytes.Repeat([]byte("x"), 80<<10)); err != nil {
		t.Fatal(err)
	}
	db := cm.collections["a"]
	waitSnapshotIndexReady(t, db, 3*time.Second)
	if _, err := db.wal.file.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if fatal, warning := cm.CloseWithSnapshotWarnings(); fatal == nil || warning != nil {
		t.Fatalf("WAL validation treated as snapshot failure: %v, %v", fatal, warning)
	}
}
