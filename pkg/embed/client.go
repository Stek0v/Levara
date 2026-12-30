package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync/atomic"
	"time"

	"github.com/stek0v/levara/internal/metrics"
	"github.com/stek0v/levara/pkg/embcontract"
	"golang.org/x/sync/errgroup"
)

// GemmaModel identifies the pinned text-only EmbeddingGemma 2 Q8_0 GGUF
// with its retrieval prompts. Both roles use the same llama.cpp model.
const GemmaModel = "embeddinggemma-2-q8_0"
const GemmaDimensions = 768

// E5Model is a distinct vector space from unprompted multilingual E5.
const E5Model = "multilingual-e5-base-q8_0-roles"

func rolePrompts(model string) bool { return model == GemmaModel || model == E5Model }

// ErrGuardRejected identifies a caller authority rejection before provider egress.
var ErrGuardRejected = errors.New("embedding authority guard rejected")

var errProviderFailure = errors.New("embedding provider failed")

// Client calls an OpenAI-compatible embedding API (embed-server, Ollama, etc.).
type Client struct {
	url         string
	model       string
	queryAlias  bool
	query       bool
	batchSize   int
	concurrency int
	httpClient  *http.Client
	cache       *Cache // optional embedding cache
	guard       func(context.Context) (func(), error)
	gate        *PriorityGate
	background  bool
	// breaker is shared across With*-copies so every lane (foreground,
	// background, gated) trips and probes the same endpoint state.
	breaker  *Breaker
	routes   *collectionRoutes
	contract embcontract.Contract
}

// WithGuard returns a per-operation copy; shared client configuration stays
// unchanged. The caller holds authorization until each HTTP batch drains.
func (c *Client) WithGuard(guard func(context.Context) (func(), error)) *Client {
	copy := *c
	copy.guard = guard
	return &copy
}

