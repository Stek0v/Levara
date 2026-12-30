package main

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestPersonalSQLiteCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "project.db")
	wake := make(chan struct{}, 1)
	db, err := openPersonalSQLite("file:"+path+"?_pragma=journal_mode(WAL)&_txlock=immediate", wake, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE payload(v BLOB)"); err != nil {
		t.Fatal(err)
	}
	if len(wake) != 0 {
		t.Fatal("checkpoint below threshold")
	}
	// The first connection stays checked out so a second one must also
	// install the hook. A full signal channel must not block COMMIT.
	first, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	const insert = "INSERT INTO payload VALUES(zeroblob(5000000))"
	if _, err := first.ExecContext(t.Context(), insert); err != nil {
		t.Fatal(err)
	}
	if len(wake) != 1 {
		t.Fatal("missing signal")
	}
	<-wake
	if _, err := db.Exec(insert); err != nil {
		t.Fatal(err)
	}
	if len(wake) != 1 {
		t.Fatal("second connection did not signal")
	}
	if _, err := db.Exec("INSERT INTO payload VALUES(NULL)"); err != nil {
		t.Fatal(err)
	}
	size := func() int64 {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	if size() >= 5000000 {
		t.Fatal("checkpoint ran on committing connection")
	}
	stop := startPersonalCheckpoints(db, wake, nil)
	defer stop()
	deadline := time.Now().Add(5 * time.Second)
	for size() < 10000000 {
		if time.Now().After(deadline) {
			t.Fatal("background checkpoint did not copy WAL")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	var n int
	if err := db.QueryRow("SELECT count(v) FROM payload").Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows=%d err=%v", n, err)
	}
}

func TestPersonalSQLiteCheckpointBurst(t *testing.T) {
	wake := make(chan struct{}, 1)
	db, err := openPersonalSQLite(":memory:", wake, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	synctest.Test(t, func(t *testing.T) {
		signals := make(chan struct{}, 1)
		stop := startPersonalCheckpoints(db, signals, nil)
		defer stop()
		signals <- struct{}{}
		synctest.Wait()
		time.Sleep(7 * time.Millisecond)
		if db.Stats().WaitCount != 0 {
			t.Fatal("checkpoint ran inside burst")
		}
		signals <- struct{}{}
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		if db.Stats().WaitCount != 1 || len(signals) != 0 {
			t.Fatal("second signal extended the deadline or escaped coalescing")
		}
	})
}

func TestPersonalSQLiteStopWithBusyPool(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "project.db") + "?_pragma=journal_mode(WAL)"
	wake := make(chan struct{}, 1)
	db, err := openPersonalSQLite(dsn, wake, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), "CREATE TABLE payload AS SELECT zeroblob(5000000) AS v"); err != nil {
		t.Fatal(err)
	}
	stop := startPersonalCheckpoints(db, wake, nil)
	defer stop()
	deadline := time.Now().Add(5 * time.Second)
	for db.Stats().WaitCount == 0 {
		if time.Now().After(deadline) {
			t.Fatal("checkpoint did not request the busy connection")
		}
		time.Sleep(time.Millisecond)
	}
	done := make(chan struct{})
	go func() { stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		conn.Close()
		t.Fatal("stop blocked on the connection pool")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openPersonalSQLite(dsn, wake, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var n int
	if err := reopened.QueryRow("SELECT length(v) FROM payload").Scan(&n); err != nil || n != 5000000 {
		t.Fatalf("reopened length=%d err=%v", n, err)
	}
}

func TestPersonalSQLiteSlowCheckpointCoalescesRetry(t *testing.T) {
	testCheckpointDelay(t, false, 250*time.Millisecond)
}

func TestPersonalSQLiteVerifiedCheckpointDelay(t *testing.T) {
	testCheckpointDelay(t, true, 64*time.Millisecond)
}

func testCheckpointDelay(t *testing.T, tracked bool, delay time.Duration) {
	synctest.Test(t, func(t *testing.T) {
		wake := make(chan struct{}, 1)
		path := filepath.Join(t.TempDir(), "project.db")
		db, err := openPersonalSQLite("file:"+path+"?_pragma=journal_mode(WAL)", wake, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		first, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := first.ExecContext(t.Context(), "CREATE TABLE payload(v BLOB)"); err != nil {
			t.Fatal(err)
		}
		var history *personalHistory
		if tracked {
			history = takePersonalHistory(path, path+".receipt")
			history.revision.Store(1)
		}
		stop := startPersonalCheckpoints(db, wake, history)
		defer stop()
		wake <- struct{}{}
		time.Sleep(25 * time.Millisecond)
		synctest.Wait()
		if db.Stats().WaitCount != 1 {
			t.Fatal("first checkpoint did not wait for the connection")
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		second, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer second.Close()
		wake <- struct{}{}
		synctest.Wait()
		time.Sleep(delay - 10*time.Millisecond)
		synctest.Wait()
		if db.Stats().WaitCount != 1 {
			t.Fatal("slow checkpoint caused an immediate retry")
		}
		wake <- struct{}{}
		time.Sleep(11 * time.Millisecond)
		synctest.Wait()
		if db.Stats().WaitCount != 2 || len(wake) != 0 {
			t.Fatal("retry postponed by a later commit or wake not coalesced")
		}
		stop()
	})
}

func TestPersonalSQLiteQueueCommit(t *testing.T) {
	commits := make(chan struct{}, 1)
	db, err := openPersonalSQLite("file:"+t.TempDir()+"/test.db?_pragma=journal_mode(WAL)", nil, commits)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE memory_index_jobs(id INTEGER PRIMARY KEY)")
	exec("BEGIN")
	exec("INSERT INTO memory_index_jobs VALUES (1)")
	if len(commits) != 0 {
		t.Fatal("uncommitted job woke worker")
	}
	exec("ROLLBACK")
	exec("CREATE TABLE unrelated(id INTEGER)")
	if len(commits) != 0 {
		t.Fatal("rollback or unrelated DDL woke worker")
	}
	exec("INSERT INTO memory_index_jobs VALUES (1)")
	exec("INSERT INTO memory_index_jobs VALUES (2)")
	if len(commits) != 1 {
		t.Fatal("missed committed jobs")
	}
	<-commits
	exec("UPDATE memory_index_jobs SET id=3 WHERE id=2")
	if len(commits) != 1 {
		t.Fatal("missed retry")
	}
}
