package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/embcontract"
)

func personalMemoryCollection(name string) (string, bool) {
	if name == "_memories" {
		return "", true
	}
	return strings.CutPrefix(name, "_memories_")
}

// Reject a mismatched memory space before rebinding a transferred project.
// The child has a clean environment, so use contract defaults here as well.
func (e personalEmbedding) checkCollections(dir string) error {
	if e.endpoint == "" {
		return nil
	}
	base := filepath.Join(dir, "data", "personal", "collections")
	entries, err := os.ReadDir(base)
	if err != nil {
		return err
	}
	want := embcontract.Contract{Encoder: e.model, Dim: e.dim, Metric: "cosine"}
	for _, entry := range entries {
		if _, ok := personalMemoryCollection(entry.Name()); !ok || !entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(base, entry.Name(), "collection_meta.json"))
		if err != nil {
			return err
		}
		var meta store.CollectionMeta
		if err := json.Unmarshal(data, &meta); err != nil {
			return err
		}
		if meta.Name != entry.Name() || meta.EmbeddingModel != e.model || meta.EmbeddingDim != e.dim ||
			meta.DistanceMetric != want.Metric || meta.EmbeddingVersion != want.Fingerprint() ||
			meta.EmbeddingContract == nil || meta.EmbeddingContract.Fingerprint() != want.Fingerprint() {
			return fmt.Errorf("incompatible memory index %q (%s, %d dimensions): reopen with the original model or reindex before switching", entry.Name(), meta.EmbeddingModel, meta.EmbeddingDim)
		}
	}
	return nil
}

// A crash can leave a bound job before the first collection was published.
func checkPersonalPendingEncoder(db *sql.DB, model string, dim int) error {
	var mismatch bool
	err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM memory_index_jobs
  WHERE operation='upsert_vector' AND status IN ('pending','running','failed')
  AND ((embed_model<>'' AND embed_model<>?) OR (embed_dimension<>0 AND embed_dimension<>?)))`, model, dim).Scan(&mismatch)
	if err != nil {
		return err
	}
	if mismatch {
		return errors.New("pending memory index jobs require the original embedding model and dimension")
	}
	return nil
}

// The Personal database is SQLite. Join one bounded list of candidate IDs to
// authoritative rows in one snapshot, independent of the SQL variable limit.
func personalMemoryFilter(db *sql.DB) func(string, []store.VectroRecord) ([]store.VectroRecord, error) {
	return func(name string, hits []store.VectroRecord) ([]store.VectroRecord, error) {
		collection, ok := personalMemoryCollection(name)
		if !ok {
			return hits, nil
		}
		ids := make([]string, len(hits))
		for i, hit := range hits {
			ids[i] = hit.ID
		}
		data, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		rows, err := db.Query(`SELECT j.key,m.key,m.value,m.owner_id FROM json_each(?) j CROSS JOIN memories m
   WHERE m.id=j.value AND m.collection_name=? AND m.superseded_by='' AND m.valid_until IS NULL`, string(data), collection)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		keep := make([]bool, len(hits))
		for rows.Next() {
			var i int
			var key, value, owner string
			if err := rows.Scan(&i, &key, &value, &owner); err != nil {
				return nil, err
			}
			var meta struct {
				ID         string `json:"memory_id"`
				Key, Value string
				Owner      string `json:"owner_id"`
			}
			keep[i] = json.Unmarshal(hits[i].Data, &meta) == nil && meta.ID == hits[i].ID &&
				meta.Key == key && meta.Value == value && meta.Owner == owner
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		out := hits[:0]
		for i, hit := range hits {
			if keep[i] {
				out = append(out, hit)
			}
		}
		return out, nil
	}
}
