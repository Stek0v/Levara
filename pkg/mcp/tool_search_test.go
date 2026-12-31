package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stek0v/levara/pipeline"
	"github.com/stek0v/levara/pkg/llm"
	"github.com/stek0v/levara/pkg/rerank"
	"github.com/stek0v/levara/pkg/router"
)

// scoredRes builds a pipeline.ScoredResult with a {"text":"..."} metadata
// blob so tests can eyeball IDs in the JSON response.
func scoredRes(id string, score float32) pipeline.ScoredResult {
	return pipeline.ScoredResult{
		ID:       id,
		Score:    score,
		Metadata: json.RawMessage(`{"text":"` + id + `"}`),
	}
}

// decodeSearchResp unmarshals the JSON text the tool returns. Used
// instead of string-matching so test failures point at the offending
// field rather than a hash of text.
func decodeSearchResp(t *testing.T, res ToolResult) map[string]any {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatalf("no content in ToolResult")
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("response is not JSON: %s", res.Content[0].Text)
	}
	return out
}

func TestToolSearch_MissingQuery(t *testing.T) {
	deps := &fakeDeps{}
	res := ToolSearch(context.Background(), deps, map[string]any{})
	if !res.IsError {
		t.Fatal("want IsError when search_query missing")
	}
	if !strings.Contains(res.Content[0].Text, "'search_query' required") {
		t.Errorf("unexpected error text: %q", res.Content[0].Text)
	}
}

func TestToolSearchInteractionStoresFingerprintNotRawQuery(t *testing.T) {
	deps := setupSaveRecallMemoryDB(t)
	deps.collections = []string{"default"}
	deps.hasColls = true
	deps.searchPipelineFn = func(bool) SearchPipeline {
		return &fakeSearchPipeline{byText: func(context.Context, string, string, int) ([]pipeline.ScoredResult, error) {
			return []pipeline.ScoredResult{scoredRes("a", .9)}, nil
		}}
	}
	query := "secret customer question"
	res := ToolSearch(context.Background(), deps, map[string]any{"search_query": query, "session_id": "s1"})
	body := decodeSearchResp(t, res)
	if body["interaction_id"] == "" {
		t.Fatal("missing interaction_id")
	}
	var fingerprint string
	if err := deps.db.QueryRow(`SELECT query_fingerprint FROM search_interactions_v2`).Scan(&fingerprint); err != nil {
		t.Fatal(err)
	}
	if fingerprint == query || strings.Contains(fingerprint, "secret") {
		t.Fatalf("raw query persisted: %q", fingerprint)
	}
}

func TestToolSearch_EmbedNotConfigured(t *testing.T) {
	// searchPipelineFn not set → NewSearchPipeline returns nil →
	// tool returns the "not configured" text, not an IsError.
	deps := &fakeDeps{}
	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "what is love",
	})
	if res.IsError {
		t.Errorf("unexpected IsError; text=%q", res.Content[0].Text)
	}
	if res.Content[0].Text != "No results (embedding service not configured)" {
		t.Errorf("wrong missing-embed text: %q", res.Content[0].Text)
	}
}

func TestToolSearch_DefaultBranchReturnsResults(t *testing.T) {
	// No flags → SearchByText path, single collection, 3 results.
	var gotColl, gotQuery string
	var gotK int32
	fakePipe := &fakeSearchPipeline{
		byText: func(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
			gotColl = coll
			gotQuery = query
			atomic.StoreInt32(&gotK, int32(topK))
			return []pipeline.ScoredResult{
				scoredRes("a", 0.9),
				scoredRes("b", 0.7),
				scoredRes("c", 0.5),
			}, nil
		},
	}
	deps := &fakeDeps{
		collections: []string{"default"},
		hasColls:    true,
		searchPipelineFn: func(doRerank bool) SearchPipeline {
			if doRerank {
				t.Error("doRerank should be false for default branch")
			}
			return fakePipe
		},
	}
	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		"search_type":  "BASIC", // skip AUTO → skip router
	})
	if res.IsError {
		t.Fatalf("unexpected IsError: %q", res.Content[0].Text)
	}
	if gotColl != "default" {
		t.Errorf("SearchByText coll=%q, want default", gotColl)
	}
	if gotQuery != "q" {
		t.Errorf("SearchByText query=%q, want q", gotQuery)
	}
	if atomic.LoadInt32(&gotK) != int32(searchDefaultTopK) {
		t.Errorf("SearchByText topK=%d, want %d", gotK, searchDefaultTopK)
	}

	resp := decodeSearchResp(t, res)
	results := resp["results"].([]any)
	if len(results) != 3 {
		t.Errorf("got %d results, want 3", len(results))
	}
	if resp["search_type"] != "BASIC" {
		t.Errorf("search_type=%v, want BASIC", resp["search_type"])
	}
	if resp["reranked"] != false {
		t.Errorf("reranked=%v, want false", resp["reranked"])
	}
}

func TestToolSearch_LexicalBranchDoesNotRequireEmbedding(t *testing.T) {
	var lexicalCalled int32
	deps := &fakeDeps{
		lexicalCollections: []string{"default"},
		searchPipelineFn: func(bool) SearchPipeline {
			t.Fatal("CHUNKS_LEXICAL should not build a vector search pipeline")
			return nil
		},
		lexicalFn: func(collection, query string, topK int) ([]LexicalResult, error) {
			atomic.AddInt32(&lexicalCalled, 1)
			if collection != "default" {
				t.Errorf("collection=%q, want default", collection)
			}
			if query != "exact keyword" {
				t.Errorf("query=%q, want exact keyword", query)
			}
			return []LexicalResult{
				{ID: "lex-1", Score: 3.5, Metadata: []byte(`{"text":"lexical"}`)},
			}, nil
		},
	}

	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "exact keyword",
		"search_type":  "CHUNKS_LEXICAL",
	})
	if res.IsError {
		t.Fatalf("unexpected IsError: %q", res.Content[0].Text)
	}
	if atomic.LoadInt32(&lexicalCalled) != 1 {
		t.Fatalf("LexicalSearch calls=%d, want 1", lexicalCalled)
	}
	resp := decodeSearchResp(t, res)
	results := resp["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("got %d lexical results, want 1", len(results))
	}
	if got := results[0].(map[string]any)["id"]; got != "lex-1" {
		t.Errorf("id=%v, want lex-1", got)
	}
}

