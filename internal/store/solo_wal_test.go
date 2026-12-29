package store

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// Fake time separates group formation from filesystem and scheduler jitter.
func TestSoloWALGroupWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wal")
	synctest.Test(t, func(t *testing.T) {
		wal, err := OpenWal(path)
		if err != nil {
			t.Fatal(err)
		}
		defer wal.Close()
		wal.smallBatch = true
		flush := func(want time.Duration) {
			t.Helper()
			started := time.Now()
			if err := wal.FlushAsync(); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(started); elapsed != want {
				t.Fatalf("group delay %v, want %v", elapsed, want)
			}
		}
		flush(time.Millisecond)
		flush(time.Millisecond)
		flush(0)
		flush(0)
		if wal.SyncCount() != 4 {
			t.Fatal("skipped sync")
		}
		// A waiting writer restores the group window. Schedule its peer
		// inside that window and verify a single sync acknowledges both.
		wal.contended.Store(true)
		done := make(chan error, 1)
		go func() { done <- wal.FlushAsync() }()
		synctest.Wait()
		time.Sleep(250 * time.Microsecond)
		flush(0)
		if err := <-done; err != nil || wal.SyncCount() != 5 {
			t.Fatalf("syncs=%d err=%v", wal.SyncCount(), err)
		}
		for range 8 {
			flush(time.Millisecond)
		}
		flush(0)
		wal.full.Store(true)
		if err := wal.FlushAsync(); !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("solo error: %v", err)
		}
	})
}

func TestMultiWALGroupWindow(t *testing.T) {
	for _, waiting := range []int{1, 2} {
		testWALGroupWindow(t, waiting)
	}
}

func testWALGroupWindow(t *testing.T, waiting int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wal")
	synctest.Test(t, func(t *testing.T) {
		w, err := OpenWal(path)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		w.smallBatch = true
		started, release := make(chan struct{}), make(chan struct{})
		w.writer = bufio.NewWriter(&stalledFlush{w.file, started, release})
		if err := w.WriteEntryNoFlush(OpDelete, "old", nil, nil, FileLocation{}); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 8)
		send := func() { go func() { done <- w.FlushAsync() }() }
		drain := func(n int) {
			t.Helper()
			for range n {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
		}
		send()
		send()
		<-started
		// Additional writers reached admission during this pair's sync.
		w.waiters.Store(int32(waiting))
		w.contended.Store(true)
		close(release)
		drain(2)
		w.waiters.Store(0)
		send()
		send()
		synctest.Wait()
		if w.SyncCount() != 1 {
			t.Fatal("flushed second pair before queued peers could join")
		}
		time.Sleep(250 * time.Microsecond)
		arrival := time.Now()
		for range waiting {
			send()
		}
		drain(2 + waiting)
		if w.SyncCount() != 2 || time.Since(arrival) != 0 {
			t.Fatalf("group of %d did not sync immediately", 2+waiting)
		}
		// No more peers: the deadline belongs to the first arrival.
		start := time.Now()
		send()
		time.Sleep(750 * time.Microsecond)
		send()
		drain(2)
		if d := time.Since(start); d != time.Millisecond {
			t.Fatalf("group delay %v", d)
		}
		// A partial group must restore immediate pairing.
		start = time.Now()
		send()
		send()
		drain(2)
		if time.Since(start) != 0 || w.SyncCount() != 4 {
			t.Fatalf("pairing not restored, syncs=%d", w.SyncCount())
		}
	})
}

