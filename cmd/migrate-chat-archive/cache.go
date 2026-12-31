//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"unicode/utf8"

	"github.com/stek0v/levara/internal/store"
)

// Only offsets and integrity checks are stored. The destination WAL already
// holds the little-endian float32 values, and every parent retains its own row.
const cacheSchema = `
CREATE TABLE IF NOT EXISTS archive_vectors (
  input BLOB PRIMARY KEY, vec_offset INTEGER NOT NULL, checksum BLOB NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS archive_splits (
  input BLOB PRIMARY KEY, ranges BLOB NOT NULL, checksum BLOB NOT NULL
) WITHOUT ROWID;`

type reuseCache struct {
	tx        *sql.Tx
	file      *os.File
	wal       *store.WAL
	committed int64
	limit     int
	scope     [sha256.Size]byte
}

func cacheScope(limit int) [sha256.Size]byte {
	// Bump the ABI for a tokenizer, splitting rule or vector encoding change.
	return sha256.Sum256([]byte(fmt.Sprintf("archive-cache-v1\x00%s\x00%s\x00%s\x00add_special+parse_special\x00%d",
		pinnedGGUF, contract.Fingerprint(), documentPrompt, limit)))
}

func cacheDigest(key [sha256.Size]byte, value []byte) [sha256.Size]byte {
	h := sha256.New()
	h.Write(key[:])
	h.Write(value)
	var result [sha256.Size]byte
	h.Sum(result[:0])
	return result
}

// Tokenization is deterministic for the pinned model and split ABI. Ranges
// carry only end offsets and token counts, never metadata from an earlier row.
func (c reuseCache) split(ctx context.Context, p *provider, text string) ([]piece, error) {
	key := cacheDigest(c.scope, []byte(text))
	var encoded, checksum []byte
	err := c.tx.QueryRowContext(ctx, "SELECT ranges,checksum FROM archive_splits WHERE input=?", key[:]).Scan(&encoded, &checksum)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	digest := cacheDigest(key, encoded)
	if err == nil && bytes.Equal(checksum, digest[:]) {
		if parts := decodeRanges(encoded, text, c.limit); parts != nil {
			return parts, nil
		}
	}
	parts, err := p.split(ctx, text, c.limit)
	if err != nil {
		return nil, err
	}
	encoded = nil
	for _, part := range parts {
		encoded = binary.AppendUvarint(encoded, uint64(part.end-part.start))
		encoded = binary.AppendUvarint(encoded, uint64(part.tokens))
	}
	digest = cacheDigest(key, encoded)
	_, err = c.tx.ExecContext(ctx, "INSERT OR REPLACE INTO archive_splits VALUES(?,?,?)", key[:], encoded, digest[:])
	return parts, err
}

func decodeRanges(encoded []byte, text string, limit int) []piece {
	start := 0
	var parts []piece
	for len(encoded) != 0 {
		width, n := binary.Uvarint(encoded)
		if n <= 0 || width == 0 || width > uint64(len(text)-start) {
			return nil
		}
		tokens, m := binary.Uvarint(encoded[n:])
		if m <= 0 || tokens == 0 || tokens > uint64(limit) {
			return nil
		}
		end := start + int(width)
		if end < len(text) && !utf8.RuneStart(text[end]) {
			return nil
		}
		parts = append(parts, piece{start, end, int(tokens)})
		start, encoded = end, encoded[n+m:]
	}
	if start != len(text) {
		return nil
	}
	return parts
}

func (c reuseCache) lookup(ctx context.Context, key [sha256.Size]byte, written int64) ([]float32, error) {
	var offset int64
	var checksum []byte
	err := c.tx.QueryRowContext(ctx, "SELECT vec_offset,checksum FROM archive_vectors WHERE input=?", key[:]).Scan(&offset, &checksum)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	size := contract.Dim * 4
	if offset < 0 || offset > written-int64(size) {
		return nil, nil
	}
	data := make([]byte, size)
	_, err = c.file.ReadAt(data, offset)
	if errors.Is(err, io.EOF) && offset >= c.committed {
		// A repeated input may reference an earlier write in this same SQLite
		// transaction that has not left the WAL writer's buffer yet.
		if err = c.wal.FlushAsync(); err != nil {
			return nil, err
		}
		_, err = c.file.ReadAt(data, offset)
	}
	if err != nil {
		return nil, err
	}
	digest := cacheDigest(key, data)
	if !bytes.Equal(checksum, digest[:]) {
		return nil, nil
	}
	vec := make([]float32, contract.Dim)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[4*i:]))
	}
	return vec, nil
}

func (c reuseCache) remember(ctx context.Context, key [sha256.Size]byte, offset int64, vec []float32) error {
	raw := make([]byte, 0, len(vec)*4)
	for _, f := range vec {
		raw = binary.LittleEndian.AppendUint32(raw, math.Float32bits(f))
	}
	sum := cacheDigest(key, raw)
	_, err := c.tx.ExecContext(ctx, "INSERT OR REPLACE INTO archive_vectors VALUES(?,?,?)", key[:], offset, sum[:])
	return err
}

func (c reuseCache) writeBatch(ctx context.Context, p *provider, items []output, q *progress) error {
	keys := make([][sha256.Size]byte, len(items))
	vectors := make(map[[sha256.Size]byte][]float32, len(items))
	var misses []output
	var missingKeys [][sha256.Size]byte
	for i, item := range items {
		key := cacheDigest(c.scope, []byte(item.text))
		keys[i] = key
		if _, seen := vectors[key]; seen {
			continue
		}
		vec, err := c.lookup(ctx, key, q.walBytes)
		if err != nil {
			return err
		}
		vectors[key] = vec
		if vec == nil {
			misses = append(misses, item)
			missingKeys = append(missingKeys, key)
		}
	}
	fresh := make(map[[sha256.Size]byte]bool, len(misses))
	if len(misses) > 0 {
		inferred, err := p.vectors(ctx, misses)
		if err != nil {
			return err
		}
		for i, key := range missingKeys {
			vectors[key], fresh[key] = inferred[i], true
		}
	}
	for i, item := range items {
		key, frame := keys[i], q.walBytes
		vec := vectors[key]
		if err := c.wal.WriteEntryNoFlush(store.OpInsert, item.id, vec, item.meta, store.FileLocation{Offset: q.metaBytes, Length: int32(len(item.meta))}); err != nil {
			return err
		}
		if fresh[key] {
			// Native frame size, operation byte, ID length + ID, vector byte length.
			vectorOffset := frame + int64(4+1+4+len(item.id)+4)
			if err := c.remember(ctx, key, vectorOffset, vec); err != nil {
				return err
			}
			delete(fresh, key)
		}
		q.walBytes += int64(4 + 25 + len(item.id) + 4*len(vec) + len(item.meta))
		q.metaBytes += int64(len(item.meta))
		q.children++
	}
	return nil
}