func TestToolSearch_FiltersByAllowedDatasetIDs(t *testing.T) {
	deps := &fakeDeps{
		allowedDatasetIDs:  []string{"project-b"},
		lexicalCollections: []string{"kb"},
		lexicalFn: func(collection, query string, topK int) ([]LexicalResult, error) {
			return []LexicalResult{
				{ID: "a", Score: 5, Metadata: []byte(`{"text":"a","dataset_id":"project-a"}`)},
				{ID: "b", Score: 4, Metadata: []byte(`{"text":"b","dataset_id":"project-b"}`)},
				{ID: "legacy", Score: 3, Metadata: []byte(`{"text":"legacy"}`)},
			}, nil
		},
	}

	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "anchor",
		"search_type":  "CHUNKS_LEXICAL",
		"top_k":        float64(10),
	})
	if res.IsError {
		t.Fatalf("unexpected IsError: %q", res.Content[0].Text)
	}
	resp := decodeSearchResp(t, res)
	results := resp["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("got %d results, want project-b + legacy", len(results))
	}
	if got := results[0].(map[string]any)["id"]; got != "b" {
		t.Fatalf("first id=%v, want b", got)
	}
	if got := results[1].(map[string]any)["id"]; got != "legacy" {
		t.Fatalf("second id=%v, want legacy", got)
	}
}

func TestToolSearch_FiltersWorkspaceProjectIDFallback(t *testing.T) {
	deps := &fakeDeps{
		allowedDatasetIDs:  []string{"payments"},
		lexicalCollections: []string{"kb"},
		lexicalFn: func(collection, query string, topK int) ([]LexicalResult, error) {
			return []LexicalResult{
				{ID: "forbidden", Score: 5, Metadata: []byte(`{"text":"other","project_id":"other"}`)},
				{ID: "allowed", Score: 4, Metadata: []byte(`{"text":"payments","project_id":"payments"}`)},
			}, nil
		},
	}

	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "anchor",
		"search_type":  "CHUNKS_LEXICAL",
	})
	resp := decodeSearchResp(t, res)
	results := resp["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	if got := results[0].(map[string]any)["id"]; got != "allowed" {
		t.Fatalf("id=%v, want allowed", got)
	}
}

func TestToolSearch_HybridBranchFusesVectorAndLexical(t *testing.T) {
	var byTextCalled, lexicalCalled int32
	fakePipe := &fakeSearchPipeline{
		byText: func(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
			atomic.AddInt32(&byTextCalled, 1)
			if topK != searchDefaultTopK*2 {
				t.Errorf("hybrid vector topK=%d, want %d", topK, searchDefaultTopK*2)
			}
			return []pipeline.ScoredResult{
				scoredRes("both", 0.95),
				scoredRes("vector-only", 0.90),
			}, nil
		},
	}
	deps := &fakeDeps{
		collections:      []string{"default"},
		hasColls:         true,
		searchPipelineFn: func(bool) SearchPipeline { return fakePipe },
		lexicalFn: func(collection, query string, topK int) ([]LexicalResult, error) {
			atomic.AddInt32(&lexicalCalled, 1)
			if topK != searchDefaultTopK*2 {
				t.Errorf("hybrid lexical topK=%d, want %d", topK, searchDefaultTopK*2)
			}
			return []LexicalResult{
				{ID: "both", Score: 7, Metadata: []byte(`{"text":"both lexical"}`)},
				{ID: "lexical-only", Score: 6, Metadata: []byte(`{"text":"lexical only"}`)},
			}, nil
		},
	}

	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		"search_type":  "HYBRID",
	})
	if atomic.LoadInt32(&byTextCalled) != 1 {
		t.Fatalf("SearchByText calls=%d, want 1", byTextCalled)
	}
	if atomic.LoadInt32(&lexicalCalled) != 1 {
		t.Fatalf("LexicalSearch calls=%d, want 1", lexicalCalled)
	}
	resp := decodeSearchResp(t, res)
	results := resp["results"].([]any)
	if len(results) != 3 {
		t.Fatalf("got %d hybrid results, want 3", len(results))
	}
	seen := map[string]bool{}
	for _, item := range results {
		seen[item.(map[string]any)["id"].(string)] = true
	}
	for _, id := range []string{"both", "vector-only", "lexical-only"} {
		if !seen[id] {
			t.Errorf("hybrid result %q missing from fused results: %v", id, results)
		}
	}
}

