package memoryindex

import (
	"database/sql"
	"testing"
)

func TestPersonalRetirePending(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var db *sql.DB
			if dialect == "postgres" {
				db = openPostgresOutboxTestDB(t)
			} else {
				var err error
				db, err = sql.Open("sqlite3", ":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				db.SetMaxOpenConns(1)
			}
			s, err := NewStore(db)
			if err != nil {
				t.Fatal(err)
			}
			s.RearmRunning = true
			ctx := t.Context()
			exec := func(q string) {
				t.Helper()
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			exec("CREATE TABLE memories(id TEXT PRIMARY KEY)")
			exec("INSERT INTO memories(id) VALUES ('m')")
			up := Job{MemoryID: "m", Collection: "books", OwnerID: "u", Digest: "a", Operation: "upsert_vector"}
			old, err := s.Enqueue(ctx, up)
			if err != nil {
				t.Fatal(err)
			}
			for _, digest := range []string{"running", "failed", "dead_letter", "owner", "collection"} {
				j := up
				j.Digest = digest
				if digest == "owner" {
					j.OwnerID = "v"
				}
				if digest == "collection" {
					j.Collection = "other"
				}
				if _, err := s.Enqueue(ctx, j); err != nil {
					t.Fatal(err)
				}
			}
			exec("UPDATE memory_index_jobs SET status=digest,attempts=1 WHERE digest IN ('running','failed','dead_letter')")
			check := func(remove, commit bool, want Status) {
				t.Helper()
				tx, err := db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if remove {
					if _, err := tx.Exec("DELETE FROM memories WHERE id='m'"); err != nil {
						t.Fatal(err)
					}
				}
				del := up
				del.Operation, del.Digest = "delete_vector", "delete:m"
				if j, err := s.EnqueueTx(ctx, tx, del); err != nil || j.Status != Pending {
					t.Fatalf("delete: %+v %v", j, err)
				}
				var status Status
				var attempts, changed int
				if err := tx.QueryRow("SELECT status,attempts FROM memory_index_jobs WHERE digest='a'").Scan(&status, &attempts); err != nil || status != want || attempts != 0 {
					t.Fatalf("publication: %s %d %v", status, attempts, err)
				}
				if err := tx.QueryRow(`SELECT count(*) FROM memory_index_jobs WHERE
					(digest IN ('owner','collection') AND status<>'pending') OR
					(digest IN ('running','failed','dead_letter') AND status<>digest)`).Scan(&changed); err != nil || changed != 0 {
					t.Fatalf("unrelated changes: %d %v", changed, err)
				}
				if commit {
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				}
			}
			check(false, false, Pending)
			check(true, false, Completed)
			s.Paused = true
			check(true, false, Pending) // also proves rollback
			s.Paused, s.RearmRunning = false, false
			check(true, false, Pending)
			s.RearmRunning = true
			check(true, true, Completed)
			exec("INSERT INTO memories(id) VALUES ('m')")
			if j, err := s.Enqueue(ctx, up); err != nil || j.ID == old.ID || j.Status != Pending {
				t.Fatalf("restored publication: %+v %v", j, err)
			}
		})
	}
}

func TestPersonalCoalesce(t *testing.T) {
	for name, open := range map[string]func(testing.TB) *sql.DB{"sqlite": openSQLiteOutboxTestDB, "postgres": openPostgresOutboxTestDB} {
		t.Run(name, func(t *testing.T) {
			db := open(t)
			s, err := NewStore(db)
			if err != nil {
				t.Fatal(err)
			}
			s.RearmRunning, s.IndexDuty = true, 50
			if err := s.PrepareWrites(); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			base := Job{MemoryID: "m", Collection: "c", OwnerID: "u", Operation: "upsert_vector", Model: "e5", Dimension: 768, Digest: "a"}
			write := func(digest string, commit bool) Job {
				t.Helper()
				tx, err := db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				j := base
				j.Digest = digest
				got, err := s.EnqueueTx(ctx, tx, j)
				if err != nil || got.Status != Pending {
					t.Fatalf("write: %+v %v", got, err)
				}
				if commit {
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				}
				return got
			}
			a := write("a", true)
			write("b", false)
			if counts, err := s.Counts(ctx); err != nil || counts[Pending] != 1 || counts[Completed] != 0 {
				t.Fatalf("rollback: %v %v", counts, err)
			}
			write("b", true)
			cold := base
			cold.MemoryID = "cold"
			if _, err := s.Enqueue(ctx, cold); err != nil {
				t.Fatal(err)
			}
			if got := write("a", true); got.ID == a.ID {
				t.Fatal("stale claim ID")
			}
			for _, want := range []string{"cold", "m"} {
				j, ok, err := s.Claim(ctx)
				if err != nil || !ok || j.MemoryID != want || j.Digest != "a" {
					t.Fatalf("want %s, got %+v %v", want, j, err)
				}
			}
			write("b", true)
			if got := write("a", true); got.Attempts != 1 {
				t.Fatalf("lost running fence: %+v", got)
			}
			if counts, err := s.Counts(ctx); err != nil || counts[Pending] != 1 || counts[Completed] != 1 || counts[Running] != 1 {
				t.Fatalf("ABA: %v %v", counts, err)
			}
			for _, digest := range []string{"owner", "collection", "dimension", "model", "delete"} {
				j := base
				j.Digest = digest
				switch digest {
				case "owner":
					j.OwnerID = "v"
				case "collection":
					j.Collection = "other"
				case "dimension":
					j.Dimension = 128
				case "model":
					j.Model = "other"
				case "delete":
					j.Operation = "delete_vector"
				}
				if _, err := s.Enqueue(ctx, j); err != nil {
					t.Fatal(err)
				}
			}
			s.Paused = true
			write("paused", true)
			s.Paused = false
			write("current", true)
			// The attempted job and other namespaces survive, only paused and b retire.
			if counts, err := s.Counts(ctx); err != nil || counts[Pending] != 7 || counts[Completed] != 2 || counts[Running] != 1 {
				t.Fatalf("scope: %v %v", counts, err)
			}
		})
	}
}
