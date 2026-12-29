package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/backup"
	"github.com/stek0v/levara/pkg/embcontract"
	"github.com/stek0v/levara/pkg/embed"
	"golang.org/x/sync/errgroup"
)

type personalMigration struct {
	ID          string         `json:"id"`
	Backup      string         `json:"backup"`
	Digest      string         `json:"source_sha256"`
	Model       string         `json:"target_model"`
	Collections map[string]int `json:"collections"`
}

// Only the registered data directory is live. A crash leaves either the
// untouched source or the verified replacement there, never a partial build.
func migratePersonal(ctx context.Context, state, id string, e personalEmbedding) (*personalMigration, error) {
	registry, err := backup.AcquireOfflineLease(state)
	if err != nil {
		return nil, err
	}
	defer registry.Close()
	r, err := loadPersonalRegistry(filepath.Join(state, "registry.json"))
	if err != nil {
		return nil, err
	}
	path := r.projects[id]
	root, err := filepath.EvalSymlinks(path)
	if err != nil || path == "" || root != path || root == "/" {
		return nil, errors.New("migrate requires a registered project at its original path")
	}
	dir := filepath.Join(root, ".levara")
	actual, err := personalIdentity(dir)
	if err != nil {
		return nil, err
	}
	if id != actual {
		return nil, errors.New("migration project ID mismatch")
	}
	abs, err := filepath.Abs(state)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(dir, real); err != nil || filepath.IsLocal(rel) {
		return nil, errors.New("registry inside project storage")
	}
	src := filepath.Join(dir, "data")
	lease, err := backup.AcquireOfflineLease(src)
	if err != nil {
		return nil, err
	}
	defer lease.Close()
	digest, err := transferDigest(src, id, root)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(dir, ".migration-")
	if err != nil {
		return nil, err
	}
	published := false
	defer func() {
		if !published {
			os.RemoveAll(tmp)
		}
	}()
	stage := filepath.Join(tmp, "data")
	if err = os.Mkdir(stage, 0700); err != nil {
		return nil, err
	}
	if err = os.CopyFS(stage, os.DirFS(src)); err != nil {
		return nil, err
	}
	next, err := backup.AcquireOfflineLease(stage)
	if err != nil {
		return nil, err
	}
	defer next.Close()
	check := func(path string) error {
		got, err := transferDigest(path, id, root)
		if err != nil {
			return err
		}
		if got != digest {
			return errors.New("migration source or copy changed")
		}
		return nil
	}
	if err = check(stage); err != nil {
		return nil, err
	}
	receipt := &personalMigration{id, stage, digest, e.model, make(map[string]int)}
	if err = receipt.rebuild(ctx, tmp, e); err != nil {
		return nil, err
	}
	if err = e.checkCollections(tmp); err != nil {
		return nil, err
	}
	if err = writePersonalJSON(filepath.Join(tmp, "migration.json"), receipt); err != nil {
		return nil, err
	}
	if err = syncMigration(tmp); err != nil {
		return nil, err
	}
	if err = syncPersonalDir(dir); err != nil {
		return nil, err
	}
	if err = check(src); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = exchangePersonalData(src, stage); err != nil {
		return nil, fmt.Errorf("atomic data exchange: %w", err)
	}
	published = true
	if err = errors.Join(syncPersonalDir(tmp), syncPersonalDir(dir)); err != nil {
		return nil, fmt.Errorf("migration switched, backup at %s, directory sync failed: %w", stage, err)
	}
	return receipt, nil
}

func syncMigration(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			err = syncMigration(path)
		} else {
			err = syncPersonalDir(path)
		}
		if err != nil {
			return err
		}
	}
	return syncPersonalDir(dir)
}

