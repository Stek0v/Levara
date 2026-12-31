package main

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

func TestAccessWriterDrainsFiberBuffers(t *testing.T) {
	r, p := io.Pipe()
	defer r.Close()
	w := newAccessWriter(p)
	line := []byte("a")
	w.Write(line)
	line[0] = 'b'
	w.Write(line)
	if err := w.close(); err != context.DeadlineExceeded {
		t.Fatalf("stalled output: %v", err)
	}
	go func() {
		w.close()
		w.Write([]byte("c")) // late request during shutdown
		p.Close()
	}()
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "abc" {
		t.Fatalf("log %q, err %v", got, err)
	}
}

func TestAccessWriterSlowFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, p := io.Pipe()
		defer r.Close()
		defer p.Close()
		w := newAccessWriter(p)
		if _, err := w.Write([]byte("a")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait() // timer is blocked writing "a" to the pipe

		for _, line := range []string{"b", "c"} {
			if !w.mu.TryLock() {
				t.Fatal("buffered requests blocked by the previous flush")
			}
			w.mu.Unlock()
			if _, err := w.Write([]byte(line)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
		}
		done := make(chan error, 1)
		go func() { done <- w.close() }()
		var got [3]byte
		if _, err := io.ReadFull(r, got[:]); err != nil || string(got[:]) != "abc" {
			t.Fatalf("log %q, err %v", got, err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