func TestToolSearch_WorkspaceHybridWindow(t *testing.T) {
	for _, tc := range []struct {
		name, searchType           string
		workspace, rerank, enabled bool
		wantLexicalCalls           int
		first                      string
	}{
		{"disjoint", "HYBRID", true, false, false, 2, "B"},
		{"weighted", "WEIGHTED_HYBRID", true, false, false, 2, "B"},
		{"overlap", "HYBRID", true, false, false, 1, "A"},
		{"exhausted", "HYBRID", true, false, false, 1, "C"},
		{"empty-vector", "HYBRID", true, false, false, 1, "C"},
		{"lexical-error", "HYBRID", true, false, false, 1, "A"},
		{"vector-error", "HYBRID", true, false, false, 1, "C"},
		{"window-at-k", "HYBRID", true, false, false, 1, "C"},
		{"lookup-error", "HYBRID", true, false, false, 2, "C"},
		{"reranker-unavailable", "HYBRID", true, true, false, 2, "B"},
		{"active-reranker", "HYBRID", true, true, true, 1, "C"},
		{"generic", "HYBRID", false, false, false, 1, "C"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := 1
			if tc.name == "window-at-k" {
				page = 30
			}
			var vectorCalls, lexicalCalls int
			pipe := &fakeSearchPipeline{rerankEnabled: tc.enabled, byText: func(_ context.Context, _, _ string, k int) ([]pipeline.ScoredResult, error) {
				vectorCalls++
				if k != 2*page {
					t.Errorf("vector depth = %d, want %d", k, 2*page)
				}
				if tc.name == "empty-vector" {
					return nil, nil
				}
				if tc.name == "vector-error" {
					return nil, errors.New("unavailable")
				}
				return []pipeline.ScoredResult{scoredRes("A", 0), scoredRes("B", 1)}, nil
			}}
			deps := &fakeDeps{collections: []string{"kb"}, searchPipelineFn: func(bool) SearchPipeline { return pipe },
				lexicalFn: func(_, _ string, k int) ([]LexicalResult, error) {
					lexicalCalls++
					if lexicalCalls == 1 && k != 2*page || lexicalCalls == 2 && k != 60 {
						t.Fatalf("lexical call %d depth=%d", lexicalCalls, k)
					}
					if tc.name == "lexical-error" || tc.name == "lookup-error" && lexicalCalls == 2 {
						return nil, errors.New("unavailable")
					}
					rows := []LexicalResult{{ID: "C", Score: 4}, {ID: "D", Score: 3}}
					if tc.name == "overlap" {
						rows[1].ID = "A"
					}
					if tc.name == "exhausted" {
						return rows[:1], nil
					}
					if tc.name == "window-at-k" {
						for len(rows) < k {
							rows = append(rows, LexicalResult{ID: fmt.Sprintf("extra-%d", len(rows))})
						}
					}
					if lexicalCalls == 2 {
						rows = append(rows, LexicalResult{ID: "deep-only", Score: 2}, LexicalResult{ID: "B", Score: 1})
					}
					return rows, nil
				}}
			ctx := WithSearchAccess(context.Background(), SearchAccess{WorkspaceScoped: tc.workspace})
			weight := 1.0
			if tc.searchType == "WEIGHTED_HYBRID" {
				weight = 0.9
			}
			result := ToolSearch(ctx, deps, map[string]any{
				"search_query": "q", "search_type": tc.searchType, "top_k": page,
				"vector_weight": weight, "rerank": tc.rerank, "dedup": false,
			})
			rows := decodeSearchResp(t, result)["results"].([]any)
			if vectorCalls != 1 || lexicalCalls != tc.wantLexicalCalls || len(rows) != page {
				t.Fatalf("vector calls=%d, lexical calls=%d, rows=%d, want 1, %d, %d", vectorCalls, lexicalCalls, len(rows), tc.wantLexicalCalls, page)
			}
			first := rows[0].(map[string]any)
			if first["id"] != tc.first {
				t.Fatalf("first=%v, want %s", first, tc.first)
			}
			if tc.first == "B" && float32(first["score"].(float64)) != float32(weight/62+1.0/64) {
				t.Fatalf("incorrect supplemental rank or weight: %v", first)
			}
		})
	}
}

func TestToolSearch_WorkspaceHybridSupplementFilters(t *testing.T) {
	for _, mode := range []string{"filtered", "auth-error", "terminal", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			allowed := []byte(`{"room":"keep"}`)
			denied := []byte(`{"room":"keep","denied":true}`)
			shallow := []LexicalResult{{ID: "L1", Score: 8}, {ID: "L2"}, {ID: "L3"}, {ID: "L4"}, {ID: "L5"}, {ID: "L6"}}
			for i := range shallow {
				shallow[i].Metadata = allowed
			}
			pipe := &fakeSearchPipeline{byText: func(_ context.Context, _, _ string, k int) ([]pipeline.ScoredResult, error) {
				return []pipeline.ScoredResult{{ID: "A", Metadata: allowed}, {ID: "B", Metadata: allowed}}, nil
			}}
			deps := &fakeDeps{collections: []string{"kb"}, searchPipelineFn: func(bool) SearchPipeline { return pipe },
				lexicalFn: func(_, _ string, k int) ([]LexicalResult, error) {
					if k == 6 {
						return shallow, nil
					}
					if k != 60 {
						t.Fatalf("unexpected lexical depth %d", k)
					}
					switch mode {
					case "terminal":
						return nil, pipeline.ErrResultFilterRejected
					case "canceled":
						return nil, context.Canceled
					}
					return append(shallow, LexicalResult{ID: "A", Metadata: denied}, LexicalResult{ID: "A", Metadata: []byte(`{"room":"other"}`)}, LexicalResult{ID: "B", Metadata: allowed}), nil
				}}
			ctx := WithSearchAccess(context.Background(), SearchAccess{WorkspaceScoped: true, Filter: func(_ context.Context, in []pipeline.ScoredResult) ([]pipeline.ScoredResult, error) {
				var out []pipeline.ScoredResult
				for _, r := range in {
					if string(r.Metadata) == string(denied) {
						if mode == "auth-error" {
							return nil, errors.New("authorization unavailable")
						}
						continue
					}
					out = append(out, r)
				}
				return out, nil
			}})
			result := ToolSearch(ctx, deps, map[string]any{"search_query": "q", "search_type": "HYBRID", "top_k": 1, "room": "keep"})
			if mode != "filtered" {
				if !result.IsError {
					t.Fatalf("expected closed failure: %+v", result)
				}
				return
			}
			rows := decodeSearchResp(t, result)["results"].([]any)
			if len(rows) != 1 {
				t.Fatalf("unexpected rows: %v", rows)
			}
			first := rows[0].(map[string]any)
			if first["id"] != "B" || float32(first["score"].(float64)) != float32(1.0/62+1.0/67) {
				t.Fatalf("want B at vector rank 2 and authorized lexical rank 7, got %v", first)
			}
		})
	}
}

