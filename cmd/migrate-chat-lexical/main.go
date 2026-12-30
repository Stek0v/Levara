//go:build darwin || linux

// Command migrate-chat-lexical projects an immutable BM25 log onto a verified archive shadow.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/stek0v/levara/internal/archivechunk"
	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/bm25"
	"github.com/stek0v/levara/pkg/embcontract"
	"golang.org/x/sys/unix"
)

type config struct {
	source, work, name, out string
	expected                int
}

type readyReceipt struct {
	SourceSHA string `json:"source_wal_sha256"`
	ShadowSHA string `json:"shadow_wal_sha256"`
	Parents   int64  `json:"source_active_parents"`
	Chunks    int64  `json:"verified_chunks"`
	Version   string `json:"embedding_version"`
}

type report struct {
	SourceSHA       string `json:"source_lexical_sha256"`
	NativeSourceSHA string `json:"source_wal_sha256"`
	ShadowSHA       string `json:"shadow_wal_sha256"`
	OutputSHA       string `json:"staged_lexical_sha256"`
	Operations      int    `json:"source_lexical_operations"`
	Parents         int    `json:"source_lexical_parents"`
	SplitParents    int    `json:"split_lexical_parents"`
	Documents       int    `json:"verified_lexical_documents"`
}

type diskChange struct {
	Op       string `json:"op,omitempty"`
	ID       string `json:"i"`
	Text     string `json:"t"`
	Metadata string `json:"m"`
}

type lexicalParent struct {
	text             string
	metadata         string // released after replaying source mutations
	fields           map[string]any
	next, parts, end int
}

type lineage struct {
	Parent string `json:"parent_id"`
	Field  string `json:"field"`
	Part   int    `json:"part"`
	Parts  int    `json:"parts"`
	Start  int    `json:"start_byte"`
	End    int    `json:"end_byte"`
}

func main() {
	var c config
	flag.StringVar(&c.source, "source-bm25", "", "immutable source BM25 JSONL snapshot or change log")
	flag.StringVar(&c.work, "work", "", "completed migrate-chat-archive staging directory with READY.json")
	flag.StringVar(&c.name, "name", "chat-imports-v2", "collection in the verified shadow")
	flag.StringVar(&c.out, "out", "", "new output file in an existing private staging directory")
	flag.IntVar(&c.expected, "expected-lexical-parents", 0, "required independent count of active lexical parents")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, unix.SIGTERM)
	defer stop()
	result, err := run(ctx, c)
	if err != nil {
		log.Fatal(err)
	}
	if err = json.NewEncoder(os.Stdout).Encode(result); err != nil {
		log.Fatal(err)
	}
}

func readJSON(path string, dest any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dest)
}

func digestValid(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size
}

func object(data []byte) (map[string]any, error) {
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, errors.New("invalid UTF-8 or JSON metadata")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var fields map[string]any
	if err := d.Decode(&fields); err != nil || fields == nil {
		return nil, errors.New("metadata must be a JSON object")
	}
	return fields, nil
}

