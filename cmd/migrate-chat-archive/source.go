//go:build darwin || linux

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/stek0v/levara/internal/archivechunk"
	"github.com/stek0v/levara/internal/store"
)

const childPrefix = archivechunk.Prefix

// Only immutable snapshots are inputs. Recheck the open descriptor and the current
// path so replacement/checkpointing of a live file cannot certify a stale shadow.
type snapshot struct {
	f      *os.File
	info   os.FileInfo
	digest string
}

func openSnapshot(path string) (*snapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		f.Close()
		return nil, errors.New("source must be a nonempty regular WAL snapshot")
	}
	s := &snapshot{f: f, info: info}
	s.digest, err = fileDigest(f, info.Size())
	if err == nil {
		err = s.check()
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}
func fileDigest(f *os.File, size int64) (string, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(f, 0, size))
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	return hex.EncodeToString(h.Sum(nil)), err
}
func (s *snapshot) check() error {
	now, err := os.Stat(s.f.Name())
	if err != nil {
		return err
	}
	if !os.SameFile(s.info, now) || now.Size() != s.info.Size() || !now.ModTime().Equal(s.info.ModTime()) {
		return errors.New("source snapshot changed")
	}
	return nil
}
func (s *snapshot) verify() error {
	digest, err := fileDigest(s.f, s.info.Size())
	if err != nil {
		return err
	}
	if digest != s.digest {
		return errors.New("source snapshot hash changed")
	}
	return s.check()
}

// The native format stores the metadata in the WAL itself. Index only live
// offsets on disk, replaying upserts, deletes and reinsertions in physical order.
func (s *snapshot) index(ctx context.Context, db *sql.DB, dim, expected int) (err error) {
	var ready int
	if err = db.QueryRow("SELECT indexed FROM progress").Scan(&ready); err != nil || ready == 1 {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	put, err := tx.Prepare("INSERT INTO live(id,pos,size) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET pos=excluded.pos,size=excluded.size")
	if err != nil {
		return err
	}
	defer put.Close()
	del, err := tx.Prepare("DELETE FROM live WHERE id=?")
	if err != nil {
		return err
	}
	defer del.Close()
	var pos int64
	err = store.WalkWALStrict(ctx, io.NewSectionReader(s.f, 0, s.info.Size()), dim, s.info.Size(), func(op byte, r store.SnapshotRecord) error {
		size := int64(4 + 25 + len(r.ID) + len(r.Vector)*4 + len(r.Data))
		if !utf8.ValidString(r.ID) {
			return errors.New("source ID is not valid UTF-8")
		}
		var e error
		if op == store.OpDelete {
			_, e = del.Exec(r.ID)
		} else {
			_, e = put.Exec(r.ID, pos, size)
		}
		pos += size
		return e
	})
	if err != nil {
		return err
	}
	var total, collisions int
	if err = tx.QueryRow("SELECT COUNT(*),coalesce(sum(substr(id,1,?)=?),0) FROM live", len(childPrefix), childPrefix).Scan(&total, &collisions); err != nil {
		return err
	}
	if pos != s.info.Size() || total != expected || collisions != 0 {
		return fmt.Errorf("source inventory mismatch: active=%d expected=%d reserved IDs=%d verified bytes=%d expected bytes=%d", total, expected, collisions, pos, s.info.Size())
	}
	if err = s.check(); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE progress SET indexed=1"); err != nil {
		return err
	}
	return tx.Commit()
}

type location struct {
	id        string
	pos, size int64
}

func batchAfter(ctx context.Context, db *sql.DB, after int64, limit int) ([]location, error) {
	rows, err := db.QueryContext(ctx, "SELECT id,pos,size FROM live WHERE pos>? ORDER BY pos LIMIT ?", after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []location
	for rows.Next() {
		var l location
		if err := rows.Scan(&l.id, &l.pos, &l.size); err != nil {
			return nil, err
		}
		batch = append(batch, l)
	}
	return batch, rows.Err()
}
func (s *snapshot) parent(ctx context.Context, l location, dim int) (parent, error) {
	var p parent
	err := store.WalkWALStrict(ctx, io.NewSectionReader(s.f, l.pos, l.size), dim, l.size, func(op byte, r store.SnapshotRecord) error {
		if op != store.OpInsert || r.ID != l.id || p.id != "" {
			return errors.New("source record disagrees with live inventory")
		}
		var err error
		p, err = parseParent(r.ID, r.Data)
		return err
	})
	if err == nil && p.id == "" {
		err = io.ErrUnexpectedEOF
	}
	return p, err
}

func childID(id string, part int) string {
	return archivechunk.ID(id, part)
}

func simpleName(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\\x00")
}
