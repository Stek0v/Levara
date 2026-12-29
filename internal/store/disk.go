package store

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// FileLocation identifies a byte range within the DiskStore's metadata file.
// It is persisted in the WAL so that metadata can be relocated after recovery.
type FileLocation struct {
	Offset int64
	Length int32
}

// DiskStore is an append-only file store for JSON record metadata (meta.bin).
//
// Each [DiskStore.Write] appends data to the file and returns a [FileLocation]
// that can be used later with [DiskStore.Read] for random-access retrieval.
// The file is never compacted in-place; during crash recovery the WAL rebuilds
// it from scratch via [DiskStore.Truncate].
type DiskStore struct {
	mu     sync.RWMutex
	file   *os.File
	pos    int64  // current write position
	prefix []byte // immutable metadata from a small snapshot replay
}

// NewDiskStore opens (or creates) the metadata file at path and returns a DiskStore.
// Parent directories are created with mode 0755 if they do not exist.
func NewDiskStore(path string) (*DiskStore, error) {

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create directories for disk store: %w", err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to open disk store: %w", err)
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	return &DiskStore{
		file: f,
		pos:  info.Size(),
	}, nil
}

// Write appends data to the metadata file and returns its [FileLocation].
// The write is not fsynced; durability is ensured by the WAL.
func (ds *DiskStore) Write(data []byte) (FileLocation, error) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	loc, err := ds.appendMetadata(ds.file, data)
	// Replacements can reread their last metadata on every write. Extend
	// only the contiguous replay prefix, never past its original byte budget.
	if err == nil && ds.prefix != nil && loc.Offset == int64(len(ds.prefix)) && ds.pos <= 32<<10 {
		ds.prefix = append(ds.prefix, data...)
	}
	return loc, err
}

// During recovery the store has a single owner and no readers. Flush before
// publishing it; on any failure discard the store and replay the WAL again.
func (ds *DiskStore) replayWriter() *bufio.Writer {
	return bufio.NewWriterSize(ds.file, 64<<10)
}

func (ds *DiskStore) appendMetadata(w io.Writer, data []byte) (FileLocation, error) {
	loc := FileLocation{
		Offset: ds.pos,
		Length: int32(len(data)),
	}

	n, err := w.Write(data)
	// O_APPEND advances the end even on a short write (e.g. ENOSPC).
	ds.pos += int64(n)
	if err != nil {
		return FileLocation{}, err
	}
	return loc, nil
}

// Read returns caller-owned bytes. Reads outside the immutable prefix
// use pread and may run concurrently with other reads.
func (ds *DiskStore) Read(loc FileLocation) ([]byte, error) {
	ds.mu.RLock()
	defer ds.mu.RUnlock()

	if loc.Length <= 0 || loc.Offset < 0 {
		return nil, fmt.Errorf("invalid file location: offset=%d, length=%d", loc.Offset, loc.Length)
	}

	if end := loc.Offset + int64(loc.Length); end >= loc.Offset && end <= int64(len(ds.prefix)) {
		return append([]byte(nil), ds.prefix[loc.Offset:end]...), nil
	}
	buffer := make([]byte, loc.Length)

	_, err := ds.file.ReadAt(buffer, loc.Offset)
	if err != nil {
		return nil, err
	}
	return buffer, nil
}

// Truncate resets the disk store file to zero length.
// Used before WAL recovery to rebuild metadata from scratch.
func (ds *DiskStore) Truncate() error {
	ds.mu.Lock()
	defer ds.mu.Unlock()

	if err := ds.file.Truncate(0); err != nil {
		return fmt.Errorf("truncate: %w", err)
	}
	ds.prefix = nil
	if _, err := ds.file.Seek(0, 0); err != nil {
		return fmt.Errorf("seek after truncate: %w", err)
	}
	ds.pos = 0
	return nil
}

// Close closes the underlying file descriptor.
func (ds *DiskStore) Close() error {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	ds.prefix = nil
	return ds.file.Close()
}
