package audit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestReadModelShutdown(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "audit.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		checkProjectionShutdown(t, db)
	})
	t.Run("postgres", func(t *testing.T) {
		checkProjectionShutdown(t, openPostgresAuditTestDB(t))
	})
}

func checkProjectionShutdown(t *testing.T, db *sql.DB) {
	t.Helper()
	r, err := NewReadModel(db, 128)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	stop := r.StartRetention(1)
	stop()
	stop()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.ImportDir(ctx, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel import: %v", err)
	}

	// Always accept one entry. Race a partial batch against shutdown without
	// sleeping for the periodic flush or relying on which producer wins.
	r.Log(Entry{RequestID: "first", Tool: "search"})
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			<-start
			r.Log(Entry{RequestID: fmt.Sprint(i), Tool: "search"})
		})
	}
	wg.Go(func() {
		<-start
		r.Close()
	})
	close(start)
	if err := r.CloseWithError(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	r.Log(Entry{RequestID: "late", Tool: "search"})
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM mcp_audit_events").Scan(&count); err != nil {
		t.Fatal(err)
	}
	h := r.Health()
	if count < 1 || uint64(count) != h.Inserted || h.Inserted+h.Dropped != 66 || h.Dropped < 1 || h.QueueDepth != 0 || h.Errors != 0 {
		t.Fatalf("rows=%d health=%+v", count, h)
	}

	// Simulate failure only in the projection, before the SQL pool closes.
	broken, err := NewReadModel(db, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer broken.Close()
	if _, err := db.Exec("DROP TABLE mcp_audit_events"); err != nil {
		t.Fatal(err)
	}
	broken.Log(Entry{RequestID: "last", Tool: "search"})
	if err := broken.CloseWithError(); err == nil || broken.CloseWithError() != err || broken.Health().Errors != 1 {
		t.Fatalf("missing or inconsistent flush error: %v health=%+v", err, broken.Health())
	}
}
