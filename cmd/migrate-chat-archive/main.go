//go:build darwin || linux

// migrate-chat-archive builds an offline native Levara shadow from a frozen WAL.
// Run with -help for the local prepare, resume and verification commands.
package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash"
	"io"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"
	"github.com/stek0v/levara/internal/store"
	"golang.org/x/sys/unix"
)

type config struct {
	Source, Work, Name, Origin, GGUF string
	Dim, Expected, Batch, Tokens     int
	Verify                           bool
	MinFree                          uint64
}
type identity struct {
	Format                                int
	SourceSHA256, Name, EmbeddingVersion  string
	SourceBytes                           int64
	SourceDim, ExpectedParents, MaxTokens int
}
type progress struct {
	pos, parents, children, walBytes, metaBytes int64
	state                                       []byte
}
type job struct {
	cfg          config
	src          *snapshot
	db           *sql.DB
	dir, walPath string
	provider     *provider
}

func main() {
	var c config
	flag.StringVar(&c.Source, "source-wal", "", "read-only copy of the complete single-shard source meta.bin.wal")
	flag.StringVar(&c.Work, "work", "", "new private staging directory, or the same job directory to resume")
	flag.StringVar(&c.Name, "name", "chat-imports-v2", "logical collection name after cutover")
	flag.StringVar(&c.Origin, "llama", "", "local llama-server HTTP origin, for example http://127.0.0.1:9102")
	flag.StringVar(&c.GGUF, "gguf", os.Getenv("LEVARA_GEMMA_GGUF"), "local pinned Q8_0 file for persistent cache across restarts")
	flag.IntVar(&c.Dim, "source-dim", 768, "source vector dimensions")
	flag.IntVar(&c.Expected, "expected-parents", 0, "required authoritative count of active source IDs at the snapshot")
	flag.IntVar(&c.Batch, "batch", 4, "embed at most this many chunks per request (1..64)")
	flag.IntVar(&c.Tokens, "max-tokens", 1800, "maximum tokens including the Gemma document prompt and special tokens")
	flag.Uint64Var(&c.MinFree, "min-free-bytes", 0, "required available bytes on the staging volume before each group (0 disables)")
	flag.BoolVar(&c.Verify, "verify-only", false, "independently verify the completed local shadow; no llama or writes required")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, unix.SIGTERM)
	defer stop()
	if err := run(ctx, c); err != nil {
		log.Fatal(err)
	}
}

const schema = `
CREATE TABLE live(id TEXT PRIMARY KEY NOT NULL,pos INTEGER NOT NULL UNIQUE,size INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE progress(indexed INTEGER NOT NULL,pos INTEGER NOT NULL,parents INTEGER NOT NULL,children INTEGER NOT NULL,wal_bytes INTEGER NOT NULL,meta_bytes INTEGER NOT NULL,hash_state BLOB NOT NULL);
INSERT INTO progress VALUES(0,-1,0,0,0,0,x'');`

func run(ctx context.Context, c config) error {
	return runWithGGUF(ctx, c, pinnedGGUF)
}

