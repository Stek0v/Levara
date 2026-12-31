package main

import (
	"context"
	"database/sql"
	"log"
	"sync"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

// Personal owns one SQLite database per worker. Keep SQLite's default
// 1000-page trigger, but never do checkpoint I/O on the committing goroutine.
func openPersonalSQLite(dsn string, wake, commits chan<- struct{}) (*sql.DB, error) {
	return openTrackedPersonalSQLite(dsn, wake, commits, nil)
}

func openTrackedPersonalSQLite(dsn string, wake, commits chan<- struct{}, history *personalHistory) (*sql.DB, error) {
	return driver.Open(dsn, func(c *sqlite3.Conn) error {
		// A row update can still roll back. Only wake the indexer once the
		// new queue state is visible to other connections.
		var jobsChanged bool
		if commits != nil {
			c.UpdateHook(func(action sqlite3.AuthorizerActionCode, schema, table string, rowID int64) {
				if history != nil && schema == "main" && table == "personal_history_epoch" {
					history.changed(action, rowID)
				}
				if schema == "main" && table == "memory_index_jobs" {
					jobsChanged = true
				}
			})
			c.RollbackHook(func() { jobsChanged = false })
		}
		c.WALHook(func(_ *sqlite3.Conn, schema string, pages int) error {
			if schema == "main" && jobsChanged {
				jobsChanged = false
				select {
				case commits <- struct{}{}:
				default:
				}
			}
			if schema == "main" && pages >= 1000 {
				select {
				case wake <- struct{}{}:
				default:
				}
			}
			return nil
		})
		return nil
	})
}

// Acquire the connection first. Waiting for the pool must never be part of
// the interval attributed to our checkpoint.
func personalCheckpoint(ctx context.Context, db *sql.DB, history *personalHistory) (retry bool, err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return true, err
	}
	defer conn.Close()
	var busy, frames, copied int
	if history != nil {
		history.checkStamp()
	}
	// Waiting for a connection is cancellable. Once PASSIVE starts, let
	// SQLite report how much it copied even if shutdown is requested.
	err = conn.QueryRowContext(context.WithoutCancel(ctx), "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &copied)
	if history != nil {
		history.afterCheckpoint(err == nil && busy == 0, frames, copied)
	}
	return busy != 0 || copied < frames, err
}

func startPersonalCheckpoints(db *sql.DB, wake <-chan struct{}, history *personalHistory) func() {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		var retryAfter time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
				// Let a foreground burst finish before recycling the WAL.
				// Bound the delay from the first signal even under continuous
				// writes. A pinned snapshot still needs a new commit to retry.
				// A slow PASSIVE pass can overlap the next write, leaving
				// the WAL above the trigger. Avoid a sync loop on every
				// commit. Keep a pending wake and bound the extra delay.
				delay := max(8*time.Millisecond, time.Until(retryAfter))
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				select {
				case <-wake:
				default:
				}
				start := time.Now()
				retry, err := personalCheckpoint(ctx, db, history)
				if elapsed := time.Since(start); elapsed >= 8*time.Millisecond || retry || err != nil {
					// Fast writers can fill several WALs in 250 ms. After a
					// verified pass, budget at least two pass durations for
					// foreground work. Back off fully for pinned readers.
					delay := 250 * time.Millisecond
					if history != nil && err == nil && !retry {
						delay = min(delay, max(64*time.Millisecond, 2*elapsed))
					}
					retryAfter = time.Now().Add(delay)
				}
				if err != nil && ctx.Err() == nil {
					log.Printf("personal SQLite checkpoint: %v", err)
				}
			}
		}
	})
	return sync.OnceFunc(func() {
		cancel()
		wg.Wait()
		if history != nil {
			history.checkStamp()
			if history.pending && history.revision.Load() > 0 {
				// Only the pool wait is bounded. An incomplete final
				// PASSIVE leaves the receipt unavailable, without retries.
				final, release := context.WithTimeout(context.Background(), 8*time.Millisecond)
				defer release()
				_, _ = personalCheckpoint(final, db, history)
			}
		}
	})
}