func TestMultiWALSlowGroups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wal")
	synctest.Test(t, func(t *testing.T) {
		w, err := OpenWal(path)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		w.smallBatch = true
		done := make(chan error, 4)
		send := func() { go func() { done <- w.FlushAsync() }() }
		drain := func(n int) {
			t.Helper()
			for range n {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
		}
		stall := func(delay time.Duration) {
			t.Helper()
			started, release := make(chan struct{}), make(chan struct{})
			w.writer = bufio.NewWriter(&stalledFlush{w.file, started, release})
			if err := w.WriteEntryNoFlush(OpDelete, "old", nil, nil, FileLocation{}); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			send()
			send()
			<-started
			elapsed := time.Since(start)
			w.waiters.Store(2)
			time.Sleep(4 * time.Millisecond)
			early := len(done)
			close(release)
			drain(2)
			w.waiters.Store(0)
			if early != 0 || elapsed != delay {
				t.Fatalf("early replies=%d, delay=%v, want %v", early, elapsed, delay)
			}
		}
		stall(0)
		stall(time.Millisecond) // One slow group is insufficient.
		send()
		send()
		time.Sleep(3 * time.Millisecond)
		arrival := time.Now()
		send()
		send()
		drain(4)
		if w.SyncCount() != 3 || time.Since(arrival) != 0 {
			t.Fatal("late peers did not share an immediate sync")
		}

		// A fast group resets the signal. After another slow streak
		// the first lone writer pays the longer window only once.
		stall(time.Millisecond)
		stall(time.Millisecond)
		for _, want := range []time.Duration{4 * time.Millisecond, time.Millisecond} {
			start := time.Now()
			send()
			drain(1)
			if elapsed := time.Since(start); elapsed != want {
				t.Fatalf("solo delay %v, want %v", elapsed, want)
			}
		}
	})
}

func TestMultiWALAdmission(t *testing.T) {
	db := &Levara{wal: &WAL{smallBatch: true}}
	db.wal.admission.Lock()
	done := make(chan struct{}, 3)
	for range cap(done) {
		go func() {
			db.lockMutation()
			db.unlockMutation()
			done <- struct{}{}
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for db.wal.waiters.Load() != 3 {
		if time.Now().After(deadline) {
			db.wal.admission.Unlock()
			t.Fatal("writers not counted at admission")
		}
		time.Sleep(time.Millisecond)
	}
	db.wal.admission.Unlock()
	for range cap(done) {
		<-done
	}
	if n := db.wal.waiters.Load(); n != 0 {
		t.Fatalf("%d waiters after release", n)
	}
}

func writeTestManager() *CollectionManager {
	return &CollectionManager{
		collections: make(map[string]*Levara),
		lazy:        &lazyState{lastUse: make(map[string]*atomic.Int64)},
	}
}

func TestMultiWALProjectTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		add := func(cm *CollectionManager, name string) *projectWrites {
			cm.collections[name] = &Levara{wal: &WAL{smallBatch: true}}
			cm.trackLocked(name)
			return cm.collections[name].writes
		}
		cm := writeTestManager()
		a := add(cm, "a")
		for range maxPending {
			a.enter()
		}
		if len(a.slots.free) != 1 || a.slots.demand != 1 {
			t.Fatal("one project must share one of two slots")
		}
		b := add(cm, "b")
		b.enter()
		defer b.leave()
		other := add(writeTestManager(), "a")
		other.enter()
		other.leave()
		next := add(cm, "c")
		acquire := func(w *projectWrites) chan struct{} {
			done := make(chan struct{})
			go func() { w.enter(); close(done) }()
			return done
		}
		waiting, overflow := acquire(next), acquire(a)
		for range maxPending - 1 {
			a.leave()
		}
		synctest.Wait()
		select {
		case <-waiting:
			t.Fatal("admitted a third project")
		case <-overflow:
			t.Fatal("busy project exceeded its turn")
		default:
		}
		a.leave()
		<-waiting
		next.leave()
		<-overflow
		a.leave()
	})
}

func TestMultiWALSyncLimit(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		cm := writeTestManager()
		for _, name := range []string{"a", "b", "c"} {
			wal, err := OpenWal(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			defer wal.Close()
			wal.smallBatch = true
			cm.collections[name] = &Levara{wal: wal}
			cm.trackLocked(name)
		}
		a, b, c := cm.collections["a"].wal, cm.collections["b"].wal, cm.collections["c"].wal
		if cap(a.syncs) != 2 || a.syncs != b.syncs || a.syncs != c.syncs {
			t.Fatal("expected two shared sync permits")
		}
		a.syncs <- struct{}{}
		b.syncs <- struct{}{}
		done := make(chan error, 1)
		go func() { _, err := c.flushSync(); done <- err }()
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("third sync bypassed the limit")
		}
		<-a.syncs
		if err := <-done; err != nil || len(a.syncs) != 1 {
			t.Fatalf("sync failed or leaked a permit: %v", err)
		}
		<-b.syncs
		if err := c.file.Close(); err != nil {
			t.Fatal(err)
		}
		var pathErr *os.PathError
		if _, err := c.flushSync(); !errors.Is(err, os.ErrClosed) || !errors.As(err, &pathErr) || len(a.syncs) != 0 {
			t.Fatalf("lost sync error or leaked a permit: %v", err)
		}
	})
}

func TestMultiWALProjectBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cm := writeTestManager()
		slots := &cm.lazy.writeSlots
		entered := make(chan *projectWrites, 16)
		for letter := range 16 {
			name := string(rune('a' + letter))
			cm.collections[name] = &Levara{wal: &WAL{smallBatch: true}}
			cm.trackLocked(name)
		}
		check := func(n int, falling bool) {
			t.Helper()
			synctest.Wait()
			want := min(2, n)
			if n >= 12 || (falling && n > 8) {
				want = 3
			}
			if slots.demand != n || slots.expanded != (want == 3) || len(entered) != want || len(slots.free) != max(0, 2-n) {
				t.Fatalf("want %d projects, got demand %d, admitted %d, free %d", n, slots.demand, len(entered), len(slots.free))
			}
		}
		for range 3 {
			n := 0
			for _, db := range cm.collections {
				go func() { db.writes.enter(); entered <- db.writes }()
				n++
				check(n, false)
			}
			for n > 0 {
				w := <-entered
				w.leave()
				n--
				check(n, true)
				if n == 9 { // A rebound inside the band must keep the extra permit.
					go func() { w.enter(); entered <- w }()
					check(n+1, true)
					(<-entered).leave()
					check(n, true)
				}
			}
		}
	})
}

func TestMultiWALNeighborTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cm := writeTestManager()
		s := &cm.lazy.writeSlots
		var writers []*projectWrites
		for i := range 7 {
			name := string(rune('a' + i))
			cm.collections[name] = &Levara{wal: &WAL{smallBatch: true}}
			cm.trackLocked(name)
			writers = append(writers, cm.collections[name].writes)
		}
		entered := make(chan int, len(writers))
		start := func(i int) {
			go func() { writers[i].enter(); entered <- i }()
			synctest.Wait()
		}
		expect := func(i int) {
			t.Helper()
			synctest.Wait()
			if len(entered) != 1 || <-entered != i {
				t.Fatalf("expected only project %d to enter", i)
			}
		}
		// Five hot projects complete three turns while 5 sits out.
		writers[5].enter()
		writers[5].leave()
		for i := range 5 {
			start(i)
			if i < 2 {
				expect(i)
			}
		}
		for i := range 3 {
			writers[i].leave()
			expect(i + 2)
			start(i)
		}
		start(5)
		writers[3].leave()
		expect(5) // idle project bypasses 0, 1 and 2
		start(6)
		writers[4].leave()
		expect(0) // another idle arrival must not bypass again
		writers[5].leave()
		expect(1)
		writers[0].leave()
		expect(2)
		writers[1].leave()
		expect(6)
		writers[2].leave()
		writers[6].leave()
		// After draining, the next burst must stay FIFO even though every
		// project has missed several turns. Nobody has rejoined yet.
		for i := range 6 {
			start(i)
			if i < 2 {
				expect(i)
			}
		}
		for i := range 6 {
			writers[i].leave()
			if i < 4 {
				expect(i + 2)
			}
		}
		if s.demand != 0 || s.handoff != nil || len(s.free) != 2 {
			t.Fatal("project turn leaked")
		}
	})
}

func TestMultiWALNeighborLongQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cm := writeTestManager()
		entered := make(chan *projectWrites, 9)
		start := func(w *projectWrites) {
			go func() { w.enter(); entered <- w }()
			synctest.Wait()
		}
		var writers [9]*projectWrites
		for i := range writers {
			name := string(rune('a' + i))
			cm.collections[name] = &Levara{wal: &WAL{smallBatch: true}}
			cm.trackLocked(name)
			writers[i] = cm.collections[name].writes
		}
		for _, w := range writers[:7] {
			start(w)
		}
		for range 3 {
			w := <-entered
			w.leave()
			start(w)
		}
		start(writers[7])
		if cm.lazy.writeSlots.handoff != nil {
			t.Fatal("three releases are too few to bypass seven busy projects")
		}
		(<-entered).leave()
		synctest.Wait()
		start(writers[8])
		if cm.lazy.writeSlots.handoff == nil {
			t.Fatal("four releases should qualify at demand eight")
		}
		for range 8 {
			(<-entered).leave()
		}
	})
}

