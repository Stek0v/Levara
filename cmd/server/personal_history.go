package main

import (
	"encoding/json"
	"os"
	"sync/atomic"

	"github.com/ncruces/go-sqlite3"
	vectorHttp "github.com/stek0v/levara/internal/http"
)

// Kept in the private registry. Never take proof of a clean shutdown from
// the project being opened. Bump the format when ledger invariants change.
type historyReceipt struct {
	Version        int
	Project, Stamp string
	History        vectorHttp.PersonalHistory
}

type personalHistory struct {
	path, db string
	opened   string
	pending  bool // The file advanced, but SQLite still has frames to copy.
	original os.FileInfo
	prior    vectorHttp.PersonalHistory
	revision atomic.Int64
}

func closedHistoryFile(db string) string {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(db + suffix); !os.IsNotExist(err) {
			return ""
		}
	}
	return personalFileStamp(db)
}

func takePersonalHistory(db, path string) *personalHistory {
	if path == "" {
		return nil
	}
	original, err := os.Lstat(db)
	if err != nil || !original.Mode().IsRegular() || !singleLink(original) {
		return nil
	}
	h := &personalHistory{path: path, db: db, original: original, opened: personalFileStamp(db)}
	// Consume before SQLite can replay a journal. A crash or failed close
	// leaves no reusable receipt.
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return h
	}
	if err != nil || !st.Mode().IsRegular() || st.Size() > 4096 {
		return nil
	}
	raw, err := os.ReadFile(path)
	if os.Remove(path) != nil {
		return nil
	}
	var r historyReceipt
	if err == nil && json.Unmarshal(raw, &r) == nil && r.Version == 1 && r.Project == os.Getenv("LEVARA_PERSONAL_ID") && r.Stamp != "" && r.Stamp == closedHistoryFile(db) {
		h.prior = r.History
	}
	return h
}

func (h *personalHistory) changed(action sqlite3.AuthorizerActionCode, rowID int64) {
	// SQLite serializes writers. Zero during migration, -1 between the
	// paired callbacks, -2 if a different writer broke the sequence.
	if h.revision.Load() == 0 {
		return
	}
	switch action {
	case sqlite3.AUTH_DELETE:
		if h.revision.CompareAndSwap(rowID, -1) {
			return
		}
	case sqlite3.AUTH_INSERT:
		if h.revision.CompareAndSwap(-1, rowID) {
			return
		}
	}
	h.revision.Store(-2)
}

// Shutdown takes over stamp checks only after the checkpoint goroutine
// exits. Never adopt a new SQLite revision here.
func (h *personalHistory) checkStamp() {
	if h.opened == "" || personalFileStamp(h.db) != h.opened {
		h.revision.Store(-2)
	}
}

func (h *personalHistory) afterCheckpoint(ok bool, frames, copied int) {
	stamp := personalFileStamp(h.db)
	if !ok || copied <= 0 || copied > frames {
		if stamp != h.opened {
			h.revision.Store(-2)
		}
		// An older reader may prevent even the first frame from moving.
		if !ok || frames > 0 {
			h.pending = true
		}
		return
	}
	if stamp != h.opened {
		st, err := os.Lstat(h.db)
		if stamp == "" || err != nil || !os.SameFile(h.original, st) {
			h.revision.Store(-2)
			return
		}
	}
	// A reader can pin a valid prefix. Track its stamp so the next pass
	// can check continuity, but never publish until SQLite catches up.
	if h.revision.Load() != -2 {
		h.opened = stamp
		h.pending = copied < frames
	}
}

func (h *personalHistory) publish() {
	if h == nil || h.pending || h.revision.Load() <= 0 {
		return
	}
	st, err := os.Lstat(h.db)
	if err != nil || !os.SameFile(h.original, st) {
		return
	}
	stamp := closedHistoryFile(h.db)
	if stamp == "" {
		return
	}
	h.prior.Revision = h.revision.Load()
	// Optional cache. An unwritable registry simply costs a scan next time.
	f, err := os.OpenFile(h.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	// A partial receipt cannot decode. No fsync on the project close path.
	_ = json.NewEncoder(f).Encode(historyReceipt{1, os.Getenv("LEVARA_PERSONAL_ID"), stamp, h.prior})
	_ = f.Close()
}
