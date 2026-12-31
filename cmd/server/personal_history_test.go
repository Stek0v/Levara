//go:build darwin || linux

package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	vectorHttp "github.com/stek0v/levara/internal/http"
)

func TestPersonalHistoryReceipt(t *testing.T) {
	dir := t.TempDir()
	db, path := filepath.Join(dir, "db"), filepath.Join(dir, "hint")
	t.Setenv("LEVARA_PERSONAL_ID", "a")
	if err := os.WriteFile(db, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	h := takePersonalHistory(db, path)
	h.prior.Schema = 5
	h.revision.Store(3)
	h.publish()
	if got := takePersonalHistory(db, path); got.prior.Revision != 3 {
		t.Fatal("missing clean receipt")
	}
	if takePersonalHistory(db, path).prior.Revision != 0 {
		t.Fatal("reused receipt after interrupted open")
	}
	h.publish()
	t.Setenv("LEVARA_PERSONAL_ID", "b")
	if takePersonalHistory(db, path).prior.Revision != 0 {
		t.Fatal("foreign receipt")
	}
	t.Setenv("LEVARA_PERSONAL_ID", "a")
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		h.publish()
		if err := os.WriteFile(db+suffix, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if takePersonalHistory(db, path).prior.Revision != 0 {
			t.Fatal("missed sidecar", suffix)
		}
		if err := os.Remove(db + suffix); err != nil {
			t.Fatal(err)
		}
	}
	h.publish()
	st, err := os.Stat(db)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(db, []byte("edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(db, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if takePersonalHistory(db, path).prior.Revision != 0 {
		t.Fatal("same-size edit with restored mtime")
	}
	h.publish()
	if err = os.Rename(db, db+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(db, []byte("edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if takePersonalHistory(db, path).prior.Revision != 0 {
		t.Fatal("database replaced")
	}
	h.publish()
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("published replaced file")
	}
}

func TestPersonalHistoryOtherWriter(t *testing.T) {
	defer vectorHttp.SetDBProvider(vectorHttp.GetDBProvider())
	vectorHttp.SetDBProvider(vectorHttp.DBSQLite)
	for _, phase := range []string{"last", "interleaved", "rollback", "schema", "checkpoint"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			path, hint := filepath.Join(dir, "db"), filepath.Join(dir, "hint")
			dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_txlock=immediate"
			other, err := sql.Open("sqlite3", dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			if err = other.Ping(); err != nil {
				t.Fatal(err)
			}
			h := takePersonalHistory(path, hint)
			db, err := openTrackedPersonalSQLite(dsn, nil, make(chan struct{}, 1), h)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err = vectorHttp.MigratePersonalWithHistory(db, &h.prior); err != nil {
				t.Fatal(err)
			}
			h.revision.Store(h.prior.Revision)
			exec := func(c *sql.DB, q string) {
				t.Helper()
				if _, err := c.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			exec(db, "INSERT INTO memories(id,key,value) VALUES('a','k','v')")
			if h.revision.Load() <= 1 {
				t.Fatal("missed own trigger writes")
			}
			if phase == "rollback" {
				tx, err := db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				if _, err = tx.Exec("DELETE FROM memory_sync_heads"); err != nil {
					t.Fatal(err)
				}
				if err = tx.Rollback(); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "schema" {
				exec(other, "DROP TRIGGER personal_epoch_memory_sync_heads_DELETE")
			}
			exec(other, "DELETE FROM memory_sync_heads")
			if phase == "checkpoint" {
				rev := h.revision.Load()
				if retry, err := personalCheckpoint(t.Context(), db, h); err != nil || retry || h.revision.Load() != rev || h.opened != personalFileStamp(path) {
					t.Fatalf("checkpoint trusted other writer or invalidated test receipt: %v %v", retry, err)
				}
			}
			if phase == "interleaved" {
				exec(db, "UPDATE memories SET value='new' WHERE id='a'")
			}
			if err = other.Close(); err != nil {
				t.Fatal(err)
			}
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			h.publish()
			next := takePersonalHistory(path, hint)
			reopened, err := sql.Open("sqlite3", dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err = vectorHttp.MigratePersonalWithHistory(reopened, &next.prior); err != nil {
				t.Fatal(err)
			}
			var count int
			if err = reopened.QueryRow("SELECT count(*) FROM memory_sync_heads WHERE logical_key='k'").Scan(&count); err != nil || count != 1 {
				t.Fatalf("missed concurrent change: %d %v", count, err)
			}
		})
	}
}

func TestPersonalHistoryReplacedTrigger(t *testing.T) {
	defer vectorHttp.SetDBProvider(vectorHttp.GetDBProvider())
	vectorHttp.SetDBProvider(vectorHttp.DBSQLite)
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var proof vectorHttp.PersonalHistory
	if err = vectorHttp.MigratePersonalWithHistory(db, &proof); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("DROP TRIGGER memory_sync_generation_insert"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TRIGGER memory_sync_generation_insert AFTER INSERT ON memories BEGIN SELECT 1; END"); err != nil {
		t.Fatal(err)
	}
	if err = vectorHttp.MigratePersonalWithHistory(db, &proof); err == nil {
		t.Fatal("certified replaced trigger")
	}
}

func TestPersonalHistoryCheckpoints(t *testing.T) {
	for _, mode := range []string{"clean", "reader", "released", "between", "waiting", "after"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path, hint := filepath.Join(dir, "db"), filepath.Join(dir, "hint")
			db, err := openPersonalSQLite("file:"+path+"?_pragma=journal_mode(WAL)", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			exec := func(stmt string) {
				t.Helper()
				if _, err := db.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
			exec("CREATE TABLE payload(v BLOB)")
			h := takePersonalHistory(path, hint)
			h.revision.Store(17)
			ctx := t.Context()
			step := func(partial bool) {
				t.Helper()
				if retry, err := personalCheckpoint(ctx, db, h); err != nil || retry != partial {
					t.Fatalf("partial=%t retry=%t err=%v", partial, retry, err)
				}
			}
			touch := func() {
				t.Helper()
				when := time.Unix(1000, 0)
				if err := os.Chtimes(path, when, when); err != nil {
					t.Fatal(err)
				}
			}
			const insert = "INSERT INTO payload VALUES(zeroblob(32768))"
			for range 2 {
				exec(insert)
				previous := h.opened
				step(false)
				if previous == h.opened || h.opened != personalFileStamp(path) || h.revision.Load() != 17 {
					t.Fatal("did not advance stamp after full checkpoint")
				}
			}
			exec(insert)
			switch mode {
			case "reader", "released", "between":
				tx, err := db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				var rows int
				if err = tx.QueryRow("SELECT count(*) FROM payload").Scan(&rows); err != nil {
					t.Fatal(err)
				}
				exec(insert)
				step(true)
				if !h.pending || h.revision.Load() != 17 {
					t.Fatal("partial copy was not held for confirmation")
				}
				if mode == "reader" {
					stop := startPersonalCheckpoints(db, nil, h)
					stop()
					if !h.pending {
						t.Fatal("still-pinned reader allowed a receipt")
					}
				}
				if err = tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				if mode == "between" {
					touch()
					step(false)
				}
				if mode == "reader" {
					if err = db.Close(); err != nil {
						t.Fatal(err)
					}
					h.publish()
					if _, err = os.Stat(hint); !os.IsNotExist(err) {
						t.Fatal("incomplete checkpoint published")
					}
					return
				}
			case "waiting":
				db.SetMaxOpenConns(1)
				conn, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				done := make(chan error, 1)
				go func() { _, err := personalCheckpoint(ctx, db, h); done <- err }()
				deadline := time.Now().Add(5 * time.Second)
				for db.Stats().WaitCount == 0 {
					if time.Now().After(deadline) {
						t.Fatal("no wait for pool")
					}
					time.Sleep(time.Millisecond)
				}
				touch()
				if err = conn.Close(); err != nil {
					t.Fatal(err)
				}
				if err = <-done; err != nil {
					t.Fatal(err)
				}
			case "after":
				step(false)
				touch()
			}
			stop := startPersonalCheckpoints(db, nil, h)
			stop()
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			h.publish()
			got := takePersonalHistory(path, hint)
			if (got.prior.Revision == 17) != (mode == "clean" || mode == "released") {
				t.Fatalf("unexpected receipt: %+v", got.prior)
			}
		})
	}
}

func TestPersonalHistoryNoFramesCopied(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db")
	if err := os.WriteFile(path, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	h := takePersonalHistory(path, filepath.Join(dir, "hint"))
	h.revision.Store(17)
	h.afterCheckpoint(true, 5, 0)
	h.publish()
	if _, err := os.Stat(h.path); !os.IsNotExist(err) || !h.pending {
		t.Fatal("zero copied frames accepted as complete")
	}
	if err := os.WriteFile(path, []byte("changed size"), 0600); err != nil {
		t.Fatal(err)
	}
	h.afterCheckpoint(false, 0, 0)
	h.afterCheckpoint(true, 5, 5)
	if h.revision.Load() != -2 {
		t.Fatal("re-certified ambiguous file change")
	}
}
