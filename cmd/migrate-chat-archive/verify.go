//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/stek0v/levara/internal/store"
)

type receipt struct {
	SourceSHA    string `json:"source_wal_sha256"`
	ShadowSHA    string `json:"shadow_wal_sha256"`
	Parents      int64  `json:"source_active_parents"`
	Chunks       int64  `json:"verified_chunks"`
	SplitParents int64  `json:"split_parents"`
	TextBytes    int64  `json:"source_text_bytes"`
	Contract     string `json:"embedding_version"`
}

func (j job) verify(ctx context.Context, q progress, publish bool) error {
	if q.parents != int64(j.cfg.Expected) || q.children < q.parents {
		return errors.New("job incomplete; resume build before verification")
	}
	f, err := os.Open(j.walPath)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != q.walBytes {
		return errors.New("wrong shadow WAL length")
	}
	h, err := checkpointHash(q)
	if err != nil {
		return err
	}
	got := receipt{SourceSHA: j.src.digest, Contract: contract.Fingerprint()}
	rows, err := j.db.QueryContext(ctx, "SELECT id,pos,size FROM live ORDER BY pos")
	if err != nil {
		return err
	}
	defer rows.Close()
	var p parent
	var next, offset, parts int
	var lastPos int64 = -1
	var metaBytes int64
	actual := sha256.New()
	err = store.WalkWALStrict(ctx, io.TeeReader(f, actual), contract.Dim, q.walBytes, func(op byte, r store.SnapshotRecord) error {
		var m struct {
			Link link `json:"archive_chunk"`
		}
		if err := json.Unmarshal(r.Data, &m); err != nil {
			return err
		}
		l := m.Link
		if next == parts {
			if !rows.Next() {
				if e := rows.Err(); e != nil {
					return e
				}
				return errors.New("unexpected extra shadow record")
			}
			var loc location
			if e := rows.Scan(&loc.id, &loc.pos, &loc.size); e != nil {
				return e
			}
			var e error
			p, e = j.src.parent(ctx, loc, j.cfg.Dim)
			if e != nil {
				return e
			}
			next, offset, parts = 0, 0, l.Parts
			lastPos = loc.pos
			got.Parents++
			if parts > 1 {
				got.SplitParents++
			}
		}
		if op != store.OpInsert || l.Parent != p.id || l.Field != p.field || l.Parts <= 0 || l.Parts != parts || l.Part != next || l.Part >= l.Parts || r.ID != childID(p.id, next) || l.Start != offset || l.End <= l.Start || l.End > len(p.text) || !utf8.ValidString(p.text[l.Start:l.End]) {
			return fmt.Errorf("incorrect shadow ID, parent or text boundary at source offset %d", lastPos)
		}
		expected, e := p.metadata(l)
		if e != nil {
			return e
		}
		if !bytes.Equal(expected, r.Data) {
			return fmt.Errorf("text/ACL/metadata differ at source offset %d, part %d", lastPos, next)
		}
		got.Chunks++
		got.TextBytes += int64(l.End - l.Start)
		metaBytes += int64(len(r.Data))
		next++
		offset = l.End
		if next == parts && offset != len(p.text) {
			return fmt.Errorf("incomplete text at source offset %d", lastPos)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if next != parts || rows.Next() || got.Parents != q.parents || got.Chunks != q.children || metaBytes != q.metaBytes || lastPos != q.pos {
		return errors.New("incomplete source coverage or extra shadow rows")
	}
	if err = rows.Err(); err != nil {
		return err
	}
	got.ShadowSHA = hex.EncodeToString(actual.Sum(nil))
	if got.ShadowSHA != hex.EncodeToString(h.Sum(nil)) {
		return errors.New("committed shadow checksum mismatch")
	}
	after, err := os.Stat(j.walPath)
	if err != nil {
		return err
	}
	if !os.SameFile(info, after) || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return errors.New("shadow changed during verification")
	}
	if err = j.src.verify(); err != nil {
		return err
	}
	manifest := filepath.Join(j.dir, "collection_meta.json")
	ready := filepath.Join(j.cfg.Work, "READY.json")
	if _, err = os.Stat(manifest); os.IsNotExist(err) && publish {
		if err = writeJSON(manifest, collectionMeta(j.cfg.Name, q.children)); err != nil {
			return err
		}
	}
	b, err := os.ReadFile(manifest)
	if err != nil {
		return err
	}
	var meta store.CollectionMeta
	if json.Unmarshal(b, &meta) != nil || meta.Name != j.cfg.Name || meta.RecordCount != int(q.children) || meta.EmbeddingModel != contract.Encoder || meta.EmbeddingContract == nil || *meta.EmbeddingContract != contract || meta.EmbeddingDim != contract.Dim || meta.EmbeddingVersion != contract.Fingerprint() || meta.DistanceMetric != contract.Metric {
		return errors.New("shadow collection contract/count mismatch")
	}
	if _, err = os.Stat(ready); os.IsNotExist(err) && publish {
		if err = writeJSON(ready, got); err != nil {
			return err
		}
	}
	b, err = os.ReadFile(ready)
	if err != nil {
		return err
	}
	var stored receipt
	if json.Unmarshal(b, &stored) != nil || stored != got {
		return errors.New("staged READY receipt differs from independent verification")
	}
	return json.NewEncoder(os.Stdout).Encode(got)
}
