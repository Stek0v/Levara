package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stek0v/levara/pkg/consolidate"
	"github.com/stek0v/levara/pkg/mcp"
)

func TestMCPDecisionGateConfig(t *testing.T) {
	deps := NewMCPDeps(APIConfig{}).(mcp.DecisionDeps)
	if g, _ := deps.ConsolidationGate(); g != nil {
		t.Fatal("enabled without endpoint")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/judge" || r.Method != "POST" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"answers":{"q":{"noul":0.25}}}`))
	}))
	defer srv.Close()
	deps = NewMCPDeps(APIConfig{DecisionsEndpoint: srv.URL}).(mcp.DecisionDeps)
	g, _ := deps.ConsolidationGate()
	if g == nil {
		t.Fatal("disabled with endpoint")
	}
	p, err := g.Supersedes(context.Background(), consolidate.MemoryRecord{Value: "old"}, consolidate.MemoryRecord{Value: "new"})
	if err != nil || p != 0.25 {
		t.Fatalf("score %v, error %v", p, err)
	}
}
