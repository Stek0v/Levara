// priority.go — P4: embedder admission control.
//
// One shared embed client serves latency-sensitive foreground calls
// (search query vectors, memory recall) and throughput-oriented
// background batches (cognify corpus embedding). Against a
// single-worker upstream the background flood queues ahead of
// foreground requests and query embedding times out (observed live:
// 20s timeouts while cognify ran). The gate gives foreground requests
// queue priority and bounds admitted EmbedTexts operations. A query waits
// for already admitted operations, whose batches may run concurrently.
package embed

import (
	"context"
	"sync"
	"time"
)

// PriorityGate bounds admitted EmbedTexts operations and lets foreground
// requests jump past waiting background requests. It does not preempt
// requests already sent to the upstream — those finish first by design.
type PriorityGate struct {
	mu         sync.Mutex
	cond       *sync.Cond
	inflight   int
	max        int
	bgWaiting  int
	fgWaiting  int
	closed     bool
	personal   bool
	bgActive   bool
	bypasses   int
	lastSearch time.Time
}

// NewPriorityGate allows at most max concurrent EmbedTexts operations; background
// requests additionally pause whenever a foreground request is waiting.
func NewPriorityGate(max int) *PriorityGate {
	if max < 1 {
		max = 1
	}
	g := &PriorityGate{max: max}
	g.cond = sync.NewCond(&g.mu)
	return g
}

// NewPersonalPriorityGate shares a local encoder between interactive
// searches and a single indexer. A running batch never blocks admission
// of the first search. New batches yield until searches drain.
func NewPersonalPriorityGate() *PriorityGate {
	g := NewPriorityGate(2)
	g.personal = true
	return g
}

// AllowIndexPair keeps the next non-preemptible unit small during a
// conversation. An HTTP array can occupy both llama.cpp slots even
// though admission counts it as one operation. No timer or sleep on idle.
func (c *Client) AllowIndexPair() bool {
	return c.SearchQuietFor(2 * time.Second)
}

// SearchQuietFor reports whether foreground admission has been idle for the window.
func (c *Client) SearchQuietFor(window time.Duration) bool {
	g := c.gate
	if g == nil || !g.personal {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fgWaiting == 0 && g.inflight == 0 && time.Since(g.lastSearch) >= window
}

func (g *PriorityGate) canStart(background bool) bool {
	if g.inflight >= g.max {
		return false
	}
	if g.personal {
		if g.bgActive {
			return !background
		}
		// After four overtakes reserve the next free slot for the indexer,
		// even under a continuous stream of overlapping searches.
		if g.bgWaiting > 0 && g.bypasses >= 4 {
			return background
		}
		if background && g.inflight > 0 {
			return false
		}
	}
	return !background || g.fgWaiting == 0
}

// acquire blocks until the request may proceed. background requests yield
// to any waiting foreground request first.
func (g *PriorityGate) acquire(ctx context.Context, background bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if background {
		g.bgWaiting++
	} else {
		g.fgWaiting++
	}
	var stop func() bool
	for {
		if g.closed {
			g.doneWaiting(background)
			return context.Canceled
		}
		if ctx.Err() != nil {
			g.doneWaiting(background)
			g.cond.Broadcast()
			return ctx.Err()
		}
		if g.canStart(background) {
			if g.personal && background {
				g.bgActive = true
				g.bypasses = 0
			} else if g.personal && g.bgWaiting > 0 && g.bypasses < 4 {
				g.bypasses++
			}
			g.inflight++
			g.doneWaiting(background)
			if g.personal && background && g.fgWaiting > 0 {
				g.cond.Broadcast()
			}
			return nil
		}
		if stop == nil && ctx.Done() != nil {
			// A stalled provider may hold every slot beyond this caller's
			// deadline. Synchronize cancellation with entering Wait.
			stop = context.AfterFunc(ctx, func() {
				g.mu.Lock()
				g.cond.Broadcast()
				g.mu.Unlock()
			})
			defer stop()
		}
		g.cond.Wait()
	}
}

func (g *PriorityGate) doneWaiting(background bool) {
	if background {
		g.bgWaiting--
		if g.bgWaiting == 0 {
			g.bypasses = 0
		}
	} else {
		g.fgWaiting--
	}
}

// release frees a slot acquired by a successful acquire.
func (g *PriorityGate) release(background bool) {
	g.mu.Lock()
	if background {
		g.bgActive = false
	} else if g.personal {
		g.lastSearch = time.Now()
	}
	g.inflight--
	g.cond.Broadcast()
	g.mu.Unlock()
}

// waitingForeground reports parked foreground waiters (test/diagnostic hook).
func (g *PriorityGate) waitingForeground() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fgWaiting
}

// Close wakes every waiter (used on shutdown).
func (g *PriorityGate) Close() {
	g.mu.Lock()
	g.closed = true
	g.cond.Broadcast()
	g.mu.Unlock()
}

// gate wraps a client's EmbedTexts with admission control. The parent
// client holds the gate; foreground is the default, WithBackground
// returns a copy whose requests are marked background.
func (c *Client) acquireGate(ctx context.Context) (func(), error) {
	if c.gate == nil {
		return func() {}, nil
	}
	background := c.background
	if err := c.gate.acquire(ctx, background); err != nil {
		return nil, err
	}
	return func() { c.gate.release(background) }, nil
}

// WithPriorityGate attaches a shared admission gate. The client keeps
// foreground status.
func (c *Client) WithPriorityGate(g *PriorityGate) *Client {
	cp := *c
	cp.gate = g
	cp.background = false
	return &cp
}

// WithBackground returns a copy whose admission yields to waiting foreground
// operations. Batch concurrency remains local to each EmbedTexts call.
func (c *Client) WithBackground() *Client {
	cp := *c
	cp.background = true
	return &cp
}

// BackgroundConcurrency reports min(gate capacity, client batch concurrency),
// or zero without a gate. It is not an aggregate background request limit.
func (c *Client) BackgroundConcurrency() int {
	if c == nil || c.gate == nil {
		return 0
	}
	if c.concurrency < c.gate.max {
		return c.concurrency
	}
	return c.gate.max
}