func parentsFromLog(ctx context.Context, r io.Reader, result *report) (map[string]*lexicalParent, error) {
	parents := make(map[string]*lexicalParent)
	scanner := bufio.NewScanner(r)
	// Match the native strict snapshot reader's maximum line size.
	scanner.Buffer(make([]byte, 64<<10), 10<<20)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result.Operations++
		var d diskChange
		if !utf8.Valid(scanner.Bytes()) || json.Unmarshal(scanner.Bytes(), &d) != nil {
			return nil, fmt.Errorf("invalid BM25 JSON at line %d", result.Operations)
		}
		if d.Op != "clear" && d.ID == "" {
			return nil, fmt.Errorf("missing BM25 ID at line %d", result.Operations)
		}
		switch d.Op {
		case "clear":
			clear(parents)
		case "delete":
			delete(parents, d.ID)
		case "", "put":
			parents[d.ID] = &lexicalParent{text: d.Text, metadata: d.Metadata}
		default:
			return nil, fmt.Errorf("unknown BM25 operation at line %d", result.Operations)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	for _, p := range parents {
		fields, err := object([]byte(p.metadata))
		if err != nil {
			return nil, fmt.Errorf("live lexical metadata: %w", err)
		}
		if _, reserved := fields["archive_chunk"]; reserved {
			return nil, errors.New("source lexical metadata already contains archive_chunk")
		}
		delete(fields, embcontract.MetadataContractKey)
		delete(fields, embcontract.MetadataVersionKey)
		p.fields, p.metadata = fields, ""
	}
	return parents, ctx.Err()
}

func (p *lexicalParent) child(r store.SnapshotRecord, l lineage, version string) (diskChange, error) {
	if l.Part != p.next || l.Parts < 1 || l.Part >= l.Parts || (l.Part > 0 && l.Parts != p.parts) ||
		l.Start != p.end || l.End <= l.Start || l.End > len(p.text) || !utf8.ValidString(p.text[l.Start:l.End]) ||
		(l.Part+1 == l.Parts) != (l.End == len(p.text)) || r.ID != archivechunk.ID(l.Parent, l.Part) {
		return diskChange{}, errors.New("child ID, order or UTF-8 coverage mismatch")
	}
	fields, err := object(r.Data)
	if err != nil {
		return diskChange{}, err
	}
	part := p.text[l.Start:l.End]
	if fields[l.Field] != part || fields[embcontract.MetadataVersionKey] != version {
		return diskChange{}, errors.New("native text slice or embedding version mismatch")
	}
	switch l.Field {
	case "text", "description", "name", "content":
	default:
		return diskChange{}, errors.New("unknown archive source field")
	}
	// The native archive verifier binds the child to its parent. Restore the
	// parent's text for an exact comparison of all original lexical fields.
	fields[l.Field] = p.text
	delete(fields, "archive_chunk")
	delete(fields, embcontract.MetadataContractKey)
	delete(fields, embcontract.MetadataVersionKey)
	if !reflect.DeepEqual(fields, p.fields) {
		return diskChange{}, errors.New("lexical and native parent metadata differ")
	}
	p.next, p.parts, p.end = p.next+1, l.Parts, l.End
	return diskChange{Op: "put", ID: r.ID, Text: part, Metadata: string(r.Data)}, nil
}

func unchanged(path string, before os.FileInfo) error {
	after, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return errors.New("input file changed during projection")
	}
	return nil
}

