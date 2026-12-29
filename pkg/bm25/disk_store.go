package bm25

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const snapshotExt = ".jsonl"

// SnapshotStore persists one BM25 snapshot per collection.
type SnapshotStore struct {
	dir string
}

// NewSnapshotStore creates a disk-backed BM25 snapshot store.
func NewSnapshotStore(dir string) *SnapshotStore {
	return &SnapshotStore{dir: dir}
}

// LoadAll loads every persisted BM25 collection snapshot from disk.
func (s *SnapshotStore) LoadAll() (map[string]*Index, error) {
	indexes := make(map[string]*Index)
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return indexes, nil
		}
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), snapshotExt) {
			continue
		}
		collection, ok := decodeCollectionName(strings.TrimSuffix(entry.Name(), snapshotExt))
		if !ok {
			continue
		}
		path := filepath.Join(s.dir, entry.Name())
		// Memory guard, mirroring SaveAll: a snapshot past the doc
		// threshold would materialize gigabytes of index at boot
		// (observed: the pre-guard chat-imports snapshot, 3.6 GB on
		// disk → 12.2 GB heap → GC death spiral under GOMEMLIMIT).
		// Counting lines is a raw byte scan — seconds, not minutes —
		// and the collection stays vectors-only until its snapshot
		// shrinks back under the threshold.
		// >=, not >: a capped index snapshots at exactly the threshold, and
		// loading it back would materialize the same gigabytes the cap prevents.
		if docs, cerr := countSnapshotDocs(path); cerr == nil && docs >= bm25SnapshotMaxDocs {
			log.Printf("[bm25] skip load snapshot %s: %d docs > %d threshold (memory guard)",
				collection, docs, bm25SnapshotMaxDocs)
			continue
		}
		idx, err := LoadSnapshot(path)
		if err != nil {
			log.Printf("[bm25] load snapshot %q: %v", entry.Name(), err)
			continue
		}
		s.Attach(collection, idx)
		indexes[collection] = idx
	}
	return indexes, nil
}

// countSnapshotDocs streams the JSONL snapshot counting document lines —
// one line per diskDoc in writeSnapshotDocuments. A pure byte scan, so it
// never allocates line contents (lines can be hundreds of KB for chat
// segments).
func countSnapshotDocs(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	buf := make([]byte, 256<<10)
	docs := 0
	lastByte := byte('\n')
	for {
		n, rerr := f.Read(buf)
		for i := 0; i < n; i++ {
			if buf[i] == '\n' {
				docs++
			}
		}
		if n > 0 {
			lastByte = buf[n-1]
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return 0, rerr
		}
	}
	if lastByte != '\n' {
		docs++ // final line without trailing newline
	}
	return docs, nil
}

// SaveAll atomically saves all indexes in the supplied map.
func (s *SnapshotStore) SaveAll(indexes map[string]*Index) error {
	if err := os.MkdirAll(s.dir, 0755); err != nil {
		return err
	}
	var saveErr error
	for collection, idx := range indexes {
		if collection == "" || idx == nil {
			continue
		}
		if err := s.saveIndex(collection, idx); err != nil {
			saveErr = errors.Join(saveErr, err)
		}
	}
	return saveErr
}

func (s *SnapshotStore) saveIndex(collection string, idx *Index) error {
	if idx.lazy != nil && idx.lazy.path == s.pathFor(collection) {
		idx.changeMu.Lock()
		defer idx.changeMu.Unlock()
		if err := idx.flushLazyLocked(); err != nil {
			return fmt.Errorf("save %s: %w", collection, err)
		}
		return nil
	}
	// Memory guard: a full snapshot materializes every document and
	// JSON-marshals each one. For a 393k-chunk corpus this allocates
	// gigabytes on every autosave tick and starves the Go GC
	// (observed: 22.7 GB RSS on a 16 GB Mac, 20.8 GB swapped). Large
	// collections skip periodic snapshots — their append-only change
	// log (Attach) provides durability between restarts, and vector
	// search is the primary retrieval path at that scale anyway.
	// >=, not >: Index.Add caps at exactly maxDocs, so a huge collection's
	// index sits ON the threshold and would otherwise snapshot ~GB every
	// autosave tick (observed: 710 MB chat-imports snapshot rewritten
	// every 5 minutes).
	if idx.Len() >= bm25SnapshotMaxDocs {
		log.Printf("[bm25] skip snapshot %s: %d docs > %d threshold (memory guard)",
			collection, idx.Len(), bm25SnapshotMaxDocs)
		return nil
	}
	if err := SaveSnapshot(s.pathFor(collection), idx); err != nil {
		return fmt.Errorf("save %s: %w", collection, err)
	}
	return nil
}

