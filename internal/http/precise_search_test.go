package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stek0v/levara/pkg/embed"
)

func TestPreciseSearchTop20RESTAndMCP(t *testing.T) {
	env := newSearchTestEnv(t)
	env.cfg.DB = nil
	env.cfg.RerankBudgetMs = 1
	env.cfg.RerankScoreGapThreshold = 0.00001
	env.start()

	const query = "как устроен поиск и где обновляется индекс"
	const prefix = "docs/search.md | Поиск\n"
	for i := range 26 {
		coll := "odd"
		if i%2 == 0 {
			coll = "even"
		}
		id := fmt.Sprintf("doc%02d", i)
		env.insertVector(coll, id, []float32{1, float32(i) / 25, 0, 0}, map[string]any{
			"text": id, "path": "docs/search.md", "title": "Поиск", "tags": []string{"wanted"},
		})
	}
	env.insertVector("even", "wrongtag", []float32{1, 0, 0, 0}, map[string]any{"text": "wrongtag", "tags": []string{"other"}})
	var calls atomic.Int32
	var invalid atomic.Bool
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var in struct {
			Query, Model string
			Documents    []string
			TopN         int `json:"top_n"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		if in.Query != query || in.TopN != 20 || len(in.Documents) != 20 || in.Model != "cross-encoder/mmarco-mMiniLMv2-L12-H384-v1" {
			t.Errorf("unexpected batch %+v", in)
		}
		var results []map[string]any
		for i, doc := range in.Documents {
			if want := fmt.Sprintf("%sdoc%02d", prefix, i); doc != want {
				t.Errorf("document %d = %q, want %q", i, doc, want)
			}
			results = append(results, map[string]any{"index": i, "relevance_score": float64(i) - 20})
		}
		if invalid.Load() {
			results = results[:1]
		}
		time.Sleep(8 * time.Millisecond) // Greater than the legacy 1 ms budget.
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer sidecar.Close()
	t.Setenv("PRECISE_RERANK_ENDPOINT", sidecar.URL)

	h := &mcpHandler{cfg: env.cfg}
	for _, transport := range []string{"REST", "MCP"} {
		t.Run(transport, func(t *testing.T) {
			run := func(typ string, k int) ([]any, bool) {
				t.Helper()
				if transport == "REST" {
					status, response := postSearchAny(t, env, map[string]any{
						"query_text": query, "query_type": typ, "top_k": k, "tags": []string{"wanted"}, "include_debug": true,
					})
					body := response.(map[string]any)
					if status != 200 {
						if status != 503 || !strings.Contains(fmt.Sprint(body["error"]), "MiniLM") {
							t.Fatalf("unexpected failure %d: %v", status, response)
						}
						return nil, false
					}
					if body["search_type"] != typ {
						t.Fatalf("wrong effective strategy: %v", body)
					}
					return body["items"].([]any), true
				}
				result := h.toolSearch(context.Background(), map[string]any{
					"search_query": query, "search_type": typ, "top_k": k, "tags": []any{"wanted"},
				})
				if result.IsError {
					if !strings.Contains(result.Content[0].Text, "MiniLM") {
						t.Fatalf("unexpected failure: %v", result)
					}
					return nil, false
				}
				var body struct {
					SearchType string `json:"search_type"`
					Results    []any
					Reranked   bool
				}
				if err := json.Unmarshal([]byte(result.Content[0].Text), &body); err != nil || body.SearchType != typ || body.Reranked != (typ == "PRECISE") {
					t.Fatalf("invalid result %v: %v", result, err)
				}
				return body.Results, true
			}
			before := calls.Load()
			if rows, ok := run("CHUNKS", 5); !ok || len(rows) != 5 || calls.Load() != before {
				t.Fatalf("ordinary search reached precise reranker or failed: %v", rows)
			}
			for _, k := range []int{5, 50} {
				rows, ok := run("PRECISE", k)
				if !ok || len(rows) != min(k, 20) {
					t.Fatalf("top %d: %v", k, rows)
				}
				first := rows[0].(map[string]any)
				if first["id"] != "doc19" || first["rerank_score"] != float64(-1) || first["score"].(float64) <= 0 || first["reranked"] != true {
					t.Fatalf("unexpected first hit: %v", first)
				}
			}
			invalid.Store(true)
			defer invalid.Store(false)
			if _, ok := run("PRECISE", 5); ok {
				t.Fatal("incomplete MiniLM scores accepted")
			}
			if got := calls.Load() - before; got != 3 {
				t.Fatalf("expected one batch per precise request, got %d", got)
			}
		})
	}
}

// A compound query can produce different pools for each term. The tested
// one-collection mode must score exactly the candidates CHUNKS returns at k=20.
func TestPreciseSingleCollectionPreservesNativeCandidates(t *testing.T) {
	env := newSearchTestEnv(t)
	env.cfg.DB = nil
	const firstTerm = "как устроен поиск"
	const query = firstTerm + " и где обновляется индекс"
	encoder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Input []string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || len(in.Input) != 1 {
			t.Errorf("embedding request %+v: %v", in, err)
			return
		}
		vec := []float32{0, 1, 0, 0}
		if strings.Contains(in.Input[0], firstTerm) && !strings.Contains(in.Input[0], "индекс") {
			vec = []float32{1, 0, 0, 0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": vec}}})
	}))
	defer encoder.Close()
	env.cfg.EmbedEndpoint = encoder.URL
	env.cfg.EmbedClient = embed.NewClient(encoder.URL, "test-model", 16, 1)
	env.start()
	for i := range 40 {
		id := fmt.Sprintf("entry-%02d", i)
		env.insertVector("docs", id, []float32{float32(i + 1), float32(41 - i), 0, 0}, map[string]any{"text": id})
	}
	args := map[string]any{"query_text": query, "query_type": "CHUNKS", "top_k": 20, "collection": "docs", "rerank": false}
	status, native := postSearchAny(t, env, args)
	if status != 200 || len(native.([]any)) != 20 {
		t.Fatalf("native response %d: %v", status, native)
	}
	var calls atomic.Int32
	minilm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var in struct {
			Query     string
			Documents []string
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Query != query || len(in.Documents) != 20 {
			t.Errorf("precise request %+v: %v", in, err)
			return
		}
		var scores []map[string]any
		for i, hit := range native.([]any) {
			if want := hit.(map[string]any)["id"]; in.Documents[i] != want {
				t.Errorf("candidate %d = %s, native = %s", i, in.Documents[i], want)
			}
			scores = append(scores, map[string]any{"index": i, "relevance_score": float64(i)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": scores})
	}))
	defer minilm.Close()
	t.Setenv("PRECISE_RERANK_ENDPOINT", minilm.URL)
	args["query_type"], args["top_k"] = "PRECISE", 5
	status, ranked := postSearchAny(t, env, args)
	if status != 200 || len(ranked.([]any)) != 5 || calls.Load() != 1 {
		t.Fatalf("precise response %d: %v; calls %d", status, ranked, calls.Load())
	}
}

func TestPreciseRESTRefillsAfterDocumentAccessFilter(t *testing.T) {
	env := newSearchTestEnv(t)
	env.startWithUser("reader")
	env.insertUser("reader", "reader@example.com", false)
	env.insertUser("other", "other@example.com", false)
	env.insertDataset("visible", "reader")
	env.insertDataset("private", "other")
	for i := range 50 {
		dataset := "visible"
		if i < 30 {
			dataset = "private"
		}
		id := fmt.Sprintf("%s-%02d", dataset, i)
		env.insertVector("docs", id, []float32{1, float32(i) / 50, 0, 0}, map[string]any{
			"text": id, "dataset_id": dataset,
		})
	}
	args := map[string]any{"collection": "docs", "query_text": "зависимости", "query_type": "CHUNKS", "top_k": 20}
	if status, rows := postSearchAny(t, env, args); status != 200 || len(rows.([]any)) != 0 {
		t.Fatalf("ordinary top twenty must be empty after access checks: %d %v", status, rows)
	}
	var calls atomic.Int32
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var in struct{ Documents []string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || len(in.Documents) != 20 {
			t.Errorf("rerank batch length %d, error %v", len(in.Documents), err)
		}
		var scores []map[string]any
		for i, doc := range in.Documents {
			if !strings.HasPrefix(doc, "visible-") {
				t.Errorf("unexpected document in rerank batch: %q", doc)
			}
			scores = append(scores, map[string]any{"index": i, "relevance_score": float64(i)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": scores})
	}))
	defer sidecar.Close()
	t.Setenv("PRECISE_RERANK_ENDPOINT", sidecar.URL)
	args["query_type"], args["top_k"] = "PRECISE", 5
	status, response := postSearchAny(t, env, args)
	if status != 200 || len(response.([]any)) != 5 || calls.Load() != 1 {
		t.Fatalf("precise response %d: %v; rerank calls %d", status, response, calls.Load())
	}
	for _, hit := range response.([]any) {
		row := hit.(map[string]any)
		if !strings.HasPrefix(row["id"].(string), "visible-") || row["reranked"] != true {
			t.Fatalf("unexpected result %+v", row)
		}
	}
}
