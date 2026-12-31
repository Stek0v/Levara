package http

import (
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/memoryindex"
)

func TestPersonalIdleIndexCommitAndDeadline(t *testing.T) {
	ctx := t.Context()
	commits := make(chan struct{}, 1)
	var statements atomic.Int64
	var deadlines atomic.Int64
	db, err := driver.Open("file:"+filepath.Join(t.TempDir(), "jobs.db")+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)", func(c *sqlite3.Conn) error {
		c.WALHook(func(_ *sqlite3.Conn, schema string, pages int) error {
			select {
			case commits <- struct{}{}:
			default:
			}
			return nil
		})
		return c.Trace(sqlite3.TRACE_STMT, func(_ sqlite3.TraceEvent, _ any, sql any) error {
			statements.Add(1)
			if query, ok := sql.(string); ok && strings.Contains(query, "MIN(next_run_at)") {
				deadlines.Add(1)
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	SetDBProvider(DBSQLite)
	defer SetDBProvider(DBPostgres)
	if err := MigrateSchema(db); err != nil {
		t.Fatal(err)
	}
	queue, err := memoryindex.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	queue.SetCommitSignal(commits)
	cm, err := store.NewCollectionManagerWithOptions(2, t.TempDir(), store.CollectionManagerOptions{Lazy: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.Close()

	// Obsolete upserts exercise real SQL transitions without an encoder.
	job := func(id string) memoryindex.Job {
		return memoryindex.Job{ID: id, MemoryID: id, Operation: "upsert_vector", Digest: id, Collection: "main", OwnerID: "owner"}
	}
	claim := func(id string) memoryindex.Job {
		t.Helper()
		if _, err := queue.Enqueue(ctx, job(id)); err != nil {
			t.Fatal(err)
		}
		j, ok, err := queue.Claim(ctx)
		if err != nil || !ok || j.ID != id {
			t.Fatalf("claim %s: %+v %v", id, j, err)
		}
		return j
	}
	if err := queue.Finish(ctx, claim("manual"), errors.New("failed"), 1, 0); err != nil {
		t.Fatal(err)
	}
	claim("interrupted")
	parked := claim("parked")
	due := time.Now().Add(250 * time.Millisecond)
	if err := queue.Defer(ctx, parked, due, 5); err != nil {
		t.Fatal(err)
	}
	// Simulate process restart without any in-memory notification.
	select {
	case <-commits:
	default:
		t.Fatal("WAL hook did not fire")
	}
	cfg := APIConfig{DB: db, Collections: cm, MemoryIndexOutbox: queue, PersonalMemoryWriter: make(chan struct{}, 1), PersonalMemoryReady: make(chan struct{}, 1)}
	stop := StartMemoryIndexWorker(cfg, 5*time.Millisecond, 1)
	defer stop()
	idle := func(after int64) {
		t.Helper()
		if !queue.WaitReady(ctx, "main", "owner", 3*time.Second) {
			t.Fatal("indexer did not drain")
		}
		until := time.Now().Add(time.Second)
		for deadlines.Load() <= after && time.Now().Before(until) {
			time.Sleep(time.Millisecond)
		}
		if deadlines.Load() <= after {
			t.Fatal("worker never checked the next retry")
		}
		before := statements.Load()
		time.Sleep(100 * time.Millisecond)
		if delta := statements.Load() - before; delta != 0 {
			t.Fatalf("%d SQL statements while idle", delta)
		}
	}
	idle(1)
	if time.Now().Before(due) {
		t.Fatal("parked job ran early")
	}
	before := deadlines.Load()
	if ok, err := queue.Retry(ctx, "manual", "owner"); err != nil || !ok {
		t.Fatalf("retry %v %v", ok, err)
	}
	idle(before)
	before = deadlines.Load()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := queue.EnqueueTx(ctx, tx, job("delayed")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	idle(before)
	jobs, err := queue.List(ctx, "owner", 10)
	if err != nil || len(jobs) != 4 {
		t.Fatalf("jobs %+v %v", jobs, err)
	}
	for _, j := range jobs {
		if j.Status != memoryindex.Completed {
			t.Fatalf("stranded job %+v", j)
		}
	}
}