func runWithGGUF(ctx context.Context, c config, expectedGGUF string) error {
	if c.Source == "" || c.Work == "" || !simpleName(c.Name) || c.Dim < 1 || c.Dim > 65536 || c.Expected < 1 || c.Tokens < 16 || c.Tokens > 8192 || c.Batch < 1 || c.Batch > 64 {
		return errors.New("required: immutable source-wal, private work dir, expected-parents, valid name/dimension, max-tokens 16..8192, batch 1..64")
	}
	var p *provider
	var scope [sha256.Size]byte
	var err error
	if !c.Verify {
		p, err = localProvider(c.Origin)
		if err != nil {
			return err
		}
		scope, err = p.reuseScope(ctx, c.GGUF, expectedGGUF, c.Tokens)
		if err != nil {
			return err
		}
	}
	src, err := openSnapshot(c.Source)
	if err != nil {
		return err
	}
	defer src.f.Close()
	work, err := filepath.Abs(c.Work)
	if err != nil {
		return err
	}
	ident := identity{1, src.digest, c.Name, contract.Fingerprint(), src.info.Size(), c.Dim, c.Expected, c.Tokens}
	init := false
	if !c.Verify {
		err = os.Mkdir(work, 0700)
		if err == nil {
			init = true
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	info, err := os.Lstat(work)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("work must be a private directory")
	}
	// Lock the directory itself; check ownership before creating any files in an existing path.
	lock, err := os.Open(work)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("job in use: %w", err)
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	marker := filepath.Join(work, "job.json")
	coll := filepath.Join(work, "collections", c.Name)
	walPath := filepath.Join(coll, "meta.bin.wal")
	dbPath := filepath.Join(work, "state.sqlite")
	if init {
		if err = os.MkdirAll(coll, 0700); err != nil {
			return err
		}
		stub, e := os.OpenFile(walPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		if err = stub.Close(); err != nil {
			return err
		}
	} else {
		b, e := os.ReadFile(marker)
		var stored identity
		if e != nil || json.Unmarshal(b, &stored) != nil || stored != ident {
			return errors.New("existing staging directory belongs to another job or the source/configuration changed")
		}
	}
	u := url.URL{Scheme: "file", Path: dbPath}
	mode := "rw"
	if init {
		mode = "rwc"
	} else if c.Verify {
		mode = "ro"
	}
	db, err := sql.Open("sqlite3", u.String()+"?mode="+mode)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if init {
		tx, e := db.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		defer tx.Rollback()
		if _, e = tx.Exec(schema); e != nil {
			return e
		}
		if e = tx.Commit(); e != nil {
			return e
		}
		if err = writeJSON(marker, ident); err != nil {
			return err
		}
	}
	j := job{c, src, db, coll, walPath, p}
	if !c.Verify {
		if err = requireSpace(coll, c.MinFree); err != nil {
			return err
		}
		if err = src.index(ctx, db, c.Dim, c.Expected); err != nil {
			return err
		}
	}
	var q progress
	if err = db.QueryRow("SELECT pos,parents,children,wal_bytes,meta_bytes,hash_state FROM progress").Scan(&q.pos, &q.parents, &q.children, &q.walBytes, &q.metaBytes, &q.state); err != nil {
		return err
	}
	if !c.Verify {
		if err = j.build(ctx, &q, scope); err != nil {
			return err
		}
	}
	return j.verify(ctx, q, !c.Verify)
}

func writeJSON(path string, value any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".manifest-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = json.NewEncoder(f).Encode(value); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func requireSpace(path string, minimum uint64) error {
	if minimum == 0 {
		return nil
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return err
	}
	available := uint64(stat.Bavail) * uint64(stat.Bsize)
	if available < minimum {
		return fmt.Errorf("staging volume has %d available bytes, below -min-free-bytes %d; resume when space is available", available, minimum)
	}
	return nil
}

func checkpointHash(q progress) (hash.Hash, error) {
	h := sha256.New()
	if len(q.state) > 0 {
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(q.state); err != nil {
			return nil, err
		}
	} else if q.walBytes != 0 {
		return nil, errors.New("missing output checksum")
	}
	return h, nil
}
func validatePrefix(f *os.File, q progress) (hash.Hash, error) {
	h, err := checkpointHash(q)
	if err != nil {
		return nil, err
	}
	digest, err := fileDigest(f, q.walBytes)
	if err != nil {
		return nil, err
	}
	if digest != hex.EncodeToString(h.Sum(nil)) {
		return nil, errors.New("shadow WAL differs from last committed checksum")
	}
	return h, nil
}
func (j job) build(ctx context.Context, q *progress, scope [sha256.Size]byte) (err error) {
	f, err := os.OpenFile(j.walPath, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	h, err := validatePrefix(f, *q)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() > q.walBytes {
		if q.parents == int64(j.cfg.Expected) {
			return errors.New("completed WAL has unexpected extra bytes")
		}
		if err = f.Truncate(q.walBytes); err != nil {
			return err
		}
	}
	if q.parents == int64(j.cfg.Expected) {
		return nil
	}
	if _, err = j.db.ExecContext(ctx, cacheSchema); err != nil {
		return err
	}
	w, err := store.OpenWal(j.walPath)
	if err != nil {
		return err
	}
	defer func() {
		if e := w.Close(); err == nil {
			err = e
		}
	}()
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = j.src.check(); err != nil {
			return err
		}
		// Keep the output fsync/checkpoint rate independent of the inference batch size.
		locations, e := batchAfter(ctx, j.db, q.pos, 64)
		if e != nil {
			return e
		}
		if len(locations) == 0 {
			break
		}
		if e = requireSpace(j.dir, j.cfg.MinFree); e != nil {
			return e
		}
		if err = j.buildCheckpoint(ctx, f, w, h, locations, q, scope); err != nil {
			return err
		}
		if q.parents%1024 == 0 || q.parents == int64(j.cfg.Expected) {
			log.Printf("committed parents=%d/%d chunks=%d", q.parents, j.cfg.Expected, q.children)
		}
	}
	return nil
}

// The WAL is flushed before publishing its offsets and checksum. A failed
// transaction leaves only an uncommitted tail that build truncates on resume.
func (j job) buildCheckpoint(ctx context.Context, f *os.File, w *store.WAL, h hash.Hash, locations []location, q *progress, scope [sha256.Size]byte) error {
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cache := reuseCache{tx: tx, file: f, wal: w, committed: q.walBytes, limit: j.cfg.Tokens, scope: scope}
	oldSize := q.walBytes
	pending := make([]output, 0, j.cfg.Batch)
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		if err := cache.writeBatch(ctx, j.provider, pending, q); err != nil {
			return err
		}
		pending = pending[:0]
		return nil
	}
	for _, l := range locations {
		p, e := j.src.parent(ctx, l, j.cfg.Dim)
		if e != nil {
			return fmt.Errorf("source offset %d: %w", l.pos, e)
		}
		parts, e := cache.split(ctx, j.provider, p.text)
		if e != nil {
			return fmt.Errorf("tokenize at source offset %d: %w", l.pos, e)
		}
		for i, part := range parts {
			meta, e := p.metadata(link{p.id, p.field, i, len(parts), part.start, part.end})
			if e != nil {
				return e
			}
			pending = append(pending, output{childID(p.id, i), p.text[part.start:part.end], meta, part.tokens})
			if len(pending) == cap(pending) {
				if e := flush(); e != nil {
					return fmt.Errorf("embed at source offset %d: %w", l.pos, e)
				}
			}
		}
		q.parents++
		q.pos = l.pos
	}
	if err = flush(); err != nil {
		return err
	}
	if err = w.FlushAsync(); err != nil {
		return err
	}
	n, e := io.Copy(h, io.NewSectionReader(f, oldSize, q.walBytes-oldSize))
	if e != nil {
		return e
	}
	if n != q.walBytes-oldSize {
		return io.ErrUnexpectedEOF
	}
	q.state, e = h.(encoding.BinaryMarshaler).MarshalBinary()
	if e != nil {
		return e
	}
	if _, err = tx.ExecContext(ctx, "UPDATE progress SET pos=?,parents=?,children=?,wal_bytes=?,meta_bytes=?,hash_state=?", q.pos, q.parents, q.children, q.walBytes, q.metaBytes, q.state); err != nil {
		return err
	}
	return tx.Commit()
}

func collectionMeta(name string, count int64) store.CollectionMeta {
	now := time.Now().UTC().Format(time.RFC3339)
	return store.CollectionMeta{Name: name, EmbeddingModel: contract.Encoder, EmbeddingDim: contract.Dim, DistanceMetric: contract.Metric, EmbeddingContract: &contract, EmbeddingVersion: contract.Fingerprint(), RecordCount: int(count), CreatedAt: now, UpdatedAt: now}
}
