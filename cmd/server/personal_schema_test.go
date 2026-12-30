package main

import (
	"github.com/google/uuid"
	vectorHttp "github.com/stek0v/levara/internal/http"
	"github.com/stek0v/levara/pkg/ingest"
	"testing"
)

func TestPersonalSQLitePoolAfterPublication(t *testing.T) {
	defer vectorHttp.SetDBProvider(vectorHttp.GetDBProvider())
	defer ingest.SetSQLiteMode(false)
	dir := t.TempDir()
	t.Setenv("DB_PATH", "")
	t.Setenv("LEVARA_PERSONAL_SOCKET", "private")
	t.Setenv("LEVARA_PERSONAL_ID", uuid.NewString())
	t.Setenv("LEVARA_PERSONAL_INIT", "1")
	staging := initSQLiteRuntime(dir, true)
	if staging.DB == nil {
		t.Fatal("staging database unavailable")
	}
	if err := staging.DB.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEVARA_PERSONAL_INIT", "")
	live := initSQLiteRuntime(dir, false)
	if live.DB == nil {
		t.Fatal("project database unavailable")
	}
	defer live.DB.Close()
	defer live.stopCheckpoints()
	for range live.DB.Stats().MaxOpenConnections {
		c, err := live.DB.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var fk int
		var journal string
		if err = c.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
			t.Fatalf("foreign_keys=%d: %v", fk, err)
		}
		if err = c.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&journal); err != nil || journal != "wal" {
			t.Fatalf("journal_mode=%s: %v", journal, err)
		}
	}
}
