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
func openPersonalSQLite(dsn string, wake chan<- struct{}) (*sql.DB, error) {
	return driver.Open(dsn, func(c *sqlite3.Conn) error {
		c.WALHook(func(_ *sqlite3.Conn, schema string, pages int) error {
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

func startPersonalCheckpoints(db *sql.DB, wake <-chan struct{}) func() {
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
				var busy, frames, copied int
				start := time.Now()
				err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &copied)
				if time.Since(start) >= 8*time.Millisecond || busy != 0 || copied < frames {
					retryAfter = time.Now().Add(250 * time.Millisecond)
				}
				if err != nil && ctx.Err() == nil {
					log.Printf("personal SQLite checkpoint: %v", err)
				}
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}
