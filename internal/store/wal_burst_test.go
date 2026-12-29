package store

import (
	"testing"
	"testing/synctest"
)

func TestMultiWALLateBurstArrival(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cm := writeTestManager()
		cm.collections["a"] = &Levara{wal: &WAL{smallBatch: true}}
		cm.trackLocked("a")
		s := &cm.lazy.writeSlots
		entered := make(chan int, 13)
		var last [13]uint64
		start := func(i int) {
			go func() { s.acquire(last[i]); entered <- i }()
			synctest.Wait()
		}
		release := func(i int) {
			last[i] = s.release()
			synctest.Wait()
		}
		expect := func(want int) {
			t.Helper()
			if got := <-entered; got != want {
				t.Errorf("admitted %d, want %d", got, want)
			}
		}

		// Everyone writes once per burst. Prior idle turns cannot move
		// an initial arrival ahead of the queue in the second burst.
		for range 2 {
			for i := range 7 {
				start(i)
			}
			expect(0)
			expect(1)
			release(0)
			expect(2)
			release(1)
			expect(3)
			start(7) // only two releases in this burst
			release(2)
			expect(4)
			start(8) // three releases, nobody has rejoined
			release(3)
			expect(8)
			for i := 5; i <= 7; i++ {
				release(i - 1)
				expect(i)
			}
			release(7)
			release(8)
			if s.demand != 0 || s.handoff != nil || len(s.free) != 2 {
				t.Fatal("burst leaked a permit")
			}
		}
		// After shrinking from three slots to two at demand eight, a
		// late arrival still qualifies. It must not restore the third slot.
		for i := range 12 {
			start(i)
		}
		expect(0)
		expect(1)
		expect(2)
		for i := range 3 {
			release(i)
			expect(i + 3)
		}
		release(3)
		start(12)
		if len(entered) != 0 || s.expanded {
			t.Fatal("late arrival bypassed slot retirement")
		}
		release(4)
		expect(12)
		release(5)
		expect(6)
		release(12)
		for i := 7; i < 12; i++ {
			expect(i)
			release(i - 1)
		}
		release(11)
	})
}
