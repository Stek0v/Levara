package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/embcontract"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/rerank"
)

// SearchPipeline orchestrates the full search path:
// embed query → vector search (in-process) → return results.
// No HTTP round-trip — embed client calls embed-server directly,
// vector search calls CollectionManager in-process.
type SearchPipeline struct {
	embedClient  *embed.Client
	collections  *store.CollectionManager
	reranker     *rerank.Client // nil = no reranking
	resultFilter func(context.Context, []ScoredResult) ([]ScoredResult, error)
}

// WithResultFilter returns an operation-local pipeline. Filtering happens
// before parent expansion or multi-query fusion consumes source metadata.
func (p *SearchPipeline) WithResultFilter(filter func(context.Context, []ScoredResult) ([]ScoredResult, error)) *SearchPipeline {
	copy := *p
	copy.resultFilter = filter
	return &copy
}

// ErrResultFilterRejected distinguishes a failed access/metadata filter from provider health.
var ErrResultFilterRejected = errors.New("search result filter rejected")

type searchResultFilterKey struct{}

// WithSearchResultFilter scopes metadata filtering to one retrieval operation.
// Collection identifies child retrieval separately from returned parent results.
func WithSearchResultFilter(ctx context.Context, filter func(context.Context, string, []ScoredResult) ([]ScoredResult, error)) context.Context {
	return context.WithValue(ctx, searchResultFilterKey{}, filter)
}

func (p *SearchPipeline) filterResults(ctx context.Context, collection string, results []ScoredResult) ([]ScoredResult, error) {
	for i := range results {
		if results[i].Collection == "" {
			results[i].Collection = collection
		}
	}
	if p.resultFilter != nil {
		var err error
		results, err = p.resultFilter(ctx, results)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrResultFilterRejected, err)
		}
	}
	if filter, ok := ctx.Value(searchResultFilterKey{}).(func(context.Context, string, []ScoredResult) ([]ScoredResult, error)); ok {
		filtered, err := filter(ctx, collection, results)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrResultFilterRejected, err)
		}
		return filtered, nil
	}
	return results, nil
}

// NewSearchPipeline creates a pipeline backed by CollectionManager + embed client.
// reranker is optional (nil = disabled).
func NewSearchPipeline(embedClient *embed.Client, collections *store.CollectionManager, reranker *rerank.Client) *SearchPipeline {
	return &SearchPipeline{
		embedClient: embedClient.AsQuery(),
		collections: collections,
		reranker:    reranker,
	}
}

// SearchByText embeds the query text and searches the collection.
// This is the Go equivalent of Python:
//
//	query_vec = await embed_data([query_text])     # 5-15ms HTTP
//	results = await _post("/api/v1/search", ...)   # 2.6ms HTTP+JSON
//	filtered = [r for r in results if ...]          # 0.1ms
//
// In Go, vector search is in-process (~0.3ms), no filtering needed (native collections).
func (p *SearchPipeline) SearchByText(ctx context.Context, collection, queryText string, limit int) ([]ScoredResult, error) {
	// Step 1: Embed query (HTTP to embed-server, same as Python)
	client, err := p.embedClient.ForCollection(p.collections, collection)
	if err != nil {
		return nil, err
	}
	vec, err := client.EmbedSingle(ctx, queryText)
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	if err := p.validateQueryContract(collection, len(vec), client); err != nil {
		return nil, err
	}

	// Step 2: Vector search (IN-PROCESS — 0ms transport!)
	results, err := p.searchByVector(collection, vec, limit, client.ContractVersion())
	if err != nil {
		return results, err
	}
	return p.filterResults(ctx, collection, results)
}

func (p *SearchPipeline) validateQueryContract(collection string, dim int, selected ...*embed.Client) error {
	if p == nil || p.collections == nil || p.embedClient == nil {
		return nil
	}
	meta := p.collections.GetMeta(collection)
	if meta == nil || meta.EmbeddingModel == "" || meta.EmbeddingVersion == "" {
		return nil
	}
	contract := embcontract.FromEnv(p.embedClient.Model(), dim, meta.DistanceMetric)
	if len(selected) != 0 && selected[0].RoutingEnabled() {
		contract = selected[0].Contract()
	}
	if got, want := contract.Fingerprint(), meta.EmbeddingVersion; got != want {
		return fmt.Errorf("%w: query uses %s, collection %q expects %s", store.ErrEmbeddingContractMismatch, got, collection, want)
	}
	return nil
}

// SearchByVector searches with a pre-computed vector (no embedding step).
func (p *SearchPipeline) SearchByVector(collection string, vector []float32, limit int) ([]ScoredResult, error) {
	return p.searchByVector(collection, vector, limit, "")
}

func (p *SearchPipeline) searchByVector(collection string, vector []float32, limit int, version string) ([]ScoredResult, error) {
	results, err := p.collections.SearchWithVersion(collection, vector, limit, version)
	if err != nil {
		return nil, fmt.Errorf("vector search: %w", err)
	}

	scored := make([]ScoredResult, len(results))
	for i, r := range results {
		scored[i] = ScoredResult{
			Collection: collection,
			ID:         r.ID,
			Score:      r.Score,
			Metadata:   r.Data,
		}
	}
	return scored, nil
}

// extractText pulls the "text" field from metadata JSON.
// ExtractText pulls a usable text payload out of a result's metadata
// (looks for "text" first, then "name"). Returns "" when neither field
// is present or the JSON fails to parse. Exported so other search paths
// (e.g. hybridSearch) can mirror chunksSearch's rerank input shape
// without duplicating the parsing rules.
func ExtractText(metadata json.RawMessage) string { return extractText(metadata) }

func extractText(metadata json.RawMessage) string {
	if len(metadata) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(metadata, &m); err != nil {
		return ""
	}
	if text, ok := m["text"].(string); ok {
		return text
	}
	// Fallback: try "name" field (entity metadata)
	if name, ok := m["name"].(string); ok {
		return name
	}
	return ""
}

// BatchSearchByText embeds multiple queries and searches concurrently.
func (p *SearchPipeline) BatchSearchByText(ctx context.Context, collection string, queries []string, limit int) ([][]ScoredResult, error) {
	// Embed all queries in one batch
	client, err := p.embedClient.ForCollection(p.collections, collection)
	if err != nil {
		return nil, err
	}
	vecs, err := client.EmbedTexts(ctx, queries)
	if err != nil {
		return nil, fmt.Errorf("batch embed: %w", err)
	}

	// Search each query (in-process, fast)
	results := make([][]ScoredResult, len(queries))
	for i, vec := range vecs {
		if err := p.validateQueryContract(collection, len(vec), client); err != nil {
			return nil, fmt.Errorf("search query %d: %w", i, err)
		}
		res, err := p.searchByVector(collection, vec, limit, client.ContractVersion())
		if err != nil {
			return nil, fmt.Errorf("search query %d: %w", i, err)
		}
		res, err = p.filterResults(ctx, collection, res)
		if err != nil {
			return nil, fmt.Errorf("filter query %d: %w", i, err)
		}
		results[i] = res
	}

	return results, nil
}