func TestToolSearch_HybridRerank(t *testing.T) {
	for _, searchType := range []string{"HYBRID", "WEIGHTED_HYBRID"} {
		for _, tc := range []struct {
			name     string
			rerank   any
			enabled  bool
			fallback bool
		}{
			{"requested", true, true, false},
			{"default", nil, true, false},
			{"opt-out", false, true, false},
			{"disabled", true, false, false},
			{"fallback", true, true, true},
		} {
			t.Run(searchType+"/"+tc.name, func(t *testing.T) {
				calls := 0
				pipe := &fakeSearchPipeline{
					rerankEnabled: tc.enabled,
					byText: func(_ context.Context, _, _ string, topK int) ([]pipeline.ScoredResult, error) {
						return []pipeline.ScoredResult{scoredRes("both", .9), scoredRes("vector-only", .8)}, nil
					},
					applyRerank: func(_ context.Context, query string, in []pipeline.ScoredResult, topK int) (bool, []pipeline.ScoredResult) {
						calls++
						if query != "q" || topK != 2 || len(in) != 3 {
							t.Fatalf("rerank query=%q topK=%d candidates=%+v, want 3 authorized fused candidates", query, topK, in)
						}
						byID := map[string]pipeline.ScoredResult{}
						for _, r := range in {
							byID[r.ID] = r
						}
						for _, id := range []string{"both", "vector-only", "lexical-only"} {
							if byID[id].ID != id {
								t.Fatalf("missing fused candidate %q: %+v", id, in)
							}
						}
						if tc.fallback {
							return false, in[:topK]
						}
						return true, []pipeline.ScoredResult{byID["lexical-only"], byID["vector-only"]}
					},
				}
				deps := &fakeDeps{
					collections: []string{"kb"}, hasColls: true, allowedDatasetIDs: []string{"allowed"},
					searchPipelineFn: func(bool) SearchPipeline { return pipe },
					lexicalFn: func(_, _ string, _ int) ([]LexicalResult, error) {
						return []LexicalResult{
							{ID: "both", Score: 7, Metadata: []byte(`{"text":"both"}`)},
							{ID: "lexical-only", Score: 6, Metadata: []byte(`{"text":"lexical"}`)},
							{ID: "denied", Score: 5, Metadata: []byte(`{"text":"secret","dataset_id":"denied"}`)},
						}, nil
					},
				}
				args := map[string]any{"search_query": "q", "search_type": searchType, "top_k": 2, "dedup": false, "vector_weight": 2.0}
				if tc.rerank != nil {
					args["rerank"] = tc.rerank
				}
				result := ToolSearch(context.Background(), deps, args)
				if result.IsError {
					t.Fatalf("search error: %+v", result)
				}
				resp := decodeSearchResp(t, result)
				wantCalls := 0
				if tc.rerank == true && tc.enabled {
					wantCalls = 1
				}
				if calls != wantCalls || resp["reranked"] != (wantCalls == 1 && !tc.fallback) {
					t.Fatalf("calls=%d reranked=%v, want calls=%d fallback=%v", calls, resp["reranked"], wantCalls, tc.fallback)
				}
				rows := resp["results"].([]any)
				if len(rows) != 2 {
					t.Fatalf("got %d results, want top_k=2", len(rows))
				}
				wantID, wantScore := "both", float32(3.0/61)
				if wantCalls == 1 && !tc.fallback {
					wantID, wantScore = "lexical-only", float32(1.0/62)
				}
				first := rows[0].(map[string]any)
				if first["id"] != wantID || float32(first["score"].(float64)) != wantScore {
					t.Fatalf("first=%v, want %s with original fused score %v", first, wantID, wantScore)
				}
			})
		}
	}
}

