package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/stek0v/levara/pkg/backup"
)

// A trusted, out-of-band receipt for a closed tree. It is not a signature.
type personalTransfer struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	Source  string `json:"source"`
	Digest  string `json:"sha256"`
}

func (t *personalTransfer) validate(id string) error {
	if t == nil || t.Version != 1 || t.ID != id || !filepath.IsAbs(t.Source) || filepath.Clean(t.Source) != t.Source || t.Source == "/" {
		return errors.New("expected a matching Personal transfer receipt from the original registry")
	}
	if b, err := hex.DecodeString(t.Digest); err != nil || len(b) != sha256.Size {
		return errors.New("invalid Personal transfer digest")
	}
	return nil
}

// WalkDir visits entries in lexical order. Length-prefix paths (including raw
// non-UTF8 names) and contents, recording empty directories too. Never open
// SQLite to calculate this digest: crash recovery could consume its WAL.
func transferDigest(dir, id, source string) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "levara-personal-v1:%s:%d:%s", id, len(source), source)
	buf := make([]byte, 128*1024)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			fmt.Fprintf(h, "d%d:%s", len(rel), rel)
			return nil
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || !singleLink(st) {
			return fmt.Errorf("unsupported transfer entry %q", rel)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "f%d:%s%d:", len(rel), rel, st.Size())
		n, err := io.CopyBuffer(h, f, buf)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		if n != st.Size() {
			return fmt.Errorf("file changed during transfer: %q", rel)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (r *personalRegistry) prepare(id string) (*personalTransfer, error) {
	r.mu.Lock()
	path := r.projects[id]
	busy := r.active[path] != nil
	r.mu.Unlock()
	if path == "" || busy {
		return nil, errors.New("prepare requires a closed registered project ID")
	}
	root, err := filepath.EvalSymlinks(path)
	if err != nil || root != path || path == "/" {
		return nil, errors.New("registered root unavailable or changed")
	}
	dir := filepath.Join(path, ".levara")
	actual, err := personalIdentity(dir)
	if err != nil {
		return nil, err
	}
	if actual != id {
		return nil, errors.New("project ID mismatch")
	}
	lease, err := backup.AcquireOfflineLease(filepath.Join(dir, "data"))
	if err != nil {
		return nil, err
	}
	defer lease.Close()
	r.mu.Lock()
	changed := r.projects[id] != path || r.active[path] != nil
	r.mu.Unlock()
	if changed {
		return nil, errors.New("project became active or moved")
	}
	if err := prepareEvidence(dir, id); err != nil {
		return nil, err
	}
	sum, err := transferDigest(dir, id, path)
	if err != nil {
		return nil, err
	}
	return &personalTransfer{Version: 1, ID: id, Source: path, Digest: sum}, nil
}

// Publish the verified binding under the offline lease before the first
// writer can consume a crash WAL. Retry by ID if startup is interrupted.
func (r *personalRegistry) adopt(path, id string, move bool, t *personalTransfer) error {
	dir := filepath.Join(path, ".levara")
	lease, err := backup.AcquireOfflineLease(filepath.Join(dir, "data"))
	if err != nil {
		return err
	}
	defer lease.Close()
	sum, err := transferDigest(dir, id, t.Source)
	if err != nil {
		return err
	}
	if sum != t.Digest {
		return errors.New("Personal transfer integrity mismatch")
	}
	return r.bind(id, path, move)
}

// Read only the original, under its offline lease. The receiver never opens a
// database to decide whether it has all the bytes of a transfer.
func prepareEvidence(dir, id string) error {
	file := filepath.Join(dir, "data", "levara.db")
	u := url.URL{Scheme: "file", Path: file, RawQuery: "mode=ro"}
	if _, err := os.Stat(file + "-wal"); errors.Is(err, os.ErrNotExist) {
		// A closed WAL database can lack the shared-memory sidecar required
		// by a read-only connection. Never use immutable with a pending WAL.
		u.RawQuery += "&immutable=1"
	} else if err != nil {
		return err
	}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	var stored string
	if err := db.QueryRow("SELECT id FROM personal_project WHERE singleton=1").Scan(&stored); err != nil {
		return err
	}
	if stored != id {
		return errors.New("transfer database ID mismatch")
	}
	return preservePersonalEvidence(db, dir)
}

// Keep immutable receipts and request digests intact. Only exact absolute
// locations found in the transferred database are eligible for rebasing.
const personalEvidenceFile = "artifact-paths.json"

func portableEvidence(storage, uri string) string {
	path, ok := strings.CutPrefix(uri, "file://")
	if !ok || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return uri
	}
	rel, err := filepath.Rel(storage, path)
	if err != nil || !filepath.IsLocal(rel) {
		return uri
	}
	rel = filepath.ToSlash(rel)
	if !strings.HasPrefix(rel, "data/workspace/projects/") && !strings.HasPrefix(rel, "data/uploads/") {
		return uri
	}
	return "file://" + rel
}

func readPersonalEvidence(dir string) (map[string]string, error) {
	paths := make(map[string]string)
	raw, err := os.ReadFile(filepath.Join(dir, personalEvidenceFile))
	if errors.Is(err, os.ErrNotExist) {
		return paths, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, &paths); err != nil || paths == nil {
		return nil, errors.New("invalid Personal artifact paths")
	}
	for old, uri := range paths {
		path, ok := strings.CutPrefix(uri, "file://")
		storage, matches := strings.CutSuffix(strings.TrimPrefix(old, "file://"), "/"+path)
		if !ok || !matches || filepath.Base(storage) != ".levara" || portableEvidence(storage, old) != uri {
			return nil, errors.New("invalid Personal artifact mapping")
		}
	}
	return paths, nil
}

func preservePersonalEvidence(db *sql.DB, dir string) error {
	paths, err := readPersonalEvidence(dir)
	if err != nil {
		return err
	}
	before := len(paths)
	rows, err := db.Query("SELECT DISTINCT evidence_uri FROM task_receipts WHERE evidence_uri LIKE 'file:///%' AND artifact_digest<>''")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			return err
		}
		if relative := portableEvidence(dir, uri); relative != uri {
			paths[uri] = relative
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(paths) == before {
		return nil
	}
	if err := writePersonalJSON(filepath.Join(dir, personalEvidenceFile), paths); err != nil {
		return err
	}
	return syncPersonalDir(dir)
}

func personalEvidenceResolver() (func(string) string, error) {
	paths, err := readPersonalEvidence(".")
	if err != nil {
		return nil, err
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return func(uri string) string {
		if mapped, ok := paths[uri]; ok {
			return mapped
		}
		return portableEvidence(dir, uri)
	}, nil
}
