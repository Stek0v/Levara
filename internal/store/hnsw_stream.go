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

const maxV3SnapshotBytes = 1 << 30

func snapshotWALDigest(r io.Reader, size int64, dim int) (string, error) {
	// Strict walking rejects extra frames, but accepts EOF between frames.
	// Read one byte past the declared boundary and also reject short prefixes.
	limited := &io.LimitedReader{R: r, N: size + 1}
	sum := sha256.New()
	reader := bufio.NewReaderSize(io.TeeReader(limited, sum), 64<<10)
	if err := walkWALStrict(context.Background(), reader, dim, size, nil); err != nil {
		return "", fmt.Errorf("snapshot WAL prefix boundary: %w", err)
	}
	if limited.N != 1 {
		return "", errors.New("WAL changed during snapshot")
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// Both production callers own the store exclusively (before exposing it or
// after idle close). Keep the same lock order for direct snapshot callers.
func streamV3Graph(tmp *os.File, db *Levara, size int64, digest string) (int64, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	db.pendingMu.RLock()
	defer db.pendingMu.RUnlock()
	if len(db.pendingVecs) != 0 {
		return 0, errors.New("snapshot requires a fully indexed store")
	}
	h := db.hnsw
	h.insertMu.Lock()
	defer h.insertMu.Unlock()
	h.RLock()
	defer h.RUnlock()
	file := v3SnapshotFile{
		Magic: "levara-hnsw", Version: v3SnapshotVersion, Dimension: db.dim,
		Config: db.hnswCfg, WALPrefixBytes: size, WALPrefixSHA: digest,
		EntryNodeID: h.EntryNodeID, MaxLayer: h.MaxLayer,
	}
	if entry := h.Nodes[h.EntryNodeID]; entry != nil {
		file.EntryOffset = entry.ArenaOffset
	}
	// V3 hashes canonical JSON with an empty digest field and no final LF.
	header, err := json.Marshal(file)
	if err != nil {
		return 0, err
	}
	const suffix = `,"payload_sha256":""}`
	header, ok := bytes.CutSuffix(header, []byte("null"+suffix))
	if !ok {
		return 0, errors.New("unexpected V3 snapshot envelope")
	}
	sum := sha256.New()
	out := bufio.NewWriterSize(io.MultiWriter(tmp, sum), 64<<10)
	if _, err := out.Write(header); err != nil {
		return 0, err
	}
	written := int64(len(header))
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	var row v3SnapshotNode
	first := true
	for offset, node := range h.nodesByIdx {
		if node == nil {
			continue
		}
		buf.Reset()
		if first {
			buf.WriteByte('[')
			first = false
		} else {
			buf.WriteByte(',')
		}
		node.RLock()
		row.ID, row.Layer, row.Offset = node.ID, node.Layer, uint32(offset)
		row.Deleted = h.isDeleted(row.Offset)
		row.Connections = row.Connections[:0]
		for _, layer := range node.Connections {
			if len(layer) == 0 {
				layer = nil // Preserve the original encoder's null for empty layers.
			}
			row.Connections = append(row.Connections, layer)
		}
		err := encoder.Encode(&row)
		node.RUnlock()
		if err != nil {
			return 0, err
		}
		data := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
		written += int64(len(data))
		if written > maxV3SnapshotBytes {
			return 0, errors.New("V3 snapshot exceeds reader limit")
		}
		if _, err := out.Write(data); err != nil {
			return 0, err
		}
	}
	end := "]"
	if first {
		end = "null"
	}
	if _, err := out.WriteString(end); err != nil {
		return 0, err
	}
	if err := out.Flush(); err != nil {
		return 0, err
	}
	sum.Write([]byte(suffix))
	n, err := fmt.Fprintf(tmp, ",\"payload_sha256\":\"%x\"}\n", sum.Sum(nil))
	written += int64(len(end) + n)
	if err == nil && written > maxV3SnapshotBytes {
		err = errors.New("V3 snapshot exceeds reader limit")
	}
	return written, err
}
