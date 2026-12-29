package store

import (
	"bufio"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"
)

type stalledFlush struct {
	io.Writer
	started, release chan struct{}
}

func (s *stalledFlush) Write(p []byte) (int, error) {
	if s.started != nil {
		close(s.started)
		s.started = nil
		<-s.release
	}
	return s.Writer.Write(p)
}

func TestReadLatencyDuringGroupFlush(t *testing.T) {
	db, err := NewLevara(2, filepath.Join(t.TempDir(), "meta.bin"), DefaultHNSWConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.wal.smallBatch = true
	v := []float32{1, 0}
	if err := db.Insert("base", v, nil); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	db.wal.mu.Lock()
	db.wal.writer = bufio.NewWriter(&stalledFlush{db.wal.file, started, release})
	db.wal.mu.Unlock()
	done := make(chan error, 2)
	go func() { done <- db.Insert("one", v, nil) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("flush never started")
	}
	if db.wal.admission.TryLock() {
		db.wal.admission.Unlock()
		t.Error("group flush failed to reserve writer admission")
	}
	go func() { done <- errors.Join(db.BatchInsert([]BatchItem{{ID: "two", Vector: v}})...) }()
	// The second writer must signal contention before waiting for admission.
	deadline := time.Now().Add(time.Second)
	for !db.wal.contended.Load() {
		if time.Now().After(deadline) {
			close(release)
			<-done
			<-done
			t.Fatal("second writer did not signal contention")
		}
		time.Sleep(time.Millisecond)
	}
	read := make(chan bool, 1)
	go func() { db.Search(v, 1); _, _, ok := db.Get("base"); read <- ok }()
	select {
	case ok := <-read:
		if !ok {
			t.Error("committed row lost")
		}
	case <-time.After(time.Second):
		t.Error("second writer blocked reads behind WAL flush")
	}
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}
