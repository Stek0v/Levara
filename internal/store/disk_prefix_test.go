package store

import (
	"bytes"
	"path/filepath"
	"testing"
)

func TestDiskReplayPrefixAppend(t *testing.T) {
	ds, err := NewDiskStore(filepath.Join(t.TempDir(), "meta.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer ds.Close()
	ds.prefix = []byte{}
	data := []byte("row")
	loc, err := ds.Write(data)
	if err != nil {
		t.Fatal(err)
	}
	data[0] = 'x'
	if string(ds.prefix) != "row" {
		t.Fatal("prefix should own the new bytes")
	}
	if _, err := ds.Write(make([]byte, (32<<10)-3)); err != nil {
		t.Fatal(err)
	}
	tail, err := ds.Write(data)
	if err != nil || len(ds.prefix) != 32<<10 {
		t.Fatalf("prefix length %d, write error %v", len(ds.prefix), err)
	}
	if b, err := ds.Read(tail); err != nil || !bytes.Equal(b, data) {
		t.Fatalf("read beyond prefix: %q, %v", b, err)
	}
	if err := ds.Truncate(); err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Write(data); err != nil || ds.prefix != nil {
		t.Fatalf("unexpected cache after truncate: %v", err)
	}
	if b, err := ds.Read(loc); err != nil || !bytes.Equal(b, data) {
		t.Fatalf("stale metadata after truncate: %q, %v", b, err)
	}
}
