package store

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// Keep only the runtime graph. Nodes are decoded in offset order, then indexed
// by validated WAL offsets, which may have gaps from retired pending inserts.
type v3Read struct {
	v3SnapshotFile
	graph   *HNSWIndex
	count   int
	rawHash [sha256.Size]byte
}

func openSnapshotReader(path string) (*os.File, int64, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxV3SnapshotBytes {
		return nil, 0, snapshotMismatch("invalid snapshot file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, snapshotMismatch("read: %v", err)
	}
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) || current.Size() != info.Size() {
		f.Close()
		return nil, 0, snapshotMismatch("snapshot changed on open")
	}
	return f, info.Size(), nil
}

func readV3Graph(path string, dim int, cfg HNSWConfig) (*v3Read, error) {
	f, size, err := openSnapshotReader(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw := sha256.New()
	source := &io.LimitedReader{R: io.TeeReader(f, raw), N: size + 1}
	window := &io.LimitedReader{R: source, N: maxV3JSONValue}
	dec := json.NewDecoder(window)
	s := &v3Read{graph: NewHNSWIndex(nil, cfg)}
	if err := s.decode(dec, func() {
		// Bytes read ahead by Decoder already occupy part of the next window.
		window.N = maxV3JSONValue - (size + 1 - source.N - dec.InputOffset())
	}); err != nil {
		return nil, snapshotMismatch("decode: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF || source.N != 1 {
		return nil, snapshotMismatch("trailing data or changed size")
	}
	copy(s.rawHash[:], raw.Sum(nil))
	if s.Magic != "levara-hnsw" || s.Version != v3SnapshotVersion || s.Dimension != dim || s.Config != cfg {
		return nil, snapshotMismatch("envelope or config")
	}
	return s, nil
}

// A WAL ID can require 6 MiB after JSON escaping. Bound malformed values
// separately from the 1 GiB file limit, leaving room for per-node links.
const maxV3JSONValue = 8 << 20

func (s *v3Read) decode(dec *json.Decoder, resetWindow func()) error {
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return errors.New("expected object")
	}
	fields := map[string]any{
		"magic": &s.Magic, "version": &s.Version, "dimension": &s.Dimension,
		"config": &s.Config, "wal_prefix_bytes": &s.WALPrefixBytes,
		"wal_prefix_sha256": &s.WALPrefixSHA, "entry_node_id": &s.EntryNodeID,
		"entry_offset": &s.EntryOffset, "max_layer": &s.MaxLayer,
		"nodes": nil, "payload_sha256": &s.PayloadSHA,
	}
	for dec.More() {
		resetWindow()
		key, err := dec.Token()
		if err != nil {
			return err
		}
		name, _ := key.(string)
		dst, ok := fields[name]
		if !ok {
			return fmt.Errorf("unknown or repeated field %q", name)
		}
		delete(fields, name)
		if name != "nodes" {
			if err := dec.Decode(dst); err != nil {
				return err
			}
			continue
		}
		t, err := dec.Token()
		if err != nil {
			return err
		}
		if t == nil {
			continue
		}
		if t != json.Delim('[') {
			return errors.New("expected nodes array")
		}
		s.Nodes = []v3SnapshotNode{} // [] and null have different V3 digests.
		for dec.More() {
			resetWindow()
			var row v3SnapshotNode
			if err := dec.Decode(&row); err != nil {
				return err
			}
			h := s.graph
			if s.count > 0 && h.nodesByIdx[s.count-1].ArenaOffset >= row.Offset {
				return errors.New("unordered node offsets")
			}
			if row.Layer < 0 || len(row.Connections) != row.Layer+1 {
				return errors.New("invalid node layer")
			}
			node := &HNSWNode{ID: row.ID, Layer: row.Layer, ArenaOffset: row.Offset, Connections: row.Connections}
			h.nodesByIdx = append(h.nodesByIdx, node)
			if row.Deleted {
				h.MarkDeleted(row.Offset)
			}
			s.count++
		}
		if end, err := dec.Token(); err != nil || end != json.Delim(']') {
			return errors.New("unterminated nodes")
		}
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') || len(fields) != 0 {
		return errors.New("incomplete envelope")
	}
	return nil
}

// V3 hashes canonical JSON, independent of input whitespace or field order.
// Re-encode one row at a time, preserving empty layers exactly as decoded.
func (s *v3Read) checkPayload() error {
	header := s.v3SnapshotFile
	header.PayloadSHA = ""
	if s.count == 0 {
		data, err := json.Marshal(header)
		if err != nil || sha256String(data) != s.PayloadSHA {
			return snapshotMismatch("empty graph digest")
		}
		return nil
	}
	data, err := json.Marshal(header)
	const suffix = `],"payload_sha256":""}`
	head, ok := bytes.CutSuffix(data, []byte(suffix))
	if err != nil || !ok {
		return snapshotMismatch("invalid header")
	}
	sum := sha256.New()
	sum.Write(head)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	var row v3SnapshotNode
	for i, n := range s.graph.nodesByIdx {
		buf.Reset()
		if i != 0 {
			buf.WriteByte(',')
		}
		row = v3SnapshotNode{ID: n.ID, Layer: n.Layer, Offset: n.ArenaOffset, Connections: n.Connections, Deleted: s.graph.isDeleted(n.ArenaOffset)}
		if err := enc.Encode(&row); err != nil {
			return snapshotMismatch("node digest: %v", err)
		}
		sum.Write(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
	}
	sum.Write([]byte(suffix))
	if hex.EncodeToString(sum.Sum(nil)) != s.PayloadSHA {
		return snapshotMismatch("payload digest")
	}
	return nil
}

// Recovery may repair an incomplete tail. Reuse the validated graph only if
// both its original bytes and the covered WAL bytes are still identical.
func (s *v3Read) recheck(path string, wal *os.File, allowTail bool) (int64, error) {
	f, size, err := openSnapshotReader(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sum := sha256.New()
	n, err := io.Copy(sum, io.LimitReader(f, size+1))
	if err != nil || n != size || !bytes.Equal(sum.Sum(nil), s.rawHash[:]) {
		return 0, snapshotMismatch("snapshot changed during recovery")
	}
	info, err := wal.Stat()
	if err != nil {
		return 0, err
	}
	if !s.validPrefix(info.Size(), allowTail) {
		return 0, snapshotMismatch("recovered WAL length")
	}
	sum.Reset()
	n, err = io.Copy(sum, io.NewSectionReader(wal, 0, s.WALPrefixBytes))
	if err != nil {
		return 0, err
	}
	if n != s.WALPrefixBytes || hex.EncodeToString(sum.Sum(nil)) != s.WALPrefixSHA {
		return 0, snapshotMismatch("recovered WAL prefix")
	}
	return info.Size(), nil
}

func (s *v3Read) validPrefix(size int64, allowTail bool) bool {
	return s.WALPrefixBytes >= 0 && s.WALPrefixBytes <= size && (allowTail || s.WALPrefixBytes == size)
}

// WalkWALStrict accepts EOF between complete frames. A fixed snapshot
// section must also consume the declared byte count. The visitor must copy
// any vector or metadata it needs to keep beyond the callback.
func walkSnapshotSection(r io.Reader, dim int, size int64, visit func(byte, SnapshotRecord) error) error {
	section := &io.LimitedReader{R: r, N: size}
	if err := walkWALFrames(context.Background(), bufio.NewReaderSize(section, 64<<10), dim, size, visit, true); err != nil {
		return err
	}
	if section.N != 0 {
		return io.ErrUnexpectedEOF
	}
	return nil
}
