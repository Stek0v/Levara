package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/embcontract"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/orchestrator"
)

func TestCollectionRoutesForIngestSyncAndReembed(t *testing.T) {
	provider := func(name string, vec []float32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Model string
				Input []string
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Model != name {
				t.Errorf("provider %s received %v: %v", name, in, err)
			}
			var data []map[string]any
			for i := range in.Input {
				data = append(data, map[string]any{"index": i, "embedding": vec})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": name, "data": data})
		}))
	}
	old := provider("legacy", []float32{0, 1})
	defer old.Close()
	newModel := provider("primary", []float32{1, 0})
	defer newModel.Close()
	primary := embcontract.FromEnv("primary", 2, "cosine")
	legacy := embcontract.FromEnv("legacy", 2, "cosine")
	routes, _ := json.Marshal(map[string]any{"legacy": map[string]any{"version": legacy.Fingerprint(), "endpoint": old.URL}})
	client, err := embed.NewClient(newModel.URL, primary.Encoder, 16, 1).WithCollectionRoutes(string(routes), primary)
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
	if err := cm.CreateWithContract("docs", legacy); err != nil {
		t.Fatal(err)
	}
	cfg := APIConfig{EmbedEndpoint: newModel.URL, EmbedModel: "primary", EmbedClient: client, Collections: cm, StoragePath: t.TempDir()}
	out, status := startSyncCollectionImport(cfg, syncCollectionExport{Collection: "docs", SourceModel: "foreign",
		Records: []syncCollectionRecord{{ID: "imported", Text: "данные из внешнего индекса", Metadata: json.RawMessage(`{"text":"данные"}`)}}})
	if status != 200 {
		t.Fatalf("sync returned %d: %v", status, out)
	}
	for stop := time.Now().Add(5 * time.Second); ; {
		progress, _ := syncImportRuns.Load(out["run_id"].(string))
		if progress.Status != "RUNNING" {
			if progress.Status != "COMPLETED" || progress.Processed != 1 {
				t.Fatalf("sync failed: %+v", progress)
			}
			break
		}
		if time.Now().After(stop) {
			t.Fatal("sync timed out")
		}
		time.Sleep(time.Millisecond)
	}

	text := strings.Repeat("В одном индексе продолжаются записи прежней моделью. В другом используется новая модель. ", 8)
	runCfg := orchestrator.Config{EmbedClient: client, EmbedEndpoint: newModel.URL, EmbedModel: primary.Encoder,
		Collections: cm, Collection: "docs", SkipGraph: true, ParentChild: true, ChildMaxChars: 100, ParentMaxChars: 250}
	if err := orchestrator.Run(context.Background(), []string{text}, runCfg, make(chan orchestrator.Progress, 100)); err != nil {
		t.Fatal(err)
	}

	check := func(collection string, contract embcontract.Contract, minRecords int) {
		t.Helper()
		ids, vecs, metas, err := cm.AllRecords(collection)
		if err != nil || len(ids) < minRecords {
			t.Fatalf("%s records=%v error=%v", collection, ids, err)
		}
		for i := range ids {
			if embcontract.VersionFromMetadata(metas[i]) != contract.Fingerprint() || (vecs[i][0] == 0) != (contract.Encoder == "legacy") {
				t.Fatalf("%s/%s wrong embedding: %v %s", collection, ids[i], vecs[i], metas[i])
			}
		}
	}
	check("docs", legacy, 2)
	check("docs_child", primary, 1)

	app := newReembedApp(t, cfg)
	for _, target := range []struct {
		name  string
		model embcontract.Contract
	}{{"migrated", primary}, {"explicit-old", legacy}} {
		code, result := reembedPost(t, app, reembedRequest{SourceCollection: "docs", TargetCollection: target.name, TargetModel: target.model.Encoder})
		if code != 200 {
			t.Fatalf("reembed %s status=%d: %v", target.name, code, result)
		}
		for stop := time.Now().Add(5 * time.Second); ; {
			job, _ := reembedRuns.Load(result["run_id"].(string))
			p := job.(*reembedStatus).snapshot()
			if p.Status != "RUNNING" {
				if p.Status != "COMPLETED" || p.Processed != p.TotalRecords || p.Processed < 2 {
					t.Fatalf("reembed %s: %+v", target.name, p)
				}
				break
			}
			if time.Now().After(stop) {
				t.Fatal("reembed timed out")
			}
			time.Sleep(time.Millisecond)
		}
		check(target.name, target.model, 2)
	}
	migration := embeddingMigrationRequest{SourceCollection: "docs", TargetCollection: "shadow", TargetModel: primary.Encoder}
	if err := validateEmbeddingMigrationRequest(cfg, &migration); err != nil {
		t.Fatal(err)
	}
	job := newEmbeddingMigrationRun(migration, embeddingMigrationStoreDir(cfg))
	runEmbeddingMigration(context.Background(), cfg, job, nil)
	if status := job.snapshot(); status.Status != "COMPLETED" || status.Processed < 2 {
		t.Fatalf("managed migration: %+v", status)
	}
	check("shadow", primary, 2)
	report, err := runEmbeddingShadowRead(context.Background(), cfg, embeddingShadowReadRequest{
		SourceCollection: "docs", ShadowCollection: "shadow", Queries: []string{"поиск"}, TopK: 2,
	})
	if err != nil || len(report.Rows) != 1 || report.Rows[0].SourceEmpty || report.Rows[0].ShadowEmpty {
		t.Fatalf("shadow comparison: %+v %v", report, err)
	}

	code, _ := reembedPost(t, app, reembedRequest{SourceCollection: "migrated", TargetCollection: "docs", TargetModel: "primary"})
	if code != 400 {
		t.Fatalf("relabeling populated target returned %d", code)
	}
	check("docs", legacy, 2)
}