// NewClient creates an embedding client with connection pooling.
// concurrency controls how many batch HTTP requests run simultaneously.
// Pass 1 for sequential (default/test-safe), 3+ for production throughput.
func NewClient(url, model string, batchSize, concurrency int) *Client {
	if batchSize < 1 {
		batchSize = 16
	}
	if concurrency < 1 {
		concurrency = 1
	}
	return &Client{
		url:         url,
		model:       model,
		batchSize:   batchSize,
		concurrency: concurrency,
		breaker:     NewBreaker(3, 30*time.Second),
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 32,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

// WithoutRedirects keeps local embedding payloads on the configured endpoint.
func (c *Client) WithoutRedirects() *Client {
	cp, client := *c, *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cp.httpClient = &client
	return &cp
}

// WithIsolatedTransport gives a long-lived lane its own connection pool.
// Clone once at startup. Admission, provider health and redirect policy stay shared.
func (c *Client) WithIsolatedTransport() *Client {
	cp, client := *c, *c.httpClient
	client.Transport = client.Transport.(*http.Transport).Clone()
	cp.httpClient = &client
	return &cp
}

// WithCache attaches an embedding cache to the client.
func (c *Client) WithCache(cache *Cache) *Client {
	c.cache = cache
	return c
}

func (c *Client) Model() string {
	if c == nil {
		return ""
	}
	return c.model
}

// WithModel selects a collection's encoder while preserving shared transport and QoS.
func (c *Client) WithModel(model string) *Client {
	if c == nil {
		return nil
	}
	copy := *c
	copy.model = model
	return &copy
}

// WithQueryAlias enables the provider's fixed <model>:query alias on a copy.
// The alias must select the query prompt of the same encoder, not another model.
// Document requests and the canonical embedding contract remain unchanged.
func (c *Client) WithQueryAlias() *Client {
	cp := *c
	cp.queryAlias = true
	return &cp
}

// AsQuery returns a query-role copy, preserving shared transport, guard and QoS.
// Without WithQueryAlias, the wire model remains unchanged for compatibility.
func (c *Client) AsQuery() *Client {
	if c == nil {
		return nil
	}
	cp := *c
	cp.query = true
	return &cp
}

func (c *Client) wireModel() string {
	if c.query && c.queryAlias && !rolePrompts(c.model) {
		return c.model + ":query"
	}
	return c.model
}

func (c *Client) cacheKey(text string) string {
	role := "document"
	if c.query {
		role = "query"
	}
	// JSON framing keeps arbitrary text/model separators unambiguous. The
	// versioned namespace also leaves legacy text-only cache entries unused.
	key, _ := json.Marshal([6]string{"embed-v2", c.url, c.model, c.wireModel(), role, text})
	return string(key)
}

// WithConcurrency returns a copy with a different batch-concurrency limit
// (background lanes use this to stay under the admission gate's budget).
func (c *Client) WithConcurrency(n int) *Client {
	if n < 1 {
		n = 1
	}
	cp := *c
	cp.concurrency = n
	return &cp
}

func (c *Client) WithBatchSize(n int) *Client {
	cp := *c
	if n > 0 {
		cp.batchSize = n
	}
	return &cp
}

// WithTimeout overrides the per-request HTTP timeout (default 30s). Bulk
// re-embedding of large document chunks on modest hardware can take far longer
// than embedding short memory texts, so that path opts into a larger timeout.
// A non-positive d leaves the existing timeout unchanged.
func (c *Client) WithTimeout(d time.Duration) *Client {
	if d <= 0 {
		return c
	}
	// A batch or lane copy can be configured while the original client serves
	// requests. Replace this receiver's HTTP settings, sharing its connection pool.
	httpClient := *c.httpClient
	httpClient.Timeout = d
	c.httpClient = &httpClient
	return c
}

// embeddingRequest is the OpenAI-compatible request format.
type embeddingRequest struct {
	Input []string `json:"input"`
	Model string   `json:"model"`
}

// embeddingResponse supports both OpenAI and Ollama response formats.
type embeddingResponse struct {
	Model string `json:"model"`
	// OpenAI format
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	// Ollama /api/embed format
	Embeddings [][]float32 `json:"embeddings"`
}

// EmbedTexts embeds multiple texts, batching by batchSize.
// Returns one vector per input text, in the same order.
// Batches are dispatched concurrently up to c.concurrency in-flight at once.
// If cache is attached, cached vectors are returned without HTTP call.
func (c *Client) EmbedTexts(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if c.breaker != nil {
		if err := c.breaker.check(); err != nil {
			return nil, err
		}
	}
	release, err := c.acquireGate(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	// Reserve a probe only after admission; the initial check did not reserve it.
	probe := false
	var generation uint64
	if c.breaker != nil {
		generation, probe, err = c.breaker.acquire()
		if err != nil {
			return nil, err
		}
		defer func() {
			if probe {
				c.breaker.abort(generation)
			}
		}()
	}

	// The uncached single batch (including Personal recall and indexing)
	// needs neither a child goroutine nor scatter/gather buffers.
	if c.cache == nil && len(texts) <= c.batchSize {
		vecs, err := c.embedBatch(ctx, texts)
		if c.breaker != nil && (err == nil || errors.Is(err, errProviderFailure)) {
			c.breaker.complete(generation, err != nil)
			probe = false
		}
		if err != nil {
			return nil, fmt.Errorf("batch [0:%d]: %w", len(texts), err)
		}
		return vecs, nil
	}

	allVecs := make([][]float32, len(texts))

	// Check cache for existing vectors
	var missTexts []string
	var missIndices []int
	if c.cache != nil {
		for i, t := range texts {
			if vec, ok := c.cache.Get(c.cacheKey(t)); ok {
				allVecs[i] = vec
			} else {
				missTexts = append(missTexts, t)
				missIndices = append(missIndices, i)
			}
		}
		if len(missTexts) == 0 {
			return allVecs, nil // all cached
		}
	} else {
		missTexts = texts
		missIndices = make([]int, len(texts))
		for i := range texts {
			missIndices[i] = i
		}
	}

	// Embed only misses
	missVecs := make([][]float32, len(missTexts))
	var providerFailed atomic.Bool
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(c.concurrency)

	for start := 0; start < len(missTexts); start += c.batchSize {
		start := start
		end := start + c.batchSize
		if end > len(missTexts) {
			end = len(missTexts)
		}

		g.Go(func() error {
			vecs, err := c.embedBatch(gctx, missTexts[start:end])
			if err != nil {
				if errors.Is(err, errProviderFailure) {
					providerFailed.Store(true)
				}
				return fmt.Errorf("batch [%d:%d]: %w", start, end, err)
			}
			for i, v := range vecs {
				missVecs[start+i] = v
			}
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		if c.breaker != nil && providerFailed.Load() {
			c.breaker.complete(generation, true)
			probe = false
		}
		return nil, err
	}
	if c.breaker != nil {
		c.breaker.complete(generation, false)
		probe = false
	}

	// Place miss results back and cache them
	for i, idx := range missIndices {
		allVecs[idx] = missVecs[i]
	}
	if c.cache != nil {
		for i, t := range missTexts {
			if missVecs[i] != nil {
				c.cache.Put(c.cacheKey(t), missVecs[i])
			}
		}
	}

	return allVecs, nil
}

// EmbedSingle embeds a single text string.
func (c *Client) EmbedSingle(ctx context.Context, text string) ([]float32, error) {
	vecs, err := c.EmbedTexts(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, fmt.Errorf("empty embedding response")
	}
	return vecs[0], nil
}

// embedBatch sends one batch to the embedding API.
func (c *Client) embedBatch(ctx context.Context, texts []string) (vecs [][]float32, err error) {
	defer metrics.ObserveExternalCall("embed", "embed", time.Now(), &err)
	providerAttempt := false
	defer func() {
		if err != nil && providerAttempt && (ctx.Err() == nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded))) {
			err = fmt.Errorf("%w: %w", errProviderFailure, err)
		}
	}()
	if c.guard != nil {
		release, err := c.guard(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrGuardRejected, err)
		}
		defer release()
	}
	input := texts
	if rolePrompts(c.model) {
		prefix := "title: none | text: "
		if c.query {
			prefix = "task: search result | query: "
		}
		if c.model == E5Model {
			prefix = "passage: "
			if c.query {
				prefix = "query: "
			}
		}
		input = make([]string, len(texts))
		for i, text := range texts {
			input[i] = prefix + text
		}
	}
	reqBody, err := json.Marshal(embeddingRequest{
		Input: input,
		Model: c.wireModel(),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", c.url, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	providerAttempt = true
	embedStart := time.Now()
	resp, err := c.httpClient.Do(req)
	embedDur := time.Since(embedStart).Seconds()
	metrics.EmbedDuration.Observe(embedDur)
	if err != nil {
		metrics.EmbedRequests.WithLabelValues(c.model, "error").Inc()
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		metrics.EmbedRequests.WithLabelValues(c.model, "error").Inc()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("embed API status %d: %s", resp.StatusCode, string(body))
	}
	var result embeddingResponse
	// A decoder grows its scratch buffer repeatedly even for one vector.
	// Only trust Content-Length for modest allocations. Larger batches
	// and chunked responses keep the existing streaming path.
	if n := resp.ContentLength; n > 0 && n <= 64<<10 {
		body := make([]byte, n)
		if _, err = io.ReadFull(resp.Body, body); err == nil {
			err = json.Unmarshal(body, &result)
		}
	} else {
		err = json.NewDecoder(resp.Body).Decode(&result)
	}
	if err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	if c.RoutingEnabled() && result.Model != c.model {
		return nil, fmt.Errorf("%w: expected %q, provider returned %q", ErrCollectionRoute, c.model, result.Model)
	}
	if rolePrompts(c.model) && result.Model != c.model {
		return nil, fmt.Errorf("expected embedding model %q, provider returned %q", c.model, result.Model)
	}

	// Ollama /api/embed returns {"embeddings": [[...]]} instead of OpenAI's {"data": [...]}
	if len(result.Data) == 0 && len(result.Embeddings) > 0 {
		vecs = result.Embeddings
	} else {
		sort.Slice(result.Data, func(i, j int) bool { return result.Data[i].Index < result.Data[j].Index })
		vecs = make([][]float32, len(result.Data))
		for i, d := range result.Data {
			if d.Index != i {
				return nil, fmt.Errorf("embedding response has invalid index %d at %d", d.Index, i)
			}
			vecs[i] = d.Embedding
		}
	}
	if len(vecs) != len(texts) {
		return nil, fmt.Errorf("embedding count %d does not match input %d", len(vecs), len(texts))
	}
	for i, v := range vecs {
		if c.RoutingEnabled() && len(v) != c.contract.Dim {
			return nil, fmt.Errorf("%w: %q returned dimension %d, want %d", ErrCollectionRoute, c.model, len(v), c.contract.Dim)
		}
		if len(v) == 0 || len(v) != len(vecs[0]) || (rolePrompts(c.model) && len(v) != GemmaDimensions) {
			return nil, fmt.Errorf("embedding %d has invalid dimension", i)
		}
	}
	metrics.EmbedRequests.WithLabelValues(c.model, "ok").Inc()
	return vecs, nil
}
