package http

import (
	"testing"

	"github.com/stek0v/levara/pkg/memoryindex"
)

func TestLazyPublicationFence(t *testing.T) {
	documentHTTPDialects(t, func(t *testing.T, f *documentHTTPFixture) {
		f.exec("INSERT INTO memories(id,key,value,type,owner_id,collection_name) VALUES('pub','k','v','user','peer','main')")
		cfg := APIConfig{DB: f.db, PersonalMemoryWriter: make(chan struct{}, 1), indexWriter: make(chan struct{}, 1)}
		f.db.SetMaxOpenConns(1)
		ctx := t.Context()
		queue, err := memoryindex.NewStore(f.db)
		if err != nil {
			t.Fatal(err)
		}
		j := memoryindex.Job{MemoryID: "pub", Operation: "upsert_vector", Collection: "main", OwnerID: "peer", Digest: "digest"}
		if _, err := queue.Enqueue(ctx, j); err != nil {
			t.Fatal(err)
		}
		first, ok, err := queue.Claim(ctx)
		if err != nil || !ok {
			t.Fatalf("first: %+v %v", first, err)
		}
		_, published, finish, err := cfg.beginIndexEffect(ctx, j.MemoryID)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.PersonalMemoryWriter) != 1 || len(cfg.indexWriter) != 1 {
			t.Fatal("missing source guard")
		}
		if GetDBProvider() == DBSQLite {
			if published == nil {
				t.Fatal("missing publication callback")
			}
			published()
			if len(cfg.PersonalMemoryWriter) != 0 || len(cfg.indexWriter) != 1 || f.db.Stats().InUse != 0 {
				t.Fatal("sync must retain only the background slot")
			}
		} else if published != nil {
			t.Fatal("PostgreSQL must retain its row fence")
		}
		finish()
		if len(cfg.indexWriter)+len(cfg.PersonalMemoryWriter) != 0 {
			t.Fatal("slot leak")
		}
		wrong := first
		wrong.Operation = "delete_vector"
		if err := queue.FinishPublished(ctx, wrong, "user"); err != nil {
			t.Fatal(err)
		}
		if counts, err := queue.Counts(ctx); err != nil || counts[memoryindex.Running] != 1 {
			t.Fatalf("wrong operation accepted: %v %v", counts, err)
		}
		f.exec("UPDATE memories SET type='project' WHERE id='pub'")
		if err := queue.FinishPublished(ctx, first, "user"); err != nil {
			t.Fatal(err)
		}
		next, ok, err := queue.Claim(ctx)
		if err != nil || !ok || next.Attempts <= first.Attempts {
			t.Fatalf("metadata change lost: %+v %v", next, err)
		}
		if err := queue.FinishPublished(ctx, first, "project"); err != nil {
			t.Fatal(err)
		}
		if counts, err := queue.Counts(ctx); err != nil || counts[memoryindex.Running] != 1 {
			t.Fatalf("late completion: %v %v", counts, err)
		}
		if err := queue.FinishPublished(ctx, next, "project"); err != nil {
			t.Fatal(err)
		}
		if counts, err := queue.Counts(ctx); err != nil || counts[memoryindex.Completed] != 1 {
			t.Fatalf("completion: %v %v", counts, err)
		}
	})
}
