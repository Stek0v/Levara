package http

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestLazyReconcileQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		q := lazyReconcileQueue{pending: make(chan string, 2)}
		var a, b atomic.Int32
		q.enqueue("a")
		go q.run(ctx, time.Second, func(name string) bool {
			if name == "a" {
				q.enqueue("a") // a search raced the SQL snapshot
				return a.Add(1) > 1
			}
			b.Add(1)
			return false
		})
		synctest.Wait()
		for range 100 {
			q.enqueue("b")
		}
		synctest.Wait()
		if a.Load() != 1 || b.Load() != 0 {
			t.Fatal(a.Load(), b.Load())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		q.enqueue("a")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if a.Load() != 2 || b.Load() != 1 {
			t.Fatal(a.Load(), b.Load())
		}
		if _, retained := q.seen.Load("b"); retained {
			t.Fatal("retained empty scope")
		}
		q.enqueue("b")
		synctest.Wait()
		q.enqueue("b")
		synctest.Wait()
		cancel()
		synctest.Wait()
		if b.Load() != 2 {
			t.Fatal(a.Load(), b.Load())
		}
	})
}

func TestLazyReconcileQueueFull(t *testing.T) {
	q := lazyReconcileQueue{pending: make(chan string, 1)}
	q.enqueue("busy")
	q.enqueue("retry")
	<-q.pending
	q.enqueue("retry")
	select {
	case name := <-q.pending:
		if name != "retry" {
			t.Fatal(name)
		}
	default:
		t.Fatal("full queue suppressed a later search")
	}
}

func TestLazyReconcileEmptyBatch(t *testing.T) {
	documentHTTPDialects(t, func(t *testing.T, f *documentHTTPFixture) {
		q := lazyReconcileQueue{db: f.db, pending: make(chan string, 128)}
		f.exec(`INSERT INTO memories(id,key,value,collection_name,superseded_by,valid_until) VALUES
			('cold','c','c','other','',NULL),
			('superseded','s','s','a','new',NULL),
			('retired','r','r','b','',CURRENT_TIMESTAMP)`)
		ctx := t.Context()
		if q.emptyBatch(ctx, nil) || q.emptyBatch(ctx, []string{"a"}) {
			t.Fatal("single scope must keep the original recovery path")
		}
		if !q.emptyBatch(ctx, []string{"a", "b", "x' OR 1=1 --", ""}) {
			t.Fatal("unrelated and inactive rows must not force a sweep")
		}
		names := make([]string, cap(q.pending)+1) // includes the first dequeued name
		if !q.emptyBatch(ctx, names) {
			t.Fatal("maximum batch of legacy scopes should be empty")
		}
		f.exec(`INSERT INTO memories(id,key,value,collection_name) VALUES ('global','g','g','')`)
		if q.emptyBatch(ctx, []string{"a", ""}) || q.emptyBatch(ctx, []string{"a", "other"}) {
			t.Fatal("missed a live row in a mixed batch")
		}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if q.emptyBatch(cancelled, []string{"a", "b"}) {
			t.Fatal("failed probe reported an empty batch")
		}
	})
}

func TestLazyReconcileSearchDuringBatch(t *testing.T) {
	documentHTTPDialects(t, func(t *testing.T, f *documentHTTPFixture) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		// Hold the only connection so the empty probe cannot finish until
		// another search has queued a follow-up for the last scope.
		f.db.SetMaxOpenConns(1)
		conn, err := f.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		waiting := f.db.Stats().WaitCount
		q := lazyReconcileQueue{db: f.db, pending: make(chan string, 2)}
		q.enqueue("a")
		q.enqueue("b")
		done := make(chan struct{})
		var swept []string
		go func() {
			defer close(done)
			q.run(ctx, time.Millisecond, func(name string) bool {
				swept = append(swept, name)
				cancel()
				return true
			})
		}()
		for f.db.Stats().WaitCount == waiting && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		q.enqueue("b")
		_ = conn.Close()
		<-done
		if len(swept) != 1 || swept[0] != "b" || ctx.Err() != context.Canceled {
			t.Fatalf("want only the follow-up for b, got %v (%v)", swept, ctx.Err())
		}
	})
}
