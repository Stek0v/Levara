package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/stek0v/levara/pipeline"
)

func TestPreciseTopKBounds(t *testing.T) {
	for _, test := range []struct {
		limit int
		want  int
	}{{0, searchDefaultTopK}, {1, 1}, {20, 20}, {21, 20}} {
		a := parseSearchArgs(map[string]any{"search_type": "PRECISE", "top_k": test.limit})
		if a.topK != test.want {
			t.Errorf("top_k %d: got %d, want %d", test.limit, a.topK, test.want)
		}
	}
}

func TestToolSearchPreciseRefillsAuthorizedPoolBeforeReranking(t *testing.T) {
	const question = "алгоритмы поиска и порядок выдачи"
	queries := []string{"алгоритмы поиска", "порядок выдачи", question}
	var depths []int
	var subqueries []string
	row := func(id, text, room string) pipeline.ScoredResult {
		meta, _ := json.Marshal(map[string]string{"text": text, "room": room})
		return pipeline.ScoredResult{ID: id, Score: 1, Metadata: meta}
	}
	sp := &fakeSearchPipeline{byText: func(_ context.Context, _, q string, depth int) ([]pipeline.ScoredResult, error) {
		depths = append(depths, depth)
		subqueries = append(subqueries, q)
		rows := []pipeline.ScoredResult{row("private", "private", "docs"), row("elsewhere", "elsewhere", "other")}
		if depth == 60 {
			rows = append(rows, row("early", "only in first round", "docs"))
		}
		if q == queries[0] {
			for i := 0; i < 17; i++ {
				id := fmt.Sprintf("doc%d", i)
				rows = append(rows, row(id, id, "docs"))
			}
			rows = append(rows, row("near-duplicate", "doc0", "docs"))
		} else {
			rows = append(rows, row("doc0", "same ID in another subquery", "docs"))
			rows = append(rows, row("doc17", "doc17", "docs"))
			if depth >= 80 {
				rows = append(rows, row("doc18", "doc18", "docs"), row("doc19", "doc19", "docs"))
			}
		}
		return rows, nil
	}}
	deps := &fakeDeps{collections: []string{"docs"}, searchPipelineFn: func(bool) SearchPipeline { return sp }}
	var fenced bool
	ctx := WithSearchAccess(context.Background(), SearchAccess{
		Filter: func(_ context.Context, rows []pipeline.ScoredResult) ([]pipeline.ScoredResult, error) {
			var allowed []pipeline.ScoredResult
			for _, r := range rows {
				if r.ID != "private" {
					allowed = append(allowed, r)
				}
			}
			return allowed, nil
		},
		ReadFence: func(ctx context.Context, run func(context.Context) error) error {
			fenced = true
			defer func() { fenced = false }()
			return run(ctx)
		},
	})
	var sent []string
	calls := 0
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !fenced {
			t.Error("reranker called outside read fence")
		}
		calls++
		var in struct {
			Query     string
			Documents []string
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Query != question {
			t.Errorf("query=%q, err=%v", in.Query, err)
		}
		sent = in.Documents
		var results []map[string]any
		for i := range sent {
			results = append(results, map[string]any{"index": i, "relevance_score": float64(i)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer sidecar.Close()
	t.Setenv("PRECISE_RERANK_ENDPOINT", sidecar.URL)
	body := decodeSearchResp(t, ToolSearch(ctx, deps, map[string]any{"search_type": "PRECISE", "search_query": question, "room": "docs", "top_k": 5}))
	if calls != 1 || body["reranked"] != true || len(body["results"].([]any)) != 5 {
		t.Fatalf("sidecar calls=%d, result=%v", calls, body)
	}
	if !reflect.DeepEqual(depths, []int{60, 60, 60, 80, 80, 80}) || !reflect.DeepEqual(subqueries, append(queries, queries...)) {
		t.Fatalf("depths=%v queries=%v", depths, subqueries)
	}
	var want []string
	for i := 0; i < 20; i++ {
		want = append(want, fmt.Sprintf("doc%d", i))
	}
	if !reflect.DeepEqual(sent, want) {
		t.Fatalf("sent=%v, want=%v", sent, want)
	}
}

func TestPrecisePoolStopsAtBoundAndFailsClosedOnRefill(t *testing.T) {
	for _, fail := range []bool{false, true} {
		var depths []int
		sp := &fakeSearchPipeline{byText: func(_ context.Context, _, _ string, depth int) ([]pipeline.ScoredResult, error) {
			depths = append(depths, depth)
			if depth == 80 && fail {
				return nil, errors.New("embedding unavailable")
			}
			return []pipeline.ScoredResult{scoredRes("one", 1)}, nil
		}}
		pool, err := collectPreciseCandidates(context.Background(), &fakeDeps{}, sp, []string{"test"}, searchArgs{query: "where", searchType: "PRECISE"}, nil)
		if fail {
			if !errors.Is(err, errPreciseVectorRetrieval) || pool != nil || !reflect.DeepEqual(depths, []int{20, 80}) {
				t.Fatalf("pool=%v, err=%v, depths=%v", pool, err, depths)
			}
		} else if err != nil || len(pool) != 1 || !reflect.DeepEqual(depths, []int{20, 80, 160, 320}) {
			t.Fatalf("pool=%v, err=%v, depths=%v", pool, err, depths)
		}
	}
}

func TestPrecisePoolRefillCompetesAcrossCollections(t *testing.T) {
	var calls []string
	sp := &fakeSearchPipeline{byText: func(_ context.Context, coll, _ string, depth int) ([]pipeline.ScoredResult, error) {
		calls = append(calls, fmt.Sprintf("%s/%d", coll, depth))
		rows := []pipeline.ScoredResult{scoredRes("shared", .8)}
		if depth >= 80 {
			for i := 0; i < 19; i++ {
				rows = append(rows, scoredRes(fmt.Sprintf("doc%d", i), .3))
			}
			if coll == "second" {
				rows = append(rows, scoredRes("winner", 1))
			}
		}
		return rows, nil
	}}
	pool, err := collectPreciseCandidates(context.Background(), &fakeDeps{}, sp, []string{"first", "second"}, searchArgs{query: "find item", searchType: "PRECISE"}, nil)
	if err != nil || len(pool) != 20 || pool[0].Collection != "second" || pool[0].ID != "winner" {
		t.Fatalf("global pool=%v, err=%v", pool, err)
	}
	if pool[1].ID != "shared" || pool[2].ID != "shared" || pool[1].Collection == pool[2].Collection {
		t.Fatal("equal IDs from separate collections must retain both origins")
	}
	if !reflect.DeepEqual(calls, []string{"first/20", "second/20", "first/80", "second/80"}) {
		t.Fatalf("calls=%v", calls)
	}
}
