package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stek0v/levara/pkg/audit"
)

func TestPersonalPublicationNeverReplacesDirectory(t *testing.T) {
	root := t.TempDir()
	stage, target := filepath.Join(root, "staging"), filepath.Join(root, ".levara")
	for _, dir := range []string{stage, target} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	prior, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := renameNewPersonalProject(stage, target); err == nil {
		t.Fatal("overwrote concurrent project")
	}
	current, err := os.Stat(target)
	if err != nil || !os.SameFile(prior, current) {
		t.Fatalf("project changed: %v", err)
	}
}

func TestPersonalShutdownProjectionBeforeSQL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.db")
	db, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	model, err := audit.NewReadModel(db, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer model.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		<-ctx.Done()
		model.Log(audit.Entry{RequestID: "last", Tool: "search"})
	}()
	err = closeServerStorage(nil, nil, db, cancel, func() { <-joined }, func() {
		if err := model.CloseWithError(); err != nil {
			t.Error(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if db.Ping() == nil {
		t.Fatal("SQL pool not closed")
	}
	check, err := sql.Open("sqlite3", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var count int
	if err := check.QueryRow("SELECT COUNT(*) FROM mcp_audit_events").Scan(&count); err != nil || count != 1 {
		t.Fatalf("final batch count %d: %v", count, err)
	}
}