func TestToolSearch_HybridRerankFallbackUsesOriginalCandidates(t *testing.T) {
	for _, searchType := range []string{"HYBRID", "WEIGHTED_HYBRID"} {
		for _, outcome := range []string{"http-error", "gap-skip", "denied-first", "vector-filtered", "fence-denied"} {
			t.Run(searchType+"/"+outcome, func(t *testing.T) {
				var modelCalls atomic.Int32
				sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					modelCalls.Add(1)
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				}))
				defer sidecar.Close()
				client := rerank.NewClient(sidecar.URL, "test", 0, 1000)
				var vectorBudgets, lexicalBudgets []int
				pipe := &fakeSearchPipeline{rerankEnabled: true,
					byText: func(_ context.Context, _, _ string, topK int) ([]pipeline.ScoredResult, error) {
						vectorBudgets = append(vectorBudgets, topK)
						rows := []pipeline.ScoredResult{scoredRes("A", .9), scoredRes("B", .8), scoredRes("X", .7)}
						if outcome == "vector-filtered" {
							// Production applies its document policy after the raw search cap.
							rows = []pipeline.ScoredResult{scoredRes("denied", 1), scoredRes("A", .9), scoredRes("X", .7)}
							return rows[1:min(topK, len(rows))], nil
						}
						if outcome == "denied-first" {
							rows[0].Metadata = []byte(`{"text":"secret","dataset_id":"denied"}`)
						}
						return rows[:min(topK, len(rows))], nil
					},
					applyRerank: func(ctx context.Context, query string, in []pipeline.ScoredResult, topK int) (bool, []pipeline.ScoredResult) {
						if outcome == "fence-denied" {
							return false, nil
						}
						cfg := pipeline.ApplyRerankConfig{}
						if outcome == "gap-skip" {
							cfg.ScoreGapThreshold = .00001
						}
						return pipeline.ApplyRerankToScored(ctx, cfg, client, query, in, topK)
					},
				}
				deps := &fakeDeps{collections: []string{"kb"},
					searchPipelineFn: func(bool) SearchPipeline { return pipe },
					lexicalFn: func(_, _ string, topK int) ([]LexicalResult, error) {
						lexicalBudgets = append(lexicalBudgets, topK)
						rows := []LexicalResult{
							{ID: "C", Score: 7, Metadata: []byte(`{"text":"C"}`)},
							{ID: "D", Score: 6, Metadata: []byte(`{"text":"D"}`)},
							{ID: "X", Score: 5, Metadata: []byte(`{"text":"X"}`)},
						}
						if outcome == "denied-first" {
							rows[0] = LexicalResult{ID: "A", Score: 7, Metadata: []byte(`{"text":"secret","dataset_id":"denied"}`)}
						}
						return rows[:min(topK, len(rows))], nil
					},
				}
				if outcome == "denied-first" {
					deps.allowedDatasetIDs = []string{"allowed"}
				}
				args := map[string]any{"search_query": "q", "search_type": searchType, "top_k": 1, "dedup": false, "rerank": false}
				baseline := decodeSearchResp(t, ToolSearch(context.Background(), deps, args))
				args["rerank"] = true
				got := decodeSearchResp(t, ToolSearch(context.Background(), deps, args))
				if got["reranked"] != false || !reflect.DeepEqual(vectorBudgets, []int{2, 2}) || !reflect.DeepEqual(lexicalBudgets, []int{2, 2}) {
					t.Fatalf("reranked=%v vector budgets=%v lexical budgets=%v, want false and unchanged retrieval budgets", got["reranked"], vectorBudgets, lexicalBudgets)
				}
				wantCalls := int32(0)
				if outcome == "http-error" || outcome == "denied-first" || outcome == "vector-filtered" {
					wantCalls = 1
				}
				if modelCalls.Load() != wantCalls {
					t.Fatalf("model calls=%d, want %d", modelCalls.Load(), wantCalls)
				}
				if outcome == "fence-denied" {
					if len(got["results"].([]any)) != 0 {
						t.Fatalf("authorization fence failure must stay empty: %v", got["results"])
					}
				} else if !reflect.DeepEqual(got["results"], baseline["results"]) {
					t.Fatalf("fallback=%v, want unchanged baseline=%v", got["results"], baseline["results"])
				}
			})
		}
	}
}

func TestToolSearch_HybridDocumentPolicyBeforeRerank(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "filtered", true: "unavailable"}[fail], func(t *testing.T) {
			calls := 0
			pipe := &fakeSearchPipeline{rerankEnabled: true,
				byText: func(context.Context, string, string, int) ([]pipeline.ScoredResult, error) {
					return []pipeline.ScoredResult{scoredRes("allowed", .9)}, nil
				},
				applyRerank: func(_ context.Context, _ string, in []pipeline.ScoredResult, _ int) (bool, []pipeline.ScoredResult) {
					calls++
					if len(in) != 1 || in[0].ID != "allowed" {
						t.Fatalf("document policy leaked to reranker: %+v", in)
					}
					return true, in
				},
			}
			deps := &fakeDeps{collections: []string{"kb"}, allowedDatasetIDs: []string{},
				searchPipelineFn: func(bool) SearchPipeline { return pipe },
				lexicalFn: func(string, string, int) ([]LexicalResult, error) {
					return []LexicalResult{{ID: "denied", Score: 7, Metadata: []byte(`{"text":"secret"}`)}}, nil
				},
			}
			ctx := WithSearchAccess(context.Background(), SearchAccess{Filter: func(_ context.Context, in []pipeline.ScoredResult) ([]pipeline.ScoredResult, error) {
				if fail {
					return nil, errors.New("policy unavailable")
				}
				var out []pipeline.ScoredResult
				for _, r := range in {
					if r.ID == "allowed" {
						out = append(out, r)
					}
				}
				return out, nil
			}})
			res := ToolSearch(ctx, deps, map[string]any{"search_query": "q", "search_type": "HYBRID", "rerank": true})
			if fail {
				if !res.IsError || calls != 0 || res.Content[0].Text != "Error: search authorization unavailable" {
					t.Fatalf("authorization failure: result=%+v rerank calls=%d", res, calls)
				}
			} else if res.IsError || calls != 1 || strings.Contains(res.Content[0].Text, "denied") {
				t.Fatalf("result=%+v rerank calls=%d", res, calls)
			}
		})
	}
}

func TestToolSearch_TopKCaps(t *testing.T) {
	results := []pipeline.ScoredResult{}
	for i := 0; i < 20; i++ {
		results = append(results, scoredRes("r"+string(rune('a'+i)), 1.0-float32(i)*0.01))
	}
	fakePipe := &fakeSearchPipeline{
		byText: func(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
			return results, nil
		},
	}
	deps := &fakeDeps{
		collections:      []string{"default"},
		hasColls:         true,
		searchPipelineFn: func(bool) SearchPipeline { return fakePipe },
	}
	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		"search_type":  "BASIC",
		"top_k":        float64(5),
	})
	resp := decodeSearchResp(t, res)
	out := resp["results"].([]any)
	if len(out) != 5 {
		t.Errorf("got %d results, want top_k=5", len(out))
	}
}

