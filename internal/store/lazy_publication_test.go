package store

import (
	"errors"
	"syscall"
	"testing"
	"time"
)

func TestLazyPublicationBeforeSync(t *testing.T) {
	cm := lazyFixture(t, true)
	db, err := cm.Get("a")
	if err != nil {
		t.Fatal(err)
	}
	defer db.wal.full.Store(false)
	calls := 0
	failSync := func() {
		calls++
		db.mu.RLock()
		_, present := db.index["new"]
		db.mu.RUnlock()
		if present != (calls == 1) {
			t.Fatal("source released before mutation")
		}
		db.wal.full.Store(true)
	}
	hook, err := cm.InsertPublished("a", "new", []float32{1, 0}, nil, "", failSync)
	if !errors.Is(err, syscall.ENOSPC) || hook != nil || calls != 1 {
		t.Fatalf("insert: %v calls=%d", err, calls)
	}
	db.wal.full.Store(false)
	if err := cm.SyncWAL("a"); err != nil {
		t.Fatal(err)
	}
	if err := cm.DeletePublished("a", "new", failSync); !errors.Is(err, syscall.ENOSPC) || calls != 2 {
		t.Fatalf("delete: %v calls=%d", err, calls)
	}
	// Pin the handle during the simulated outage. An unpinned collection
	// would immediately reopen a healthy WAL on this writable test disk.
	if err := cm.SyncWAL("a"); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("acknowledged failed delete: %v", err)
	}
	db.wal.full.Store(false)
	if err := cm.SyncWAL("a"); err != nil {
		t.Fatal(err)
	}
	cm.mu.Lock()
	cm.trackLocked("a")
	cm.mu.Unlock()
	if n, err := cm.EvictIdle(time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("eviction: %d %v", n, err)
	}
	if cm.HasRecord("a", "new") || !cm.HasRecord("a", "one") {
		t.Fatal("unexpected state after reopen")
	}
}
