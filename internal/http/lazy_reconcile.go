package http

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

// At most one pending sweep per collection. A search during SQL can
// schedule one follow-up, including when that SQL snapshot is empty.
type lazyReconcileQueue struct {
	db      *sql.DB
	pending chan string
	seen    sync.Map // false while queued, true after a successful non-empty sweep
}

func (q *lazyReconcileQueue) enqueue(collection string) {
	if _, loaded := q.seen.LoadOrStore(collection, false); loaded {
		return
	}
	select {
	case q.pending <- collection:
	default:
		q.seen.CompareAndDelete(collection, false)
	}
}

func (q *lazyReconcileQueue) run(ctx context.Context, interval time.Duration, sweep func(string) bool) {
	var next time.Time
	for {
		var name string
		select {
		case <-ctx.Done():
			return
		case name = <-q.pending:
		}
		// After a miss, batch the next requests for at most one poll
		// interval. No wakeups or retained miss keys while idle.
		if wait := time.Until(next); wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
		// Freeze the batch and release every queued key before taking the
		// SQL snapshot. Searches during the probe can request a follow-up.
		size := 1 + len(q.pending)
		batch := make([]string, 0, size)
		for remaining := size; remaining > 0; remaining-- {
			if q.seen.CompareAndDelete(name, false) {
				batch = append(batch, name)
			}
			if remaining > 1 {
				name = <-q.pending
			}
		}
		if q.emptyBatch(ctx, batch) {
			next = time.Now().Add(interval)
			continue
		}
		for _, name := range batch {
			if ctx.Err() != nil {
				return
			}
			if sweep(name) {
				q.seen.Store(name, true)
			} else {
				next = time.Now().Add(interval)
			}
		}
	}
}

// A vector collection can exist without any live memories. Only a
// successful negative probe may skip the per-collection recovery path.
func (q *lazyReconcileQueue) emptyBatch(ctx context.Context, names []string) bool {
	if len(names) < 2 || q.db == nil {
		return false
	}
	args := make([]any, len(names))
	for i, name := range names {
		args[i] = name
	}
	query := `SELECT EXISTS (SELECT 1 FROM memories WHERE superseded_by='' AND valid_until IS NULL AND collection_name ` + InPlaceholders(len(args), 1) + ")"
	var found bool
	return q.db.QueryRowContext(ctx, query, args...).Scan(&found) == nil && !found
}