func run(ctx context.Context, c config) (report, error) {
	var result report
	if c.source == "" || c.work == "" || c.out == "" || c.expected < 1 || c.name == "" || c.name == "." || c.name == ".." || strings.ContainsAny(c.name, "/\\\x00") {
		return result, errors.New("source-bm25, work, out, valid name and positive expected-lexical-parents required")
	}
	dir := filepath.Dir(c.out)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return result, errors.New("output parent must be an existing private staging directory")
	}
	if _, err := os.Lstat(c.out); !errors.Is(err, os.ErrNotExist) {
		return result, errors.New("output path already exists or is inaccessible")
	}
	lock, err := os.Open(c.work)
	if err != nil {
		return result, err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		return result, fmt.Errorf("native archive job is active: %w", err)
	}
	var ready readyReceipt
	if err := readJSON(filepath.Join(c.work, "READY.json"), &ready); err != nil {
		return result, err
	}
	coll := filepath.Join(c.work, "collections", c.name)
	var meta store.CollectionMeta
	if err := readJSON(filepath.Join(coll, "collection_meta.json"), &meta); err != nil {
		return result, err
	}
	if !digestValid(ready.SourceSHA) || !digestValid(ready.ShadowSHA) || ready.Parents < int64(c.expected) || ready.Chunks < ready.Parents ||
		meta.Name != c.name || int64(meta.RecordCount) != ready.Chunks || meta.EmbeddingContract == nil ||
		meta.EmbeddingContract.Fingerprint() != ready.Version || meta.EmbeddingVersion != ready.Version ||
		meta.EmbeddingContract.Empty() || meta.EmbeddingModel != meta.EmbeddingContract.Encoder ||
		meta.DistanceMetric != meta.EmbeddingContract.Metric || meta.EmbeddingDim != meta.EmbeddingContract.Dim {
		return result, errors.New("invalid or inconsistent native READY receipt and collection manifest")
	}
	source, err := os.Open(c.source)
	if err != nil {
		return result, err
	}
	defer source.Close()
	srcInfo, err := source.Stat()
	if err != nil {
		return result, err
	}
	srcHash := sha256.New()
	parents, err := parentsFromLog(ctx, io.TeeReader(source, srcHash), &result)
	if err != nil {
		return result, err
	}
	if len(parents) != c.expected {
		return result, fmt.Errorf("expected %d live lexical parents, found %d", c.expected, len(parents))
	}
	result.Parents = len(parents)
	result.SourceSHA = hex.EncodeToString(srcHash.Sum(nil))
	result.NativeSourceSHA = ready.SourceSHA
	walPath := filepath.Join(coll, "meta.bin.wal")
	wal, err := os.Open(walPath)
	if err != nil {
		return result, err
	}
	defer wal.Close()
	walInfo, err := wal.Stat()
	if err != nil {
		return result, err
	}

	tmp, err := os.CreateTemp(dir, ".lexical-*")
	if err != nil {
		return result, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	writtenHash := sha256.New()
	buffer := bufio.NewWriter(io.MultiWriter(tmp, writtenHash))
	encoder := json.NewEncoder(buffer)
	walHash := sha256.New()
	var count, anchors int64
	written := 0
	err = store.WalkWALStrict(ctx, io.TeeReader(bufio.NewReaderSize(wal, 1<<20), walHash), meta.EmbeddingDim, walInfo.Size(), func(op byte, r store.SnapshotRecord) error {
		if op != store.OpInsert {
			return errors.New("verified shadow must contain only inserts")
		}
		count++
		// In the verified export each anchor ID equals its parent ID. Extra
		// parts are the only records in the reserved archive ID namespace.
		if !strings.HasPrefix(r.ID, archivechunk.Prefix) {
			anchors++
			if parents[r.ID] == nil {
				return nil
			}
		}
		var link struct {
			Link     lineage              `json:"archive_chunk"`
			Contract embcontract.Contract `json:"embedding_contract"`
		}
		if err := json.Unmarshal(r.Data, &link); err != nil || link.Link.Parent == "" {
			return errors.New("invalid archive_chunk metadata")
		}
		p := parents[link.Link.Parent]
		if p == nil {
			if parents[r.ID] != nil {
				return errors.New("lexical anchor has wrong native parent")
			}
			return nil
		}
		if link.Contract != *meta.EmbeddingContract {
			return errors.New("native row has a different embedding contract from its verified collection")
		}
		d, err := p.child(r, link.Link, ready.Version)
		if err != nil {
			return fmt.Errorf("native record %d: %w", count, err)
		}
		if err := encoder.Encode(d); err != nil {
			return err
		}
		written++
		return nil
	})
	if err != nil {
		return result, err
	}
	result.ShadowSHA = hex.EncodeToString(walHash.Sum(nil))
	if result.ShadowSHA != ready.ShadowSHA || count != ready.Chunks || anchors != ready.Parents {
		return result, errors.New("shadow WAL checksum or coverage differs from READY")
	}
	for _, p := range parents {
		if p.parts == 0 || p.next != p.parts || p.end != len(p.text) {
			return result, errors.New("lexical parent missing or has incomplete shadow coverage")
		}
		if p.parts > 1 {
			result.SplitParents++
		}
	}
	if written >= bm25.SnapshotDocumentLimit() {
		return result, fmt.Errorf("projected snapshot has %d documents, reaching the BM25 startup limit %d", written, bm25.SnapshotDocumentLimit())
	}
	if err := buffer.Flush(); err != nil {
		return result, err
	}
	if err := tmp.Sync(); err != nil {
		return result, err
	}
	size, err := tmp.Seek(0, io.SeekEnd)
	if err != nil {
		return result, err
	}
	if _, err = tmp.Seek(0, io.SeekStart); err != nil {
		return result, err
	}
	hash := sha256.New()
	idx, err := bm25.LoadSnapshotStrict(ctx, io.TeeReader(tmp, hash), size, written)
	if err != nil {
		return result, err
	}
	if idx.Len() != written || !bytes.Equal(hash.Sum(nil), writtenHash.Sum(nil)) {
		return result, errors.New("independent BM25 count or checksum mismatch")
	}
	result.Documents = idx.Len()
	result.OutputSHA = hex.EncodeToString(hash.Sum(nil))
	if err := unchanged(c.source, srcInfo); err != nil {
		return result, err
	}
	if err := unchanged(walPath, walInfo); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// link is atomic and refuses an existing output, including another
	// process's concurrently published sidecar.
	return result, os.Link(tmp.Name(), c.out)
}