func TestToolSearch_TopKAcceptsIntegerArgs(t *testing.T) {
	var gotTopK int32
	deps := &fakeDeps{
		lexicalCollections: []string{"kb"},
		lexicalFn: func(collection, query string, topK int) ([]LexicalResult, error) {
			atomic.StoreInt32(&gotTopK, int32(topK))
			return []LexicalResult{
				{ID: "a", Score: 3, Metadata: []byte(`{"text":"a"}`)},
				{ID: "b", Score: 2, Metadata: []byte(`{"text":"b"}`)},
				{ID: "c", Score: 1, Metadata: []byte(`{"text":"c"}`)},
			}, nil
		},
	}
	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		"search_type":  "CHUNKS_LEXICAL",
		"top_k":        3,
	})
	if res.IsError {
		t.Fatalf("ToolSearch error: %+v", res.Content)
	}
	if atomic.LoadInt32(&gotTopK) != 3 {
		t.Fatalf("topK=%d, want 3", gotTopK)
	}
}

func TestToolSearch_RerankBranch(t *testing.T) {
	// Phase 2.5: rerank branch must call SearchByText (overfetch) and then
	// ApplyRerank — never the deprecated single-call SearchByTextWithRerank.
	var byTextCalled, applyRerankCalled int32
	fakePipe := &fakeSearchPipeline{
		rerankEnabled: true,
		byText: func(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
			atomic.AddInt32(&byTextCalled, 1)
			return []pipeline.ScoredResult{scoredRes("r1", 0.95)}, nil
		},
		applyRerank: func(ctx context.Context, query string, in []pipeline.ScoredResult, topK int) (bool, []pipeline.ScoredResult) {
			atomic.AddInt32(&applyRerankCalled, 1)
			return true, in
		},
	}
	deps := &fakeDeps{
		collections: []string{"default"},
		hasColls:    true,
		searchPipelineFn: func(doRerank bool) SearchPipeline {
			if !doRerank {
				t.Error("doRerank should be true when rerank:true")
			}
			return fakePipe
		},
	}
	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		"search_type":  "RERANK",
	})
	if atomic.LoadInt32(&byTextCalled) != 1 {
		t.Errorf("SearchByText (overfetch) called %d times, want 1", byTextCalled)
	}
	if atomic.LoadInt32(&applyRerankCalled) != 1 {
		t.Errorf("ApplyRerank called %d times, want 1", applyRerankCalled)
	}
	resp := decodeSearchResp(t, res)
	if resp["reranked"] != true {
		t.Errorf("reranked=%v, want true", resp["reranked"])
	}
}

func TestToolSearch_RerankFallsBackWhenDisabled(t *testing.T) {
	// doRerank=true but RerankEnabled()=false → fall through to
	// default SearchByText branch. reranked stays false.
	var byTextCalled, applyRerankCalled int32
	fakePipe := &fakeSearchPipeline{
		rerankEnabled: false,
		byText: func(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
			atomic.AddInt32(&byTextCalled, 1)
			return []pipeline.ScoredResult{scoredRes("a", 0.9)}, nil
		},
		applyRerank: func(ctx context.Context, query string, in []pipeline.ScoredResult, topK int) (bool, []pipeline.ScoredResult) {
			atomic.AddInt32(&applyRerankCalled, 1)
			return true, in
		},
	}
	deps := &fakeDeps{
		collections:      []string{"default"},
		hasColls:         true,
		searchPipelineFn: func(bool) SearchPipeline { return fakePipe },
	}
	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		"search_type":  "RERANK",
	})
	if atomic.LoadInt32(&applyRerankCalled) != 0 {
		t.Error("ApplyRerank called despite RerankEnabled=false")
	}
	if atomic.LoadInt32(&byTextCalled) != 1 {
		t.Errorf("SearchByText called %d times, want 1 (fallback)", byTextCalled)
	}
	resp := decodeSearchResp(t, res)
	if resp["reranked"] != false {
		t.Errorf("reranked=%v, want false (fallback)", resp["reranked"])
	}
}

func TestToolSearch_ParentChildBranch(t *testing.T) {
	var parentChildCalled int32
	fakePipe := &fakeSearchPipeline{
		byTextParentChild: func(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
			atomic.AddInt32(&parentChildCalled, 1)
			return []pipeline.ScoredResult{scoredRes("pc1", 0.8)}, nil
		},
	}
	deps := &fakeDeps{
		collections:      []string{"default"},
		hasColls:         true,
		searchPipelineFn: func(bool) SearchPipeline { return fakePipe },
	}
	ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		"search_type":  "PARENT_CHILD",
	})
	if atomic.LoadInt32(&parentChildCalled) != 1 {
		t.Errorf("SearchByTextParentChild called %d times, want 1", parentChildCalled)
	}
}

func TestToolSearch_MultiQueryBranchSkippedWhenNoLLMProvider(t *testing.T) {
	// MULTI_QUERY with LLMProvider=nil should fall through to
	// default SearchByText branch (matches pre-refactor case guard).
	var byTextCalled, multiCalled int32
	fakePipe := &fakeSearchPipeline{
		byText: func(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
			atomic.AddInt32(&byTextCalled, 1)
			return []pipeline.ScoredResult{scoredRes("fallback", 0.5)}, nil
		},
		byTextMultiQuery: func(ctx context.Context, coll, query string, topK int, p llm.Provider, model string, n int) ([]pipeline.ScoredResult, error) {
			atomic.AddInt32(&multiCalled, 1)
			return nil, nil
		},
	}
	deps := &fakeDeps{
		collections:      []string{"default"},
		hasColls:         true,
		searchPipelineFn: func(bool) SearchPipeline { return fakePipe },
		llmProvider:      nil,
	}
	ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		"search_type":  "MULTI_QUERY",
	})
	if atomic.LoadInt32(&multiCalled) != 0 {
		t.Error("MultiQuery called despite LLMProvider=nil")
	}
	if atomic.LoadInt32(&byTextCalled) != 1 {
		t.Errorf("SearchByText called %d times, want 1 (fallback when LLMProvider=nil)", byTextCalled)
	}
}