// bm25SnapshotMaxDocs caps which collections get periodic full snapshots.
// Env-tunable for deployments with more headroom.
var bm25SnapshotMaxDocs = snapshotMaxDocsFromEnv()

// SnapshotDocumentLimit is the exclusive document-count limit for startup loading.
func SnapshotDocumentLimit() int { return bm25SnapshotMaxDocs }

func snapshotMaxDocsFromEnv() int {
	if v := strings.TrimSpace(os.Getenv("LEVARA_BM25_SNAPSHOT_MAX_DOCS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 100_000
}

// Attach enables immediate append-log persistence for subsequent mutations.
func (s *SnapshotStore) Attach(collection string, idx *Index) {
	if s == nil || collection == "" || idx == nil {
		return
	}
	idx.SetOnChange(func(change Change) {
		if err := s.AppendChange(collection, change); err != nil {
			log.Printf("[bm25] append %s/%s failed: %v", collection, change.Op, err)
		}
	})
}

// Remove deletes the persisted sidecar for a collection.
func (s *SnapshotStore) Remove(collection string) error {
	if s == nil || collection == "" {
		return nil
	}
	err := os.Remove(s.pathFor(collection))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	err = os.Remove(s.pathFor(collection) + ".tmp")
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// AppendChange appends one index mutation to a collection log immediately.
func (s *SnapshotStore) AppendChange(collection string, change Change) error {
	if s == nil || collection == "" {
		return nil
	}
	if err := os.MkdirAll(s.dir, 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(s.pathFor(collection), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer f.Close()

	entry := diskDoc(change)
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

// StartAutosave periodically snapshots BM25 indexes until ctx is cancelled.
// It takes an IndexRegistry so the periodic Snapshot() copy cannot race with
// concurrent cognify/workspace writers on the underlying map (finding H2).
func (s *SnapshotStore) StartAutosave(ctx context.Context, indexes *IndexRegistry, interval time.Duration) func() {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := s.SaveAll(indexes.Snapshot()); err != nil {
					log.Printf("[bm25] autosave failed: %v", err)
				}
			case <-ctx.Done():
				if err := s.SaveAll(indexes.Snapshot()); err != nil {
					log.Printf("[bm25] final save failed: %v", err)
				}
				return
			}
		}
	}()
	return func() { cancel(); <-done }
}

// SaveSnapshot writes a complete BM25 index snapshot with atomic rename.
func SaveSnapshot(path string, idx *Index) error {
	return saveSnapshot(path, idx, writeSnapshotDocuments)
}

func saveSnapshot(path string, idx *Index, writeDocuments func(*bufio.Writer, []Document) error) error {
	idx.changeMu.Lock()
	defer idx.changeMu.Unlock()
	if err := idx.readyLocked(); err != nil {
		return err
	}
	return saveSnapshotLocked(path, idx, writeDocuments)
}

func saveSnapshotLocked(path string, idx *Index, writeDocuments func(*bufio.Writer, []Document) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	if err := writeDocuments(w, idx.documentsLocked()); err != nil {
		_ = f.Close()
		return err
	}
	if err := w.Flush(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("snapshot published; open directory: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("snapshot published; sync directory: %w", err)
	}
	return nil
}

func writeSnapshotDocuments(w *bufio.Writer, docs []Document) error {
	for _, doc := range docs {
		entry := diskDoc{Op: "put", ID: doc.ID, Text: doc.Text, Metadata: doc.Metadata}
		data, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		if err := w.WriteByte('\n'); err != nil {
			return err
		}
	}
	return nil
}

// LoadSnapshot loads a complete BM25 index snapshot from disk.
func LoadSnapshot(path string) (*Index, error) {
	idx := NewIndex()
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return idx, nil
		}
		return nil, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)
	for scanner.Scan() {
		var doc diskDoc
		if err := json.Unmarshal(scanner.Bytes(), &doc); err != nil {
			continue
		}
		switch doc.Op {
		case "", "put":
			idx.Add(doc.ID, doc.Text, doc.Metadata)
		case "delete":
			idx.Remove(doc.ID)
		case "clear":
			idx.Clear()
		}
	}
	return idx, scanner.Err()
}

func (s *SnapshotStore) pathFor(collection string) string {
	return filepath.Join(s.dir, encodeCollectionName(collection)+snapshotExt)
}

func encodeCollectionName(collection string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(collection))
}

func decodeCollectionName(encoded string) (string, bool) {
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	return string(data), true
}
