package embed

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/embcontract"
)

func TestCollectionRoutesVerifyProviderAndVectorSpace(t *testing.T) {
	primary := embcontract.FromEnv(GemmaModel, GemmaDimensions, "cosine")
	legacy := embcontract.FromEnv("legacy", GemmaDimensions, "cosine")
	responseModel := legacy.Encoder
	responseDim := legacy.Dim
	var seen embeddingRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&seen); err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": responseModel,
			"data":  []any{map[string]any{"index": 0, "embedding": make([]float32, responseDim)}},
		})
	}))
	defer server.Close()
	config, _ := json.Marshal(map[string]collectionRoute{
		legacy.Encoder: {Endpoint: server.URL, Version: legacy.Fingerprint()},
	})
	base := NewClient("http://primary.invalid", GemmaModel, 4, 1).WithPriorityGate(NewPriorityGate(1)).WithQueryAlias()
	client, err := base.WithCollectionRoutes(string(config), primary)
	if err != nil {
		t.Fatal(err)
	}
	cm, err := store.NewCollectionManager(GemmaDimensions, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cm.Close()
	if err := cm.CreateWithDim("old", legacy.Dim, legacy.Encoder, "cosine"); err != nil {
		t.Fatal(err)
	}
	query, err := client.AsQuery().ForCollection(cm, "old")
	if err != nil {
		t.Fatal(err)
	}
	if query.gate != base.gate || query.httpClient != base.httpClient || query.breaker == base.breaker || query.ContractVersion() != legacy.Fingerprint() {
		t.Fatal("selected route lost transport, limits or encoder identity")
	}
	if _, err := query.EmbedSingle(context.Background(), "поиск"); err != nil || seen.Model != legacy.Encoder || seen.Input[0] != "поиск" {
		t.Fatalf("legacy role and prompt: %+v, %v", seen, err)
	}
	responseModel = GemmaModel
	if _, err := query.EmbedSingle(context.Background(), "поиск"); err == nil {
		t.Fatal("accepted another encoder of the same dimension")
	}
	responseModel, responseDim = legacy.Encoder, 256
	if _, err := query.EmbedSingle(context.Background(), "поиск"); err == nil {
		t.Fatal("accepted the wrong output dimension")
	}
	fresh, err := query.ForCollection(cm, "new")
	if err != nil || fresh.Model() != GemmaModel || fresh.Endpoint() != base.Endpoint() {
		t.Fatalf("new index did not select primary: %v", err)
	}
	for _, changed := range []embcontract.Contract{
		{Encoder: "missing", Dim: GemmaDimensions},
		{Encoder: legacy.Encoder, Dim: legacy.Dim, Pooling: "last"},
	} {
		if _, err := client.ForContract(changed); !errors.Is(err, store.ErrEmbeddingContractMismatch) {
			t.Fatalf("accepted unregistered contract %+v: %v", changed, err)
		}
	}
}