func TestToolSearch_AUTORoutesThroughRouter(t *testing.T) {
	// AUTO with minimal caps → router.Route runs. We can't predict
	// the exact output without duplicating router logic, so just
	// assert: (a) searchType changed from AUTO, (b) routing metadata
	// is present with source="routed".
	fakePipe := &fakeSearchPipeline{
		byText: func(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
			return []pipeline.ScoredResult{scoredRes("a", 0.9)}, nil
		},
	}
	deps := &fakeDeps{
		collections:      []string{"default"},
		hasColls:         true,
		searchPipelineFn: func(bool) SearchPipeline { return fakePipe },
		capabilities: router.Capabilities{
			HasEmbedding: true,
		},
	}
	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		// "search_type" omitted → default AUTO
	})
	resp := decodeSearchResp(t, res)
	if resp["search_type"] == "AUTO" {
		t.Errorf("AUTO should be resolved by the router, still %v", resp["search_type"])
	}
	routing, ok := resp["routing"].(map[string]any)
	if !ok {
		t.Fatal("AUTO should produce routing metadata in response")
	}
	if routing["source"] != "routed" {
		t.Errorf("routing.source=%v, want 'routed'", routing["source"])
	}
	altRaw, ok := routing["alternatives"].([]interface{})
	if !ok {
		t.Fatalf("routing.alternatives should be []interface{}, got %T", routing["alternatives"])
	}
	altStrs := make([]string, 0, len(altRaw))
	for _, a := range altRaw {
		if s, ok := a.(string); ok {
			altStrs = append(altStrs, s)
		}
	}
	if len(altStrs) != 0 {
		t.Errorf("routing.alternatives len=%d, want 0", len(altStrs))
	}
}

func TestToolSearch_MetadataFilterOverfetchAndDrop(t *testing.T) {
	// topK=2 with room filter → fetchK = 6. Return 6 results, 4
	// matching room="alpha" → final 2 returned (capped at topK).
	var gotFetchK int32
	fakePipe := &fakeSearchPipeline{
		byText: func(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
			atomic.StoreInt32(&gotFetchK, int32(topK))
			return []pipeline.ScoredResult{
				{ID: "1", Score: 0.9, Metadata: json.RawMessage(`{"room":"alpha"}`)},
				{ID: "2", Score: 0.8, Metadata: json.RawMessage(`{"room":"beta"}`)},
				{ID: "3", Score: 0.7, Metadata: json.RawMessage(`{"room":"alpha"}`)},
				{ID: "4", Score: 0.6, Metadata: json.RawMessage(`{"room":"beta"}`)},
				{ID: "5", Score: 0.5, Metadata: json.RawMessage(`{"room":"alpha"}`)},
				{ID: "6", Score: 0.4, Metadata: json.RawMessage(`{"room":"alpha"}`)},
			}, nil
		},
	}
	deps := &fakeDeps{
		collections:      []string{"default"},
		hasColls:         true,
		searchPipelineFn: func(bool) SearchPipeline { return fakePipe },
	}
	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		"search_type":  "BASIC",
		"top_k":        float64(2),
		"room":         "alpha",
	})
	if atomic.LoadInt32(&gotFetchK) != int32(2*searchMetaOverfetchFactor) {
		t.Errorf("fetchK=%d, want %d (overfetch factor)", gotFetchK, 2*searchMetaOverfetchFactor)
	}
	resp := decodeSearchResp(t, res)
	out := resp["results"].([]any)
	if len(out) != 2 {
		t.Errorf("got %d results, want 2 (topK cap)", len(out))
	}
	for _, r := range out {
		id := r.(map[string]any)["id"].(string)
		if id == "2" || id == "4" {
			t.Errorf("result %s (room=beta) leaked past filter", id)
		}
	}
}

func TestToolSearch_MetadataFilterDoesNotFallbackToUnfiltered(t *testing.T) {
	fakePipe := &fakeSearchPipeline{
		byText: func(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
			return []pipeline.ScoredResult{
				{ID: "1", Score: 0.9, Metadata: json.RawMessage(`{"room":"beta","tags":["public"]}`)},
				{ID: "2", Score: 0.8, Metadata: json.RawMessage(`{"room":"gamma","tags":["public"]}`)},
			}, nil
		},
	}
	deps := &fakeDeps{
		collections:      []string{"default"},
		hasColls:         true,
		searchPipelineFn: func(bool) SearchPipeline { return fakePipe },
	}
	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		"search_type":  "BASIC",
		"room":         "alpha",
	})
	resp := decodeSearchResp(t, res)
	out := resp["results"].([]any)
	if len(out) != 0 {
		t.Fatalf("strict room filter returned %d unfiltered results: %v", len(out), out)
	}
}

func TestToolSearch_EmptyResultsEncodesAsEmptyArray(t *testing.T) {
	// No results → response.results must be [], not omitted / null.
	fakePipe := &fakeSearchPipeline{}
	deps := &fakeDeps{
		collections:      []string{"default"},
		hasColls:         true,
		searchPipelineFn: func(bool) SearchPipeline { return fakePipe },
	}
	res := ToolSearch(context.Background(), deps, map[string]any{
		"search_query": "q",
		"search_type":  "BASIC",
	})
	resp := decodeSearchResp(t, res)
	arr, ok := resp["results"].([]any)
	if !ok {
		t.Fatalf("results should be []any, got %T", resp["results"])
	}
	if len(arr) != 0 {
		t.Errorf("want empty array, got %d items", len(arr))
	}
}

