package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/stek0v/levara/internal/metrics"
	"github.com/stek0v/levara/pkg/rerank"
)

const PreciseCandidates = 20

// PreciseDepths bounds vector retrieval before filtering. The reranker still
// scores at most PreciseCandidates across the final authorized pool.
func PreciseDepths(hasMetadataFilter bool) [4]int {
	first := PreciseCandidates
	if hasMetadataFilter {
		first *= 3
	}
	return [4]int{first, 80, 160, 320}
}

// PrecisePool holds the highest native vector scores across authorized searches.
// Collection and ID together identify a hit across decomposed queries.
type PrecisePool []ScoredResult

func (p *PrecisePool) Add(rows []ScoredResult) {
	candidates := append(*p, rows...)
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Collection != b.Collection {
			return a.Collection < b.Collection
		}
		return a.ID < b.ID
	})
	seen := make(map[[2]string]bool, PreciseCandidates)
	best := candidates[:0]
	for _, row := range candidates {
		key := [2]string{row.Collection, row.ID}
		if seen[key] {
			continue
		}
		seen[key] = true
		best = append(best, row)
		if len(best) == PreciseCandidates {
			break
		}
	}
	*p = best
}

var ErrPreciseUnavailable = errors.New("precise search requires an available MiniLM reranker")

// Rank scores the authorized pool in one request. The caller holds its read
// fence through this operation. The outer search context bounds the request.
func (p PrecisePool) Rank(ctx context.Context, query string, limit int) ([]rerank.Result, error) {
	if len(p) == 0 || limit <= 0 {
		return nil, nil
	}
	docs := make([]string, len(p))
	for i, row := range p {
		docs[i] = preciseDocument(row)
	}
	// Independent pipeline callers may not supply the transport's deadline.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Minute)
		defer cancel()
	}
	results, err := rerank.NewPreciseClient().RerankAll(ctx, query, docs)
	if err != nil {
		metrics.RerankInvocations.WithLabelValues("error").Inc()
		return nil, fmt.Errorf("%w: %w", ErrPreciseUnavailable, err)
	}
	metrics.RerankInvocations.WithLabelValues("ok").Inc()
	return results[:min(limit, len(results))], nil
}

func preciseDocument(row ScoredResult) string {
	var meta struct {
		Path, Title, Text, Name string
		DocumentTitle           string   `json:"document_title"`
		HeadingPath             []string `json:"heading_path"`
	}
	_ = json.Unmarshal(row.Metadata, &meta)
	if meta.Title == "" {
		meta.Title = meta.DocumentTitle
	}
	if meta.Title == "" {
		meta.Title = strings.Join(meta.HeadingPath, " / ")
	}
	header := strings.TrimSpace(meta.Path)
	if title := strings.TrimSpace(meta.Title); title != "" {
		if header != "" {
			header += " | "
		}
		header += title
	}
	body := strings.TrimSpace(meta.Text)
	if body == "" {
		body = strings.TrimSpace(meta.Name)
	}
	if header == "" && body == "" {
		return row.ID
	}
	return strings.TrimSpace(header + "\n" + body)
}