func TestMultiWALProjectTurnover(t *testing.T) {
	cm := writeTestManager()
	for letter := range 16 {
		name := string(rune('a' + letter))
		cm.collections[name] = &Levara{wal: &WAL{smallBatch: true}}
		cm.trackLocked(name)
	}
	var wg sync.WaitGroup
	for _, db := range cm.collections {
		for range 4 {
			wg.Go(func() {
				for range 128 {
					db.writes.enter()
					db.writes.leave()
				}
			})
		}
	}
	wg.Wait()
	if slots := &cm.lazy.writeSlots; slots.demand != 0 || len(slots.free) != 2 {
		t.Fatal("unbalanced permits after concurrent project turnover")
	}
}

type walMetadata func()

func (f walMetadata) MarshalJSON() ([]byte, error) {
	f()
	return []byte("{}"), nil
}

func TestMultiWALWriteLifecycle(t *testing.T) {
	db, err := NewLevara(2, filepath.Join(t.TempDir(), "meta.bin"), DefaultHNSWConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cm := writeTestManager()
	cm.collections["a"] = db
	cm.trackLocked("a")
	if db.writes != nil {
		t.Fatal("limited a regular WAL")
	}
	db.wal.smallBatch = true
	cm.trackLocked("a")
	check := func() {
		t.Helper()
		if cm.lazy.writeSlots.demand != 0 || len(cm.lazy.writeSlots.free) != 2 {
			t.Fatal("occupied slot during metadata encoding or after return")
		}
	}
	meta := walMetadata(func() {
		check()
		if err := db.Insert("nested", []float32{0, 1}, nil); err != nil {
			t.Fatal(err)
		}
	})
	if err := db.Insert("a", []float32{1, 0}, meta); err != nil {
		t.Fatal(err)
	}
	if errs := db.BatchInsert([]BatchItem{{ID: "b", Vector: []float32{1, 0}, Data: meta}}); len(errs) != 0 {
		t.Fatal(errs)
	}
	check()
	if err := db.Delete("missing"); err == nil {
		t.Fatal("missing delete succeeded")
	}
	check()
	if errs := db.BatchDelete([]string{"a", "b"}); len(errs) != 0 {
		t.Fatal(errs)
	}
	check()
	started, release := make(chan struct{}), make(chan struct{})
	db.wal.writer = bufio.NewWriter(&stalledFlush{db.wal.file, started, release})
	done := make(chan error, 1)
	go func() { done <- db.Insert("slow", []float32{1, 0}, nil) }()
	<-started
	occupied, early := cm.lazy.writeSlots.demand, len(done)
	close(release)
	if err := <-done; err != nil || occupied != 1 || early != 0 {
		t.Fatalf("slot count %d, early replies %d, result %v", occupied, early, err)
	}
	check()
	db.wal.full.Store(true)
	if err := db.Insert("full", []float32{1, 0}, nil); !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	check()
}

func TestMultiWALCountWhileNeighborBusy(t *testing.T) {
	cm := lazyFixture(t, true)
	old, release, err := cm.Acquire("a")
	if err != nil {
		t.Fatal(err)
	}
	waitSnapshotIndexReady(t, old, 10*time.Second)
	release()
	if n, err := cm.EvictIdle(time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("eviction: %d, %v", n, err)
	}
	current, release, err := cm.Acquire("a")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if current.writes == nil {
		t.Fatal("reopened small WAL has no admission queue")
	}
	// A count change must not require every other handle to drain.
	_, release, err = cm.Acquire("b")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		for range 6 {
			if err := cm.Insert("a", "new", []float32{0, 1}, nil); err != nil {
				done <- err
				return
			}
			if err := cm.Delete("a", "new"); err != nil {
				done <- err
				return
			}
		}
		done <- cm.Insert("a", "new", []float32{0, 1}, nil)
	}()
	select {
	case err = <-done:
		release()
	case <-time.After(3 * time.Second):
		release()
		<-done
		t.Fatal("count update waited on another project")
	}
	if err != nil {
		t.Fatal(err)
	}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for range 100 {
			cm.GetMeta("a")
		}
	}()
	for range 100 {
		cm.refreshRecordCount("a", current)
	}
	<-readDone
	cm.refreshRecordCount("a", old)
	if got := cm.GetMeta("a").RecordCount; got != 2 {
		t.Fatalf("late count overwrote the new handle: %d", got)
	}
}