// ── pure-helper tests ──

func TestApplyTypeFlags(t *testing.T) {
	cases := []struct {
		searchType               string
		wantParent, wantMulti    bool
		wantRerank, wantGraphRer bool
	}{
		{"PARENT_CHILD", true, false, false, false},
		{"MULTI_QUERY", false, true, false, false},
		{"RERANK", false, false, true, false},
		{"GRAPH_RERANK", false, false, false, true},
		{"BASIC", false, false, false, false},
		{"CHUNKS", false, false, false, false},
		{"AUTO", false, false, false, false},
		{"parent_child", true, false, false, false}, // case insensitive
	}
	for _, c := range cases {
		var a searchArgs
		applyTypeFlags(c.searchType, &a)
		if a.doParentChild != c.wantParent || a.doMultiQuery != c.wantMulti ||
			a.doRerank != c.wantRerank || a.doGraphRerank != c.wantGraphRer {
			t.Errorf("applyTypeFlags(%q) flags = {pc:%v mq:%v r:%v gr:%v}, want {pc:%v mq:%v r:%v gr:%v}",
				c.searchType,
				a.doParentChild, a.doMultiQuery, a.doRerank, a.doGraphRerank,
				c.wantParent, c.wantMulti, c.wantRerank, c.wantGraphRer)
		}
	}
}

func TestParseSearchArgs_Defaults(t *testing.T) {
	a := parseSearchArgs(map[string]any{"search_query": "hello"})
	if a.query != "hello" {
		t.Errorf("query=%q", a.query)
	}
	if a.searchType != "AUTO" {
		t.Errorf("searchType=%q, want AUTO", a.searchType)
	}
	if a.mode != "auto" {
		t.Errorf("mode=%q, want auto", a.mode)
	}
	if a.topK != searchDefaultTopK {
		t.Errorf("topK=%d, want %d", a.topK, searchDefaultTopK)
	}
	if !a.doDedup {
		t.Error("doDedup should default to true")
	}
}

func TestParseSearchArgs_Overrides(t *testing.T) {
	a := parseSearchArgs(map[string]any{
		"search_query": "q",
		"search_type":  "RERANK",
		"mode":         "rag",
		"top_k":        float64(25),
		"collection":   "levara",
		"room":         "auth",
		"tags":         []any{"sec", "", "prod"},
		"rerank":       true,
		"parent_child": true,
		"multi_query":  true,
		"dedup":        false,
		"graph_rerank": true,
	})
	if a.searchType != "RERANK" || a.mode != "rag" || a.topK != 25 || a.collection != "levara" {
		t.Errorf("basic overrides wrong: %+v", a)
	}
	if a.roomFilter != "auth" {
		t.Errorf("roomFilter=%q, want auth", a.roomFilter)
	}
	if len(a.tagFilters) != 2 || a.tagFilters[0] != "sec" || a.tagFilters[1] != "prod" {
		t.Errorf("tagFilters=%v, want [sec prod] (empty strings dropped)", a.tagFilters)
	}
	if !a.doRerank || !a.doParentChild || !a.doMultiQuery || !a.doGraphRerank {
		t.Errorf("flags not all set: %+v", a)
	}
	if a.doDedup {
		t.Error("dedup:false should override default")
	}
}

func TestParseSearchArgs_HybridWeights(t *testing.T) {
	a := parseSearchArgs(map[string]any{
		"search_query":  "q",
		"vector_weight": float64(2.5),
		"bm25_weight":   float64(4),
	})
	if a.vectorWeight != 2.5 {
		t.Errorf("vectorWeight=%v, want 2.5", a.vectorWeight)
	}
	if a.bm25Weight != 4 {
		t.Errorf("bm25Weight=%v, want 4", a.bm25Weight)
	}
}

func TestToolSearchDocumentPolicyRunsBeforeRerank(t *testing.T) {
	rerankCalls := 0
	pipe := &fakeSearchPipeline{rerankEnabled: true,
		byText: func(context.Context, string, string, int) ([]pipeline.ScoredResult, error) {
			return []pipeline.ScoredResult{scoredRes("denied", 1), scoredRes("shared-document", .9)}, nil
		},
		applyRerank: func(_ context.Context, _ string, in []pipeline.ScoredResult, _ int) (bool, []pipeline.ScoredResult) {
			rerankCalls++
			if len(in) != 1 || in[0].ID != "shared-document" {
				t.Fatalf("unfiltered rerank input=%+v", in)
			}
			return true, in
		},
	}
	deps := &fakeDeps{collections: []string{"docs"}, hasColls: true, allowedDatasetIDs: []string{}, searchPipelineFn: func(bool) SearchPipeline { return pipe }}
	ctx := WithSearchAccess(context.Background(), SearchAccess{Filter: func(_ context.Context, in []pipeline.ScoredResult) ([]pipeline.ScoredResult, error) {
		out := []pipeline.ScoredResult{}
		for _, r := range in {
			if r.ID == "shared-document" {
				out = append(out, r)
			}
		}
		return out, nil
	}})
	result := ToolSearch(ctx, deps, map[string]any{"search_query": "test", "search_type": "RERANK"})
	if result.IsError || rerankCalls != 1 {
		t.Fatalf("result=%+v calls=%d", result, rerankCalls)
	}
	if strings.Contains(result.Content[0].Text, "denied") {
		t.Fatal("denied source escaped")
	}
}
