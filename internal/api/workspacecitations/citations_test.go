package workspacecitations

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/stek0v/levara/pkg/workspace"
)

func TestSearchCitationUsesPublishedSpanForMatchingSourceOnly(t *testing.T) {
	record := workspace.ChunkRecord{
		ProjectID: "p", Branch: "main", Generation: "g", Collection: "kb", Path: "a.md",
		ChunkID: "c", VectorID: "v", FileDigest: "sha256:d",
		SourceSpan: &workspace.SourceSpan{ByteEnd: 20, LineStart: 1, LineEnd: 2},
	}
	manifest := workspace.NewManifest("p", "main")
	manifest.Chunks["v"] = record
	target := SearchTarget{Manifest: manifest, Branch: "main", Generation: "g", Collection: "kb"}
	hit := map[string]any{
		"project_id": "p", "branch": "main", "generation": "g", "collection": "kb",
		"path": "a.md", "chunk_id": "c", "id": "v", "file_digest": "sha256:d",
		"source_span": map[string]int{"byte_start": 1000},
	}
	got := CitationFromSearchResult(hit, target, SearchFreshness{})
	if got.SourceSpan == nil || *got.SourceSpan != *record.SourceSpan {
		t.Fatalf("citation did not take coordinates from the published chunk: %+v", got)
	}
	for _, field := range []string{"project_id", "branch", "generation", "collection", "path", "chunk_id", "id", "file_digest"} {
		different := maps.Clone(hit)
		different[field] = "different"
		different["vector_id"] = "v"
		if got := CitationFromSearchResult(different, target, SearchFreshness{}); got.SourceSpan != nil {
			t.Errorf("mismatch in %s still exposed span %+v", field, got.SourceSpan)
		}
	}
	record.SourceSpan = nil
	manifest.Chunks["v"] = record
	old := CitationFromSearchResult(hit, target, SearchFreshness{})
	encoded, err := json.Marshal(old)
	if err != nil || strings.Contains(string(encoded), "source_span") {
		t.Fatalf("legacy citation invented coordinates: %s (%v)", encoded, err)
	}
}
