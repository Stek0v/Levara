package main

import (
	"bufio"
	"context"
	"io"
	"log"
	"sync"
	"time"
)

// Per-request file writes compete with WAL sync even on a separate goroutine.
// Batch only diagnostic access lines. A full buffer applies backpressure.
type accessWriter struct {
	mu      sync.Mutex
	flushMu sync.Mutex
	spare   *bufio.Writer
	dst     io.Writer
	buf     *bufio.Writer
	timer   *time.Timer
}

func newAccessWriter(dst io.Writer) *accessWriter {
	return &accessWriter{
		dst:   dst,
		buf:   bufio.NewWriterSize(dst, 64<<10),
		spare: bufio.NewWriterSize(dst, 64<<10),
	}
}

func (w *accessWriter) Write(line []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf == nil {
		return w.dst.Write(line)
	}
	if w.timer == nil {
		w.timer = time.AfterFunc(100*time.Millisecond, w.flush)
	}
	if len(line) > w.buf.Available() {
		w.flushMu.Lock()
		defer w.flushMu.Unlock()
	}
	n, err := w.buf.Write(line)
	if err != nil {
		w.buf.Reset(w.dst)
	}
	return n, err
}

// Swap under mu, then release it before the potentially blocking file write.
// Serialize swaps, overflow writes and shutdown to preserve line order.
func (w *accessWriter) flush() {
	w.mu.Lock()
	if w.buf == nil {
		w.mu.Unlock()
		return
	}
	w.flushMu.Lock()
	w.buf, w.spare = w.spare, w.buf
	w.mu.Unlock()
	if err := w.spare.Flush(); err != nil {
		w.spare.Reset(w.dst)
		log.Printf("HTTP access log: %v", err)
	}
	w.flushMu.Unlock()

	// Keep the timer assigned until the flush finishes. A second timer
	// waiting for the same file under mu would stall buffered requests.
	w.mu.Lock()
	if w.buf != nil && w.buf.Buffered() > 0 {
		w.timer.Reset(100 * time.Millisecond)
	} else {
		w.timer = nil
	}
	w.mu.Unlock()
}

// Fiber calls shutdown hooks after its own timeout. Don't let a stuck file
// prevent the remaining database shutdown steps.
func (w *accessWriter) close() error {
	done := make(chan error, 1)
	go func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.timer != nil {
			w.timer.Stop()
		}
		w.flushMu.Lock()
		defer w.flushMu.Unlock()
		var err error
		if w.buf != nil {
			err = w.buf.Flush()
			w.buf = nil
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Second):
		return context.DeadlineExceeded
	}
}
