package bm25

import (
	"encoding/json"
	"strings"

	"github.com/stek0v/levara/internal/archivechunk"
)

// NativeRecords verifies the exact metadata copied from a current native record.
type NativeRecords interface {
	RecordMetadataMatches(collection, id, metadata string) bool
}

// SearchCurrent is the server-side lexical search. Archive projections require
// a matching live record; independently indexed lexical documents remain valid.
func (idx *Index) SearchCurrent(collection, query string, topK int, russian bool, native NativeRecords) []Result {
	if topK <= 0 {
		topK = 10
	}
	hits := idx.search(query, topK, russian)
	filter := func(candidates []Result) []Result {
		out := candidates[:0]
		for _, r := range candidates {
			if idx.current(collection, r, native) {
				out = append(out, r)
				if len(out) == topK {
					break
				}
			}
		}
		return out
	}
	count := len(hits)
	hits = filter(hits)
	if count < topK || len(hits) == topK || count == idx.Len() {
		return hits
	}
	// A stale high-scoring hit must not crowd a valid document out of top K.
	// Score the remainder only on the exceptional path. Release the BM25 read
	// lock before each storage lookup.
	return filter(idx.search(query, idx.Len(), russian))
}

func (idx *Index) current(collection string, r Result, native NativeRecords) bool {
	marker := strings.Contains(r.Metadata, `"archive_chunk"`)
	if !marker && !strings.Contains(r.Metadata, `\u`) {
		return true
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(r.Metadata), &fields) != nil {
		// An invalid object with an escaped key cannot prove it lacks the
		// archive marker. Do not return an unverifiable hit from a server.
		return false
	}
	raw, marked := fields["archive_chunk"]
	if !marked {
		return true
	}
	if native == nil {
		return false
	}
	var l struct {
		Parent string `json:"parent_id"`
		Field  string `json:"field"`
		Part   *int   `json:"part"`
		Parts  int    `json:"parts"`
		Start  *int   `json:"start_byte"`
		End    int    `json:"end_byte"`
	}
	if json.Unmarshal(raw, &l) != nil || l.Parent == "" || strings.HasPrefix(l.Parent, archivechunk.Prefix) || l.Part == nil || l.Start == nil ||
		*l.Part < 0 || *l.Part >= l.Parts || *l.Start < 0 || (*l.Part == 0) != (*l.Start == 0) || l.End <= *l.Start || r.ID != archivechunk.ID(l.Parent, *l.Part) {
		return false
	}
	switch l.Field {
	case "text", "description", "name", "content":
	default:
		return false
	}
	var text string
	if json.Unmarshal(fields[l.Field], &text) != nil || len(text) != l.End-*l.Start {
		return false
	}
	idx.mu.RLock()
	doc := idx.docs[r.ID]
	same := doc != nil && doc.Metadata == r.Metadata && doc.Text == text
	idx.mu.RUnlock()
	return same && native.RecordMetadataMatches(collection, r.ID, r.Metadata)
}
