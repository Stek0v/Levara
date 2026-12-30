package grpc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/embcontract"
	"github.com/stek0v/levara/pkg/embed"
	pb "github.com/stek0v/levara/proto/pb"
)

func TestGRPCCollectionEncoderRoutesWritesAndGraphReads(t *testing.T) {
	var oldCalls, newCalls atomic.Int32
	provider := func(name string, calls *atomic.Int32, vec []float32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Model string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != name {
				t.Errorf("provider %s received %+v: %v", name, body, err)
			}
			calls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"model": name, "data": []any{map[string]any{"index": 0, "embedding": vec}}})
		}))
	}
	old := provider("legacy", &oldCalls, []float32{0, 1})
	defer old.Close()
	fresh := provider("primary", &newCalls, []float32{1, 0})
	defer fresh.Close()
	legacy := embcontract.FromEnv("legacy", 2, "cosine")
	primary := embcontract.FromEnv("primary", 2, "cosine")
	routes, _ := json.Marshal(map[string]any{"legacy": map[string]any{"endpoint": old.URL, "version": legacy.Fingerprint()}})
	client, err := embed.NewClient(fresh.URL, "primary", 8, 1).WithCollectionRoutes(string(routes), primary)
	if err != nil {
		t.Fatal(err)
	}
	cm, err := store.NewCollectionManager(2, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cm.Close()
	cm.SetDefaultEmbeddingContract(primary)
	cm.SetDefaultModel(primary.Encoder)
	if err := cm.CreateWithContract("old", legacy); err != nil {
		t.Fatal(err)
	}
	s := NewService(cm, nil, 2)
	s.SetEmbedDefaults(client, fresh.URL, "primary")
	groups := []*pb.IndexGroup{}
	for _, collection := range []string{"old", "new", "new2"} {
		groups = append(groups, &pb.IndexGroup{Collection: collection, Items: []*pb.IndexItem{{Id: collection, Text: "запрос"}}})
	}
	ctx := context.Background()
	result, err := s.BatchEmbedAndIndex(ctx, &pb.BatchEmbedAndIndexReq{Groups: groups})
	if err != nil || result.TotalIndexed != 3 || len(result.Errors) != 0 || oldCalls.Load() != 1 || newCalls.Load() != 2 {
		t.Fatalf("index=%v err=%v calls=%d/%d", result, err, oldCalls.Load(), newCalls.Load())
	}
	for _, c := range []string{"old", "new"} {
		_, vecs, metas, err := cm.AllRecords(c)
		want := primary
		if c == "old" {
			want = legacy
		}
		if err != nil || len(vecs) != 1 || embcontract.VersionFromMetadata(metas[0]) != want.Fingerprint() || (vecs[0][0] == 0) != (c == "old") {
			t.Fatalf("wrong vector space: %s %v %v %v", c, vecs, metas, err)
		}
	}
	graph, err := s.GraphCompletionSearch(ctx, &pb.GraphCompletionSearchReq{NodeCollections: []string{"old", "new", "new2"}, QueryText: "поиск"})
	if err != nil || graph.VectorResults != 3 || oldCalls.Load() != 2 || newCalls.Load() != 3 {
		t.Fatalf("graph=%v err=%v calls=%d/%d", graph, err, oldCalls.Load(), newCalls.Load())
	}
	denied, err := s.BatchEmbedAndIndex(ctx, &pb.BatchEmbedAndIndexReq{Groups: groups[:1], EmbedEndpoint: fresh.URL, EmbedModel: "primary"})
	if err != nil || len(denied.Errors) == 0 || denied.TotalIndexed != 0 || oldCalls.Load() != 2 || newCalls.Load() != 3 {
		t.Fatalf("conflicting override reached a provider: %v %v", denied, err)
	}
}
