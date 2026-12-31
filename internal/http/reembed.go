// reembed.go — Re-embedding migration endpoint.
// Reads all records from source collection, re-embeds with new model, writes to target.
package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/stek0v/levara/pkg/embcontract"
	"github.com/stek0v/levara/pkg/embed"
)

type reembedRequest struct {
	SourceCollection string `json:"source_collection"`
	TargetCollection string `json:"target_collection"`
	TargetModel      string `json:"target_model"`
	TargetEndpoint   string `json:"target_endpoint"` // optional, defaults to server embed endpoint
	TargetDim        int    `json:"target_dim"`      // optional, auto-detect from first embed
	TargetTokenizer  string `json:"target_tokenizer"`
	TargetPooling    string `json:"target_pooling"`
	TargetNormalize  string `json:"target_normalization"`
	TargetMetric     string `json:"target_metric"`
	BatchSize        int    `json:"batch_size"`
	DeleteSource     bool   `json:"delete_source"`
}

type reembedStatus struct {
	mu               sync.Mutex `json:"-"`
	RunID            string     `json:"run_id"`
	Status           string     `json:"status"` // RUNNING, COMPLETED, FAILED
	SourceCollection string     `json:"source_collection"`
	TargetCollection string     `json:"target_collection"`
	TargetModel      string     `json:"target_model"`
	TotalRecords     int        `json:"total_records"`
	Processed        int        `json:"processed"`
	Failed           int        `json:"failed"`
	ElapsedMs        int64      `json:"elapsed_ms"`
	Message          string     `json:"message"`
}

// reembedStatusSnapshot is a lock-free copy of reembedStatus suitable for
// JSON serialization. Decoupling it from the live status prevents the
// copylocks warning that firing from copying reembedStatus (which holds a
// sync.Mutex).
type reembedStatusSnapshot struct {
	RunID            string `json:"run_id"`
	Status           string `json:"status"`
	SourceCollection string `json:"source_collection"`
	TargetCollection string `json:"target_collection"`
	TargetModel      string `json:"target_model"`
	TotalRecords     int    `json:"total_records"`
	Processed        int    `json:"processed"`
	Failed           int    `json:"failed"`
	ElapsedMs        int64  `json:"elapsed_ms"`
	Message          string `json:"message"`
}

// snapshot returns a copy of the status safe for JSON serialization.
func (s *reembedStatus) snapshot() reembedStatusSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return reembedStatusSnapshot{
		RunID:            s.RunID,
		Status:           s.Status,
		SourceCollection: s.SourceCollection,
		TargetCollection: s.TargetCollection,
		TargetModel:      s.TargetModel,
		TotalRecords:     s.TotalRecords,
		Processed:        s.Processed,
		Failed:           s.Failed,
		ElapsedMs:        s.ElapsedMs,
		Message:          s.Message,
	}
}

var reembedRuns sync.Map

func RegisterReembedAPI(app fiber.Router, cfg APIConfig) {
	app.Post("/reembed", GlobalResourceAdminOnly(cfg), reembedHandler(cfg))
	app.Get("/reembed/:runId/status", GlobalResourceAdminOnly(cfg), reembedStatusHandler())
}

func migrationEncoder(cfg APIConfig, req reembedRequest) (*embed.Client, error) {
	base := cognifyEmbedClient(cfg)
	model, endpoint := req.TargetModel, req.TargetEndpoint
	if model == "" {
		model = cfg.EmbedModel
	}
	if !base.RoutingEnabled() {
		if endpoint == "" {
			endpoint = cfg.EmbedEndpoint
		}
		if endpoint == "" || model == "" {
			return nil, fmt.Errorf("target_model and embedding endpoint required")
		}
		if base != nil && endpoint == base.Endpoint() && model == base.Model() {
			return base.WithBatchSize(req.BatchSize), nil
		}
		return embed.NewClient(endpoint, model, req.BatchSize, 3), nil
	}

	selected, err := base.ForCollection(cfg.Collections, req.TargetCollection)
	if err != nil {
		return nil, err
	}
	if req.TargetModel != "" && req.TargetModel != selected.Model() {
		if cfg.Collections.Has(req.TargetCollection) {
			return nil, fmt.Errorf("target_model conflicts with existing target collection")
		}
		selected = nil
		// A new target can explicitly use another registered space, including
		// the space of the source. Its persisted contract carries its tokenizer.
		for _, meta := range cfg.Collections.ListWithMeta() {
			if meta.EmbeddingModel == model && meta.EmbeddingContract != nil {
				if client, err := base.ForContract(*meta.EmbeddingContract); err == nil {
					selected = client
					break
				}
			}
		}
		if selected == nil && req.TargetDim > 0 {
			explicit := embcontract.Contract{Encoder: model, Dim: req.TargetDim, Tokenizer: req.TargetTokenizer,
				Pooling: req.TargetPooling, Normalization: req.TargetNormalize, Metric: req.TargetMetric}
			selected, _ = base.ForContract(explicit)
		}
		if selected == nil {
			if endpoint == "" {
				return nil, fmt.Errorf("target model %q requires a matching route or an explicit target_endpoint", model)
			}
			return embed.NewClient(endpoint, model, req.BatchSize, 3), nil
		}
	}
	contract := selected.Contract()
	if (endpoint != "" && strings.TrimRight(endpoint, "/") != strings.TrimRight(selected.Endpoint(), "/")) ||
		(req.TargetDim > 0 && req.TargetDim != contract.Dim) || (req.TargetTokenizer != "" && req.TargetTokenizer != contract.Tokenizer) ||
		(req.TargetPooling != "" && !strings.EqualFold(req.TargetPooling, contract.Pooling)) ||
		(req.TargetNormalize != "" && !strings.EqualFold(req.TargetNormalize, contract.Normalization)) ||
		(req.TargetMetric != "" && !strings.EqualFold(req.TargetMetric, contract.Metric)) {
		return nil, fmt.Errorf("explicit target settings conflict with registered encoder %q", selected.Model())
	}
	return selected.WithBatchSize(req.BatchSize), nil
}