func (m *personalMigration) rebuild(ctx context.Context, tmp string, e personalEmbedding) (err error) {
	base := filepath.Join(tmp, "data", "personal", "collections")
	entries, err := os.ReadDir(base)
	if err != nil {
		return err
	}
	var source personalEmbedding
	for _, entry := range entries {
		col, ok := personalMemoryCollection(entry.Name())
		if !ok {
			continue
		}
		if !entry.IsDir() || entry.Name() == "_memories_" {
			return errors.New("invalid memory collection")
		}
		raw, err := os.ReadFile(filepath.Join(base, entry.Name(), "collection_meta.json"))
		if err != nil {
			return err
		}
		var meta store.CollectionMeta
		if json.Unmarshal(raw, &meta) != nil || strings.TrimSpace(meta.EmbeddingModel) == "" {
			return errors.New("missing source encoder")
		}
		if meta.ArchivedFrom != "" || meta.ArchiveReason != "" || meta.RetentionUntil != "" || meta.Domain != "" {
			return errors.New("cannot replace archived or domain-specific memory index")
		}
		source = personalEmbedding{e.endpoint, meta.EmbeddingModel, 128}
		m.Collections[col] = 0
	}
	if source.model == "" {
		return errors.New("no 128-dimensional Personal memory index")
	}
	if err = source.checkCollections(tmp); err != nil {
		return err
	}
	u := url.URL{Scheme: "file", Path: filepath.Join(tmp, "data", "levara.db"), RawQuery: "mode=rw"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer func() { err = errors.Join(err, db.Close()) }()
	var stored, integrity string
	if err = db.QueryRowContext(ctx, "SELECT id FROM personal_project WHERE singleton=1").Scan(&stored); err != nil {
		return err
	}
	if stored != m.ID {
		return errors.New("migration database ID mismatch")
	}
	if err = db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return errors.New("migration SQLite integrity check failed")
	}
	if err = db.QueryRowContext(ctx, "SELECT count(*) FROM pragma_foreign_key_check").Scan(&stored); err != nil {
		return err
	}
	if stored != "0" {
		return errors.New("migration SQLite foreign key check failed")
	}
	if err = checkPersonalPendingEncoder(db, source.model, 128); err != nil {
		return err
	}
	// Preserve leases, retry history and unbound jobs. Only the staged DB changes.
	if _, err = db.ExecContext(ctx, `UPDATE memory_index_jobs SET embed_model=?,embed_dimension=768
 WHERE operation='upsert_vector' AND status IN ('pending','running','failed')
 AND (embed_model<>'' OR embed_dimension<>0)`, e.model); err != nil {
		return err
	}
	// SQLite can measure the stored bytes without reading large text into Go.
	rows, err := db.QueryContext(ctx, `SELECT collection_name,count(*),sum(octet_length(id)),
 max(octet_length(id)+octet_length(key)+octet_length(value)+octet_length(type)+octet_length(owner_id))
 FROM memories WHERE superseded_by='' AND valid_until IS NULL GROUP BY collection_name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var col string
		var count int
		var idBytes, widest int64
		if err = rows.Scan(&col, &count, &idBytes, &widest); err != nil {
			return err
		}
		if strings.ContainsAny(col, "/\\\x00") {
			return errors.New("unsafe memory collection name")
		}
		if widest+int64(len(col)) > 1<<20 {
			return errors.New("memory exceeds the 1 MiB WAL metadata limit")
		}
		// Even with bounded vector blocks, the snapshot and its validator need
		// per-node topology, IDs and offsets. Check every collection before encoding.
		if !fitsMigrationGraph(count, idBytes, debug.SetMemoryLimit(-1)) {
			return fmt.Errorf("collection %q exceeds the migration graph budget (%d rows), increase -memory-mib and check GOMEMLIMIT", col, count)
		}
		m.Collections[col] = count
	}
	if err = rows.Err(); err != nil {
		return err
	}
	contract := embcontract.Contract{Encoder: e.model, Dim: 768, Metric: "cosine"}.Normalized()
	client, err := embed.NewClient(e.endpoint, e.model, 16, 1).WithoutRedirects().WithCollectionRoutes("{}", contract)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, ok := personalMemoryCollection(entry.Name()); ok {
			if err = os.RemoveAll(filepath.Join(base, entry.Name())); err != nil {
				return err
			}
		}
	}
	for _, col := range slices.Sorted(maps.Keys(m.Collections)) {
		count := m.Collections[col]
		name := "_memories"
		if col != "" {
			name += "_" + col
		}
		path := filepath.Join(base, name)
		if err = os.Mkdir(path, 0700); err != nil {
			return err
		}
		if err = buildPersonalWAL(ctx, db, col, path, count, client); err != nil {
			return fmt.Errorf("rebuild %q: %w", name, err)
		}
		now := time.Now().UTC().Format(time.RFC3339)
		meta := store.CollectionMeta{Name: name, EmbeddingModel: e.model, EmbeddingDim: 768, DistanceMetric: "cosine", EmbeddingVersion: contract.Fingerprint(), EmbeddingContract: &contract, RecordCount: count, CreatedAt: now, UpdatedAt: now}
		if err = writePersonalJSON(filepath.Join(path, "collection_meta.json"), meta); err != nil {
			return err
		}
	}
	return nil
}

// Admission estimate, not a hard RSS limit. Reserve 16 MiB for two vector
// pages and fixed work, then allow 1 KiB of links/maps and two ID copies per row.
func fitsMigrationGraph(count int, idBytes, limit int64) bool {
	remaining := limit - (16 << 20)
	return remaining >= 0 && idBytes <= remaining/2 && int64(count) <= (remaining-2*idBytes)/1024
}

// Keep the ordered set narrow. SQLite can walk the primary key against an
// ID list instead of sorting every value and owner in a temporary B-tree.
const migrationRecordsSQL = `SELECT id,key,value,type,owner_id FROM memories WHERE id IN (
    SELECT id FROM memories WHERE collection_name=? AND superseded_by='' AND valid_until IS NULL
) ORDER BY id`

// One graph writer processes the previous batch while the encoder computes
// the next one. Never queue the rest of the collection in memory.
func buildPersonalWAL(ctx context.Context, db *sql.DB, col, path string, count int, client *embed.Client) error {
	rows, err := db.QueryContext(ctx, migrationRecordsSQL, col)
	if err != nil {
		return err
	}
	defer rows.Close()
	file := filepath.Join(path, "meta.bin")
	metadata, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	output := bufio.NewWriter(metadata)
	wal, err := store.OpenWal(file + ".wal")
	if err != nil {
		metadata.Close()
		return err
	}
	// Match the Personal worker's server defaults (the library defaults differ).
	cfg := store.DefaultHNSWConfig()
	cfg.EfSearchMult, cfg.EfSearchMin = 8, 64
	graph := store.NewMigrationGraph(768, count, cfg)
	var build errgroup.Group
	build.SetLimit(1)
	expected := sha256.New()
	var offset int64
	version := client.ContractVersion()
	writeBatch := func() error {
		var texts []string
		var batch []store.SnapshotRecord
		// Stop at 256 KiB plus at most one WAL-sized record.
		batchBytes := 0
		for len(batch) < 16 && batchBytes < 256<<10 && rows.Next() {
			var id, key, value, typ, owner string
			if err := rows.Scan(&id, &key, &value, &typ, &owner); err != nil {
				return err
			}
			data, err := json.Marshal(map[string]string{"memory_id": id, "key": key, "value": value, "type": typ, "owner_id": owner, "collection": col, "embedding_version": version})
			if err != nil {
				return err
			}
			if len(data) > 1<<20 {
				return errors.New("memory exceeds the 1 MiB WAL metadata limit")
			}
			batchBytes += len(data)
			texts = append(texts, key+" "+value)
			batch = append(batch, store.SnapshotRecord{ID: id, Data: data})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(batch) == 0 {
			return errors.New("missing SQL memory rows")
		}
		vectors, err := client.EmbedTexts(ctx, texts)
		if err != nil {
			// Provider errors can contain the entire request body.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, embed.ErrCollectionRoute) {
				return errors.New("wrong embedding model or dimension")
			}
			return errors.New("embedding request failed or invalid response")
		}
		for i := range batch {
			batch[i].Vector = vectors[i]
			rec := batch[i]
			var norm float32
			for _, v := range rec.Vector {
				norm += v * v
			}
			if len(rec.Vector) != 768 || !(norm > 0) || math.IsInf(float64(norm), 0) {
				return errors.New("invalid 768-dimensional embedding")
			}
			loc := store.FileLocation{Offset: offset, Length: int32(len(rec.Data))}
			if err := wal.WriteEntryNoFlush(store.OpInsert, rec.ID, rec.Vector, rec.Data, loc); err != nil {
				return err
			}
			if _, err := output.Write(rec.Data); err != nil {
				return err
			}
			hashMigrationRecord(expected, rec)
			offset += int64(loc.Length)
			count--
		}
		if graph != nil {
			build.Go(func() error { return graph.AddBatch(ctx, batch) })
		}
		return nil
	}
	for count > 0 {
		if err = writeBatch(); err != nil {
			break
		}
	}
	if err = errors.Join(err, wal.Close(), output.Flush(), metadata.Close(), build.Wait()); err != nil {
		return err
	}
	if count != 0 || rows.Next() {
		return errors.New("memory count changed")
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = verifyPersonalWAL(ctx, file+".wal", expected.Sum(nil)); err != nil {
		return err
	}
	if graph != nil {
		return graph.Publish(ctx, path)
	}
	return nil
}

func hashMigrationRecord(h hash.Hash, r store.SnapshotRecord) {
	fmt.Fprintf(h, "%d:%s%d:", len(r.ID), r.ID, len(r.Data))
	h.Write(r.Data)
	binary.Write(h, binary.LittleEndian, r.Vector)
}

func verifyPersonalWAL(ctx context.Context, path string, want []byte) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	actual := sha256.New()
	err = store.WalkWALStrict(ctx, bufio.NewReader(f), 768, st.Size(), func(op byte, r store.SnapshotRecord) error {
		if op != store.OpInsert {
			return errors.New("unexpected migration WAL operation")
		}
		hashMigrationRecord(actual, r)
		return nil
	})
	if err != nil {
		return err
	}
	if !bytes.Equal(actual.Sum(nil), want) {
		return errors.New("migration WAL content mismatch")
	}
	return nil
}
