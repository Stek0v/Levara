package store

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Hold the graph copy at its first lock, keeping the publication window
// open until a *different* collection has completed a write and a read.
func TestHotProjectDuringIdleRefresh(t *testing.T) {
	cm := lazyFixture(t, true)
	if !cm.HasRecord("b", "one") {
		t.Fatal("warm project missing")
	}
	if err := cm.Insert("a", "large", []float32{0, 1}, map[string]string{"text": strings.Repeat("x", 80<<10)}); err != nil {
		t.Fatal(err)
	}
	db, release, err := cm.Acquire("a")
	if err != nil {
		t.Fatal(err)
	}
	func() { defer release(); waitSnapshotIndexReady(t, db, 3*time.Second) }()
	cm.lazy.lastUse["a"].Store(0)
	db.hnsw.insertMu.Lock()
	locked := true
	defer func() {
		if locked {
			db.hnsw.insertMu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { _, err := cm.EvictIdle(time.Now().Add(-time.Hour)); done <- err }()
	select {
	case <-db.wal.loopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("eviction never reached close")
	}
	warm := make(chan error, 1)
	go func() {
		err := cm.Insert("b", "new", []float32{1, 0}, nil)
		if err == nil && !cm.HasRecord("b", "new") {
			err = errors.New("neighbor write not visible")
		}
		warm <- err
	}()
	select {
	case err := <-warm:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("warm write blocked by another graph")
	}
	if cm.lazy.storage.TryLock() {
		cm.lazy.storage.Unlock()
		t.Fatal("storage lifecycle not protected")
	}
	db.hnsw.insertMu.Unlock()
	locked = false
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !cm.HasRecord("a", "large") {
		t.Fatal("reopen failed")
	}
}

func TestFullWALRequiresReplayBeforeCheckpoint(t *testing.T) {
	cm := lazyFixture(t, true)
	db, release, err := cm.Acquire("a")
	if err != nil {
		t.Fatal(err)
	}
	path := db.wal.Path()
	old, err := os.Stat(path)
	if err != nil {
		release()
		t.Fatal(err)
	}
	// Model divergence after a failed group commit. The pressure lab
	// separately exercises actual short writes on a bounded HFS+ image.
	db.Clear()
	db.wal.recordWriteError(syscall.ENOSPC)
	err = db.Checkpoint()
	release()
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("checkpoint of uncertain data: %v", err)
	}
	now, err := os.Stat(path)
	if err != nil || !os.SameFile(old, now) {
		t.Fatal("checkpoint replaced the durable WAL")
	}
	if !cm.HasRecord("a", "one") {
		t.Fatal("expected recovery from original WAL")
	}
	if err := cm.Insert("a", "new", []float32{0, 1}, nil); err != nil {
		t.Fatal(err)
	}
	if err := cm.Checkpoint(); err != nil {
		t.Fatal(err)
	}
}