func reembedHandler(cfg APIConfig) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var req reembedRequest
		if err := c.BodyParser(&req); err != nil {
			return c.Status(400).JSON(fiber.Map{"detail": "invalid request"})
		}
		if req.SourceCollection == "" || req.TargetCollection == "" {
			return c.Status(400).JSON(fiber.Map{"detail": "source_collection and target_collection required"})
		}
		if req.SourceCollection == req.TargetCollection {
			return c.Status(400).JSON(fiber.Map{"detail": "source and target must be different"})
		}
		if cfg.Collections == nil {
			return c.Status(503).JSON(fiber.Map{"detail": "collections not configured"})
		}
		if !cfg.Collections.Has(req.SourceCollection) {
			return c.Status(404).JSON(fiber.Map{"detail": fmt.Sprintf("source collection %q not found", req.SourceCollection)})
		}

		if req.BatchSize <= 0 {
			req.BatchSize = 50
		}
		embedClient, err := migrationEncoder(cfg, req)
		if err != nil {
			return c.Status(400).JSON(fiber.Map{"detail": err.Error()})
		}
		model := embedClient.Model()

		runID := uuid.New().String()
		status := &reembedStatus{
			RunID:            runID,
			Status:           "RUNNING",
			SourceCollection: req.SourceCollection,
			TargetCollection: req.TargetCollection,
			TargetModel:      model,
		}
		reembedRuns.Store(runID, status)

		cfg.startJob(func(ctx context.Context) {
			start := time.Now()

			// 1. Read all records from source
			ids, _, metas, err := cfg.Collections.AllRecords(req.SourceCollection)
			if err != nil {
				status.mu.Lock()
				status.Status = "FAILED"
				status.Message = fmt.Sprintf("read source: %v", err)
				status.mu.Unlock()
				return
			}
			status.mu.Lock()
			status.TotalRecords = len(ids)
			status.mu.Unlock()
			if len(ids) == 0 {
				status.mu.Lock()
				status.Status = "COMPLETED"
				status.Message = "source collection is empty — nothing to re-embed"
				status.mu.Unlock()
				return
			}
			log.Printf("[reembed] %s → %s: %d records, model=%s", req.SourceCollection, req.TargetCollection, len(ids), model)

			// 2. Extract text from metadata for re-embedding.
			// mem0 wraps payload as JSON-string of base64({"value":"…", …}). Without
			// unwrapping, the shared envelope header dominates mean-pool embeddings
			// (potion-code-16M) and distinct records collapse to near-identical vectors.
			texts := make([]string, len(ids))
			for i, meta := range metas {
				if v, ok := unwrapMem0Envelope(meta); ok {
					texts[i] = v
					continue
				}
				var m map[string]any
				if json.Unmarshal(meta, &m) == nil {
					for _, key := range []string{"text", "name", "description", "content"} {
						if v, ok := m[key].(string); ok && v != "" {
							texts[i] = v
							break
						}
					}
				}
				if texts[i] == "" {
					texts[i] = string(meta)
				}
			}

			// Auto-detect dimension from first batch
			targetDim := req.TargetDim
			if targetDim <= 0 {
				testVecs, err := embedClient.EmbedTexts(ctx, texts[:min(1, len(texts))])
				if err != nil || len(testVecs) == 0 {
					status.mu.Lock()
					status.Status = "FAILED"
					status.Message = fmt.Sprintf("detect dim: %v", err)
					status.mu.Unlock()
					return
				}
				targetDim = len(testVecs[0])
				log.Printf("[reembed] auto-detected dim=%d for model %s", targetDim, model)
			}

			// 4. Create target collection with correct dim
			metric := req.TargetMetric
			if metric == "" {
				metric = "cosine"
			}
			targetContract := embcontract.Contract{
				Encoder:       model,
				Tokenizer:     req.TargetTokenizer,
				Pooling:       req.TargetPooling,
				Normalization: req.TargetNormalize,
				Dim:           targetDim,
				Metric:        metric,
			}.Normalized()
			if embedClient.RoutingEnabled() {
				targetContract = embedClient.Contract()
				if targetDim != targetContract.Dim {
					status.mu.Lock()
					status.Status, status.Message = "FAILED", "provider dimension differs from target contract"
					status.mu.Unlock()
					return
				}
			}
			if err := cfg.Collections.CreateWithContract(req.TargetCollection, targetContract); err != nil {
				status.mu.Lock()
				status.Status, status.Message = "FAILED", err.Error()
				status.mu.Unlock()
				return
			}

			// 5. Process in batches
			for i := 0; i < len(texts); i += req.BatchSize {
				end := i + req.BatchSize
				if end > len(texts) {
					end = len(texts)
				}

				batchTexts := texts[i:end]
				batchIDs := ids[i:end]
				batchMetas := metas[i:end]

				vecs, err := embedClient.EmbedTexts(ctx, batchTexts)
				if err == nil && len(vecs) != len(batchIDs) {
					err = fmt.Errorf("received %d vectors for %d records", len(vecs), len(batchIDs))
				}
				if err != nil {
					log.Printf("[reembed] batch %d-%d embed error: %v", i, end, err)
					status.mu.Lock()
					status.Failed += len(batchTexts)
					status.mu.Unlock()
					continue
				}

				for j, vec := range vecs {
					if j < len(batchIDs) {
						stampedMeta := embcontract.StampMetadata(json.RawMessage(batchMetas[j]), targetContract)
						status.mu.Lock()
						if err := cfg.Collections.InsertWithVersion(req.TargetCollection, batchIDs[j], vec, stampedMeta, targetContract.Fingerprint()); err != nil {
							status.Failed++
						} else {
							status.Processed++
						}
						status.mu.Unlock()
					}
				}

				status.mu.Lock()
				status.ElapsedMs = time.Since(start).Milliseconds()
				log.Printf("[reembed] progress: %d/%d (failed: %d)", status.Processed, status.TotalRecords, status.Failed)
				status.mu.Unlock()
			}

			// 6. Delete source if requested
			status.mu.Lock()
			failed := status.Failed
			status.mu.Unlock()
			if req.DeleteSource && failed == 0 {
				if err := cfg.Collections.Drop(req.SourceCollection); err != nil {
					log.Printf("[reembed] WARNING: drop source %s failed: %v", req.SourceCollection, err)
					status.mu.Lock()
					status.Message += fmt.Sprintf(" (warning: drop source failed: %v)", err)
					status.mu.Unlock()
				} else {
					log.Printf("[reembed] deleted source collection %s", req.SourceCollection)
				}
			}

			status.mu.Lock()
			if status.Failed > 0 {
				status.Status = "FAILED"
			} else {
				status.Status = "COMPLETED"
			}
			status.ElapsedMs = time.Since(start).Milliseconds()
			status.Message = fmt.Sprintf("re-embedded %d/%d records (dim %d→%d, model=%s) in %dms",
				status.Processed, status.TotalRecords,
				cfg.Collections.Dim(req.SourceCollection), targetDim, model, status.ElapsedMs)
			log.Printf("[reembed] %s", status.Message)
			status.mu.Unlock()
		})

		return c.JSON(fiber.Map{
			"status": "ReembedStarted",
			"run_id": runID,
			"source": req.SourceCollection,
			"target": req.TargetCollection,
			"model":  model,
		})
	}
}

func reembedStatusHandler() fiber.Handler {
	return func(c *fiber.Ctx) error {
		runID := c.Params("runId")
		if val, ok := reembedRuns.Load(runID); ok {
			s := val.(*reembedStatus)
			snap := s.snapshot()
			return c.JSON(&snap)
		}
		return c.Status(404).JSON(fiber.Map{"detail": "run not found"})
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// unwrapMem0Envelope returns the inner "value" field when meta is the
// mem0 envelope shape: JSON-string-literal of base64 of
// {"collection":"","key":"…","memory_id":"…","type":"…","value":"…"}.
// Returns ok=false for any non-matching shape so the caller falls back
// to the previous extraction path.
func unwrapMem0Envelope(meta []byte) (string, bool) {
	var b64 string
	if err := json.Unmarshal(meta, &b64); err != nil {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", false
	}
	var env struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Value == "" {
		return "", false
	}
	return env.Value, true
}
