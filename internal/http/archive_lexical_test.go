package http

import (
	"testing"

	"github.com/stek0v/levara/pkg/bm25"
)

func TestStaleArchiveLexicalAcrossSearchEntrypoints(t *testing.T) {
	env := newSearchTestEnv(t)
	env.cfg.BM25Indexes = bm25.NewIndexRegistry()
	idx := env.cfg.BM25Indexes.GetOrCreate("archive", nil)
	if err := env.cm.Create("archive"); err != nil {
		t.Fatal(err)
	}
	idx.Add("legacy", "word text", `{"text":"word text"}`)
	idx.Add("missing", "word", `{"text":"word","archive_chunk":{"parent_id":"missing","field":"text","part":0,"parts":1,"start_byte":0,"end_byte":4}}`)
	env.start()
	for _, mode := range []string{"CHUNKS_LEXICAL", "HYBRID"} {
		status, reply := env.postSearch(map[string]any{"query_text": "word", "collection": "archive", "query_type": mode, "top_k": 1, "include_debug": true, "rerank": false})
		items, _ := reply["items"].([]any)
		if status != 200 || len(items) != 1 || items[0].(map[string]any)["id"] != "legacy" {
			t.Fatalf("%s returned %d %+v", mode, status, reply)
		}
	}
	deps := &mcpHandler{cfg: env.cfg}
	mcpHits, err := deps.LexicalSearch("archive", "word", 1)
	if err != nil || len(mcpHits) != 1 || mcpHits[0].ID != "legacy" {
		t.Fatalf("MCP %+v %v", mcpHits, err)
	}
	workspaceHits, err := (workspaceSearchDeps{deps}).LexicalSearch("archive", "word", 1)
	if err != nil || len(workspaceHits) != 1 || workspaceHits[0].ID != "legacy" {
		t.Fatalf("workspace %+v %v", workspaceHits, err)
	}
}
