package mcp

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Each Personal worker owns one project. Keep the posting-list page cache
// on a dedicated read connection so idle eviction never closes the writer.
type bmScope struct {
	db         *sql.DB
	collection string
}
type bmReader struct {
	db    *sql.DB
	table string
	users int
	timer *time.Timer
}

var bmReaders = struct {
	sync.Mutex
	active map[bmScope]*bmReader
}{active: make(map[bmScope]*bmReader)}

func (s bmScope) acquire(ctx context.Context) (*bmReader, error) {
	bmReaders.Lock()
	r := bmReaders.active[s]
	if r != nil {
		r.users++
		if r.timer != nil {
			r.timer.Stop()
			r.timer = nil
		}
		bmReaders.Unlock()
		return r, nil
	}
	bmReaders.Unlock()
	var path string
	if err := s.db.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		return nil, err
	}
	if path == "" {
		return nil, fmt.Errorf("personal BM25 requires a project file")
	}
	table := fmt.Sprintf("personal_bm25_%x", sha256.Sum256([]byte(s.collection)))
	if err := s.prepare(ctx, table); err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	bmReaders.Lock()
	defer bmReaders.Unlock()
	if r = bmReaders.active[s]; r != nil {
		db.Close()
		if r.timer != nil {
			r.timer.Stop()
			r.timer = nil
		}
	} else {
		r = &bmReader{db: db, table: table}
		bmReaders.active[s] = r
		fmt.Fprintln(os.Stderr, "personal_bm25 opened")
	}
	r.users++
	return r, nil
}

func (s bmScope) release() {
	idle, _ := time.ParseDuration(os.Getenv("LEVARA_PERSONAL_BM25_IDLE"))
	bmReaders.Lock()
	defer bmReaders.Unlock()
	r := bmReaders.active[s]
	r.users--
	if r.users != 0 || idle <= 0 {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(idle, func() {
		bmReaders.Lock()
		if r.timer != timer {
			bmReaders.Unlock()
			return
		}
		delete(bmReaders.active, s)
		bmReaders.Unlock()
		r.db.Close()
		fmt.Fprintln(os.Stderr, "personal_bm25 evicted")
	})
	r.timer = timer
}

// FTS5 needs a stable integer key. memories has a text PK, so its implicit
// rowid can change on VACUUM. Index only live rows, without a second copy
// of their text. Scope-specific FTS statistics keep other collections out.
func (s bmScope) prepare(ctx context.Context, t string) error {
	var exists bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name=?)", t).Scan(&exists); err != nil || exists {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Only hex reaches SQL identifiers and trigger literals. The first DDL
	// takes the write lock before checking for another cold opener's commit.
	if _, err = tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+t+"_ids(seq INTEGER PRIMARY KEY, mid TEXT NOT NULL UNIQUE)"); err != nil {
		return err
	}
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name=?)", t).Scan(&exists); err != nil || exists {
		return err
	}
	live := func(prefix string) string {
		return fmt.Sprintf("%[1]scollection_name=CAST(x'%[2]x' AS TEXT) AND %[1]ssuperseded_by='' AND %[1]svalid_until IS NULL", prefix, s.collection)
	}
	add := fmt.Sprintf(`INSERT INTO %[1]s_ids(mid) SELECT new.id WHERE %[2]s;
 INSERT INTO %[1]s(rowid,body) SELECT seq,new.key||' '||new.value FROM %[1]s_ids WHERE mid=new.id;`, t, live("new."))
	remove := fmt.Sprintf(`DELETE FROM %[1]s WHERE rowid=(SELECT seq FROM %[1]s_ids WHERE mid=old.id);
 DELETE FROM %[1]s_ids WHERE mid=old.id;`, t)
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`
 CREATE VIRTUAL TABLE %[1]s USING fts5(body,content='',contentless_delete=1);
 INSERT INTO %[1]s_ids(mid) SELECT id FROM memories WHERE %[2]s;
 INSERT INTO %[1]s(rowid,body) SELECT seq,key||' '||value FROM %[1]s_ids CROSS JOIN memories WHERE id=mid;
 CREATE TRIGGER %[1]s_ai AFTER INSERT ON memories WHEN %[3]s BEGIN %[5]s END;
 CREATE TRIGGER %[1]s_ad AFTER DELETE ON memories WHEN %[4]s BEGIN %[6]s END;
 CREATE TRIGGER %[1]s_au AFTER UPDATE OF id,key,value,collection_name,superseded_by,valid_until ON memories
 WHEN (%[3]s) OR (%[4]s) BEGIN %[6]s %[5]s END;`, t, live(""), live("new."), live("old."), add, remove))
	if err != nil {
		return err
	}
	return tx.Commit()
}

// The reader reopens a path independently of the project writer. Bind the
// snapshot before hydrating any row, even when E5 needs no lexical expansion.
func verifyBMProject(ctx context.Context, tx *sql.Tx) error {
	var id string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM personal_project WHERE singleton=1").Scan(&id); err != nil {
		return err
	}
	if id == "" || id != os.Getenv("LEVARA_PERSONAL_ID") {
		return fmt.Errorf("project database ID mismatch")
	}
	return nil
}

func (r *bmReader) candidates(ctx context.Context, tx *sql.Tx, rewrite func(string) string, terms []string, collection, room, hall, owner string) ([]map[string]any, error) {
	if len(terms) == 0 {
		return nil, nil
	}
	// recallQueryTerms emits letters and digits only. Quote FTS operators.
	match := "\"" + strings.Join(terms, "\" OR \"") + "\""
	filters, args, _ := appendMemoryFilters(nil, []any{match}, 2, collection, room, hall, owner, false)
	stmt := fmt.Sprintf(`SELECT %s FROM %s CROSS JOIN %s_ids CROSS JOIN memories
 WHERE %s MATCH $1 AND seq=%s.rowid AND memories.id=mid AND %s
 AND length(CAST(key AS BLOB))+length(CAST(value AS BLOB))<=8192
 ORDER BY rank, memories.id LIMIT 32`, memoryRowColumns, r.table, r.table, r.table, r.table, strings.Join(filters, " AND "))
	rows, err := tx.QueryContext(ctx, rewrite(stmt), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMemoryRows(rows)
}
