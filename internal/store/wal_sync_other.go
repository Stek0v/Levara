//go:build !darwin

package store

func (wal *WAL) syncFile() error { return wal.file.Sync() }
