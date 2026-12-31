// mcp.go — legacy Model Context Protocol (MCP) Streamable HTTP server.
// Implements the session-based 2025-03-26 transport for existing clients.
//
// Transport: Streamable HTTP (preferred)
//
//	POST /mcp — JSON-RPC requests + notifications
//	GET  /mcp — SSE stream for server-initiated messages
//	DELETE /mcp — terminate session
//
// Session management via Mcp-Session-Id header.
package http

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/stek0v/levara/internal/metrics"
	"github.com/stek0v/levara/pipeline"
	accesspkg "github.com/stek0v/levara/pkg/access"
	"github.com/stek0v/levara/pkg/audit"
	"github.com/stek0v/levara/pkg/llm"
	"github.com/stek0v/levara/pkg/mcp"
	"github.com/stek0v/levara/pkg/memoryindex"
	"github.com/stek0v/levara/pkg/orchestrator"
	"github.com/stek0v/levara/pkg/rerank"
	"github.com/stek0v/levara/pkg/router"
	"github.com/stek0v/levara/pkg/runreg"
	"github.com/stek0v/levara/pkg/storage"
	"github.com/stek0v/levara/pkg/workspace"
)

// F-4 wave 1b: the canonical type definitions live in pkg/mcp now. Local
// names below are type aliases that preserve every existing call-site inside
// this package unchanged while the handler migration continues in later
// waves. When the handler itself moves to pkg/mcp the aliases can be dropped.
type (
	jsonRPCRequest  = mcp.JSONRPCRequest
	jsonRPCResponse = mcp.JSONRPCResponse
	rpcError        = mcp.RPCError
	mcpContent      = mcp.Content
	mcpToolResult   = mcp.ToolResult
)

const mcpUserIDKey = mcp.UserIDKey
const mcpAPIKeyPermissionsKey mcp.ContextKey = "mcp_api_key_permissions"
const mcpTraceIDKey mcp.ContextKey = "mcp_trace_id"

// configuredMCPToolDescriptors lives in mcp_toolset.go: it applies the
// effective-toolset resolution (explicit env > personal profile > full).

// RegisterMCPAPI registers both MCP transport eras.
// POST /mcp — JSON-RPC requests + notifications
// GET  /mcp — SSE stream for server-initiated messages
// DELETE /mcp — terminate session
// POST /mcp/2026-07-28 — stateless current Streamable HTTP transport
func RegisterMCPAPI(app fiber.Router, cfg APIConfig) {
	store := mcp.NewSessionStore()
	store.OnCountChange = func(n int) {
		metrics.MCPSessionsActive.Set(float64(n))
	}
	handler := &mcpHandler{
		cfg:      cfg,
		sessions: store,
	}
	if q := cfg.MemoryIndexOutbox; cfg.DB != nil && q != nil && (q.IndexDuty > 0 || q.Paused && q.RearmRunning) {
		var err error
		handler.memorySave, err = mcp.PrepareMemorySave(handler)
		if err != nil {
			log.Printf("personal save statements unavailable, using direct SQL: %v", err)
		}
	}
	app.Post("/mcp", handler.handleRPC)
	app.Get("/mcp", handler.handleSSEStream)
	app.Delete("/mcp", handler.handleDeleteSession)
	app.Post(latestMCPPath, handler.handleLatestRPC)
	app.Get(latestMCPPath, methodNotAllowed)
	app.Delete(latestMCPPath, methodNotAllowed)
	cfg.startJob(handler.sessionCleanupLoop)
}

func methodNotAllowed(c *fiber.Ctx) error { return c.SendStatus(fiber.StatusMethodNotAllowed) }

// NewMCPDeps builds a server-scoped mcp.Deps from an APIConfig, independent of
// any HTTP/SSE session. Used by background workers (e.g. the consolidation
// janitor) that must call MCP tool adapters outside a request lifecycle.
func NewMCPDeps(cfg APIConfig) mcp.Deps {
	return &mcpHandler{cfg: cfg, sessions: mcp.NewSessionStore()}
}

// mcpSession is a type alias for the canonical mcp.Session — all session
// state and lifecycle now lives in pkg/mcp (F-4 wave 2). See pkg/mcp/session.go.
type mcpSession = mcp.Session

type mcpHandler struct {
	memorySave *mcp.MemorySaveStatements
	cfg        APIConfig
	sessions   *mcp.SessionStore
}

// DB implements mcp.Deps: exposes the shared *sql.DB to tool functions
// that have migrated into pkg/mcp. May return nil when no PostgresDSN
// is configured.
func (h *mcpHandler) DB() *sql.DB                           { return h.cfg.DB }
func (h *mcpHandler) MemoryIndexOutbox() *memoryindex.Store { return h.cfg.MemoryIndexOutbox }

// Q implements mcp.Deps: forwards to the package-level Q() so tools in
// pkg/mcp stay agnostic of internal/http's sqlcompat state.
func (h *mcpHandler) Q(query string) string { return Q(query) }

// HasCollections implements mcp.Deps: true iff a vector-collection
// manager is configured on this handler's APIConfig.
func (h *mcpHandler) HasCollections() bool { return h.cfg.Collections != nil }

// ListCollections implements mcp.Deps: returns the registered
// collection names, or nil if no manager is configured.
// FetchStatus implements mcp.Deps: returns the /status payload as JSON.
func (h *mcpHandler) FetchStatus(ctx context.Context) string {
	status := buildStatus(ctx, h.cfg)
	raw, err := json.Marshal(status)
	if err != nil {
		return ""
	}
	return string(raw)
}

func (h *mcpHandler) ListCollections() []string {
	if h.cfg.Collections == nil {
		return nil
	}
	return h.cfg.Collections.List()
}

// StoragePath implements mcp.Deps: returns the on-disk directory for
// ingested files. Empty string is returned as-is; the tool layer
// applies the legacy "data/uploads" default.
func (h *mcpHandler) StorageBackend() storage.Storage { return h.cfg.FileStorage }

func (h *mcpHandler) MetadataActor(ctx context.Context) accesspkg.MetadataActor {
	e, _ := ctx.Value(searchEgressKey{}).(searchEgress)
	actor := e.actor
	if actor.UserID == "" {
		actor = workspaceActorFromMCP(ctx)
	}
	return accesspkg.MetadataActor{Actor: actor, TrustedLocal: !h.cfg.RequireAuth && e.kind == "", Credential: accesspkg.MetadataCredential{Kind: e.kind, KeyID: e.keyID, SessionID: e.sessionID, Epoch: e.epoch, IssuedAt: e.issuedAt, ExpiresAt: e.expiresAt}}
}
func (h *mcpHandler) StoragePath() string { return h.cfg.StoragePath }

func (h *mcpHandler) PortableEvidenceURI(uri string) string {
	if h.cfg.PersonalEvidence != nil {
		return h.cfg.PersonalEvidence(uri)
	}
	return uri
}

// VerifyArtifact checks access and digest under the same SQL fence. A receipt
// can attest matching accessible bytes, never the truth of the candidate text.
func (h *mcpHandler) VerifyArtifact(ctx context.Context, evidenceURI, expectedDigest string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	expected := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(expectedDigest)), "sha256:")
	if len(expected) != 64 {
		return fmt.Errorf("artifact digest must be a full SHA-256 value")
	}
	uri := h.PortableEvidenceURI(strings.TrimSpace(evidenceURI))
	localRoot, relative, projectDirectory := "", "", ""
	switch {
	case strings.HasPrefix(uri, "file://"):
		file := strings.TrimPrefix(uri, "file://")
		for _, root := range []string{h.cfg.WorkspacePath, h.cfg.StoragePath} {
			if root == "" {
				continue
			}
			absRoot, err := filepath.Abs(root)
			if err != nil {
				return err
			}
			absFile, err := filepath.Abs(file)
			if err != nil {
				return err
			}
			rel, inside := rawPathRelative(absRoot, absFile)
			if !inside {
				canonical, err := filepath.EvalSymlinks(absRoot)
				if err != nil {
					continue
				}
				rel, inside = rawPathRelative(canonical, absFile)
			}
			if !inside {
				continue
			}
			localRoot, relative = root, filepath.ToSlash(rel)
			if root == h.cfg.WorkspacePath {
				parts := strings.Split(relative, "/")
				if len(parts) < 4 || parts[0] != "projects" {
					return fmt.Errorf("artifact is not a workspace source")
				}
				projectDirectory = parts[1]
			}
			break
		}
		if localRoot == "" {
			return fmt.Errorf("artifact path is outside configured roots")
		}
	case strings.HasPrefix(uri, storageURIPrefix):
		if h.cfg.FileStorage == nil {
			return fmt.Errorf("artifact object storage is not configured")
		}
	default:
		return fmt.Errorf("unsupported artifact URI scheme")
	}
	actor := h.MetadataActor(ctx)
	if !actor.TrustedLocal {
		if h.cfg.DB == nil || actor.UserID == "" {
			return accesspkg.ErrDocumentForbidden
		}
		p, locked := mcp.ArtifactReadPolicy(ctx)
		if !locked {
			var release func()
			var err error
			p, release, err = documentSQLPolicy(h.cfg).BeginReadFence(ctx, GetDBProvider() == DBSQLite)
			if err != nil {
				return err
			}
			defer release()
		} else if p.DB != h.cfg.DB {
			return accesspkg.ErrDocumentForbidden
		}
		c := actor.Credential
		if err := p.RecheckCredential(ctx, actor.UserID, c.Kind, c.KeyID, actor.APIKeyPermissions, c.SessionID, c.Epoch, c.IssuedAt, c.ExpiresAt); err != nil {
			return err
		}
		var allowed bool
		var err error
		if projectDirectory != "" {
			allowed, err = p.AuthorizeWorkspaceDirectory(ctx, actor.Actor, projectDirectory)
		} else {
			allowed, err = p.AuthorizeArtifactLocation(ctx, actor.Actor, uri)
		}
		if err != nil {
			return err
		}
		if !allowed {
			return accesspkg.ErrDocumentForbidden
		}
	}
	if projectDirectory != "" {
		_, err := mcp.RetainArtifactGuard(ctx, localRoot+"\x00"+projectDirectory, func() (func(), error) {
			return workspace.LockProject(ctx, localRoot, projectDirectory)
		})
		if err != nil {
			return err
		}
	}
	var data []byte
	var err error
	if localRoot != "" {
		data, err = readConfinedArtifact(ctx, localRoot, relative)
	} else {
		r, loadErr := h.cfg.FileStorage.Load(ctx, strings.TrimPrefix(uri, storageURIPrefix))
		if loadErr != nil {
			if r != nil {
				_ = r.Close()
			}
			return loadErr
		}
		if r == nil {
			return fmt.Errorf("artifact storage returned no reader")
		}
		hash := sha256.New()
		n, readErr := io.Copy(hash, io.LimitReader(r, (64<<20)+1))
		closeErr := r.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if n > 64<<20 {
			return fmt.Errorf("artifact exceeds 64 MiB limit")
		}
		if fmt.Sprintf("%x", hash.Sum(nil)) != expected {
			return fmt.Errorf("artifact digest mismatch")
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("load artifact: %w", err)
	}
	actual := fmt.Sprintf("%x", sha256.Sum256(data))
	if actual != expected {
		return fmt.Errorf("artifact digest mismatch")
	}
	return nil
}

// CollectionExists implements mcp.Deps: true iff a collection with
// the given name is registered in the CollectionManager. Always false
// when no manager is configured.
func (h *mcpHandler) CollectionExists(name string) bool {
	return h.cfg.Collections != nil && h.cfg.Collections.Has(name)
}

// EmbedAvailable implements mcp.Deps: true iff both the embed service
// URL and the CollectionManager are configured. Memory tools gate
// their vector-index path on this check.

// Embed implements mcp.Deps: single-text embedding via the configured
// embed service. Batch + concurrency are 1 since MCP tool calls drive
// one vector at a time.
//
// Nil-guard: callers are supposed to check EmbedAvailable() first, but a
// misconfigured APIConfig (e.g. EmbedEndpoint set without wiring
// EmbedClient in main) would otherwise nil-panic here. Fail closed with
// an error so the tool layer can surface a proper failure instead.

// EmbedBatch implements mcp.Deps: reuses the shared embedding client for
// a multi-text call. Used by tool_codify to embed entity descriptions in
// one round-trip instead of constructing a fresh client per invocation.

// CollectionInsert implements mcp.Deps: forwards to the shared
// CollectionManager. Callers are expected to have guarded on
// EmbedAvailable(); we still return an error rather than panicking
// to keep the surface honest.
func (h *mcpHandler) CollectionInsert(collection, id string, vec []float32, meta any) error {
	if h.cfg.Collections == nil {
		return fmt.Errorf("collections not configured")
	}
	return h.cfg.Collections.Insert(collection, id, vec, meta)
}

// CollectionInsertDeferredHook lets source-fenced publication release SQL locks
// before migration callbacks reacquire SQL or invoke an embedding provider.
func (h *mcpHandler) CollectionInsertDeferredHook(collection, id string, vec []float32, meta any) (func(), error) {
	if h.cfg.Collections == nil {
		return nil, fmt.Errorf("collections not configured")
	}
	return h.cfg.Collections.InsertDeferredHook(collection, id, vec, meta)
}

// CollectionDelete implements mcp.Deps: tombstones a record by id in the
// given collection (same path as reconcile_memory's orphan-vector cleanup).
// Used by delete_memory to drop a memory's vector sidecar entry so it stops
// surfacing in recall. Returns an error only when collections are
// unconfigured — a missing id resolves to a no-op inside the manager.
func (h *mcpHandler) CollectionDelete(collection, id string) error {
	if h.cfg.Collections == nil {
		return fmt.Errorf("collections not configured")
	}
	return h.cfg.Collections.Delete(collection, id)
}

// CollectionHasRecord implements mcp.Deps: synchronous by-id membership
// check (CollectionManager.HasRecord). Reflects the write the moment
// CollectionInsert returns, so the memory write path can verify the
// vector actually landed without racing the async HNSW indexer.
func (h *mcpHandler) CollectionHasRecord(collection, id string) bool {
	if h.cfg.Collections == nil {
		return false
	}
	return h.cfg.Collections.HasRecord(collection, id)
}

// CollectionSearch implements mcp.Deps: forwards to the shared
// CollectionManager and adapts the internal VectroRecord type to
// pkg/mcp.SearchResult so tool bodies don't need to import
// internal/store.
func (h *mcpHandler) CollectionSearch(collection string, query []float32, topK int) ([]mcp.SearchResult, error) {
	return h.CollectionSearchWithVersion(collection, query, topK, "")
}

func (h *mcpHandler) CollectionSearchWithVersion(collection string, query []float32, topK int, version string) ([]mcp.SearchResult, error) {
	if h.cfg.Collections == nil {
		return nil, fmt.Errorf("collections not configured")
	}
	records, err := h.cfg.Collections.SearchWithVersion(collection, query, topK, version)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.SearchResult, 0, len(records))
	for _, r := range records {
		out = append(out, mcp.SearchResult{
			ID:    r.ID,
			Score: r.Score,
			Data:  []byte(r.Data),
		})
	}
	return out, nil
}

// Runs implements mcp.Deps: returns the shared pipeline-run registry.
// Configured in cmd/server/main.go; a single *runreg.Registry is handed
// to both RegisterAPI and RegisterMCPAPI so MCP-initiated runs and
// REST-initiated runs share the same map.
func (h *mcpHandler) Runs() *runreg.Registry { return h.cfg.Runs }

// BaseCognifyConfig implements mcp.Deps: builds an orchestrator.Config
// pre-populated with every deployment-level field the cognify pipeline
// needs. The MCP tool body then overrides per-call fields (Collection,
// DatasetID, Room, Tags, SystemPrompt, SkipGraph, chunking knobs) before
// passing the result to RunPipeline.
// EmbedEndpoint returns the deployment-wide embed URL. Narrow accessor
// added in T6 so tools that only need this single setting don't have to
// materialise the full orchestrator.Config.

// EmbedModel returns the deployment-wide embed model name (T6).

func (h *mcpHandler) BaseCognifyConfig() orchestrator.Config {
	return orchestrator.Config{
		ChunkStrategy:  "merged",
		MinChunkChars:  50,
		MaxChunkChars:  2000,
		LLMEndpoint:    os.Getenv("LLM_ENDPOINT"),
		LLMModel:       os.Getenv("LLM_MODEL"),
		LLMProvider:    h.cfg.LLMProvider,
		BM25Indexes:    h.cfg.BM25Indexes,
		LLMConcurrency: 1,
		EmbedEndpoint:  h.cfg.EmbedEndpoint,
		EmbedModel:     h.cfg.EmbedModel,
		EmbedClient:    h.cfg.EmbedClient, // BL-1: reuse shared TCP pool inside pipeline
		Neo4jURL:       h.cfg.Neo4jCfg.Neo4jURL,
		Neo4jUser:      h.cfg.Neo4jCfg.Neo4jUser,
		Neo4jPassword:  h.cfg.Neo4jCfg.Neo4jPassword,
		Neo4jDatabase:  h.cfg.Neo4jCfg.Neo4jDatabase,
		Collections:    h.cfg.Collections,
		DB:             h.cfg.DB,
		LLMCache:       h.cfg.LLMCache,
	}
}

// PrepareCognify persists the server-assigned immutable source before the MCP
// run is visible. Dataset creation, source bytes and metadata are committed by
// the existing authorized ingest transaction.
func (h *mcpHandler) PrepareCognify(ctx context.Context, texts []string, cfg orchestrator.Config) (orchestrator.Config, error) {
	ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))
	if _, ok := ctx.Value(searchEvidenceKey{}).(*searchEvidence); !ok {
		ctx = context.WithValue(ctx, searchEvidenceKey{}, &searchEvidence{sources: make(map[searchDocumentSource]struct{})})
	}
	if _, ok := ctx.Value(searchEgressKey{}).(searchEgress); !ok {
		ctx = context.WithValue(ctx, searchEgressKey{}, searchEgress{cfg: h.cfg, actor: workspaceActorFromMCP(ctx)})
	}
	datasetID, datasetName := cfg.DatasetID, ""
	if h.cfg.DB != nil {
		var err error
		datasetID, datasetName, err = resolveCognifyDataset(ctx, h.cfg.DB, h.MetadataActor(ctx).UserID, cfg.Collection, cfg.DatasetID)
		if err != nil {
			return cfg, err
		}
	}
	sources, err := ingestCognifySources(ctx, h.cfg, h.MetadataActor(ctx), datasetID, datasetName, cfg.DocumentTitle, texts)
	if err != nil {
		return cfg, err
	}
	if len(sources) != 1 {
		return cfg, accesspkg.ErrDocumentInvalid
	}
	source := sources[0]
	cfg.DatasetID, cfg.DocumentID, cfg.DocumentTitle = source.datasetID, source.documentID, source.title
	cfg.ContentRevision, cfg.SourceRevision, cfg.RawContentHash = source.contentRevision, source.sourceRevision, source.rawContentHash
	return cfg, nil
}

func (h *mcpHandler) ClaimPipelineAttempt(ctx context.Context, datasetID, documentID, collection, attemptID string, sourceRevision int64, rawContentHash string) error {
	return claimPipelineAttempts(ctx, h.cfg.DB, []pipelineAttemptSource{{datasetID: datasetID, dataID: documentID, sourceRevision: sourceRevision, rawContentHash: rawContentHash}}, collection, attemptID)
}

// OntologyPromptSuffix implements mcp.Deps: forwards to the package-level
// helper in ontologies.go. Empty string when the collection has no
// ontology configured — tool code concatenates unconditionally.
func (h *mcpHandler) OntologyPromptSuffix(collection string) string {
	return GetOntologyPromptSuffix(collection)
}

// PersistPipelineStatus implements mcp.Deps: forwards to the package-level
// helper in api.go so REST and MCP share the same skip-if-done logic.
// DB may be nil — the helper no-ops in that case.
func (h *mcpHandler) PersistPipelineStatus(datasetID, documentID, collection, status string, sourceRevision int64, rawContentHash string, chunks, entities, edges int, elapsedMs int64, attemptID string) error {
	return persistPipelineStatus(h.cfg.DB, datasetID, documentID, collection, status, sourceRevision, rawContentHash, chunks, entities, edges, elapsedMs, attemptID)
}

func (h *mcpHandler) PipelineFinalizesStatus() bool { return true }

// LogHeartbeat implements mcp.Deps: forwards to the handler's own
// heartbeat logger (in mcp_doctor.go). Defined on *mcpHandler to reach
// the DB through cfg.
//
// The "memory_index_divergence" event type is the SQL↔vector consistency
// signal emitted by the memory write path (pkg/mcp stays free of an
// internal/metrics import — this is the seam). We mirror it to Prometheus
// here so the divergence is both queryable (heartbeats table) and alertable.
func (h *mcpHandler) LogHeartbeat(eventType string, payload any) {
	if eventType == "memory_index_divergence" {
		reason := "unknown"
		if m, ok := payload.(map[string]any); ok {
			if r, ok := m["reason"].(string); ok && r != "" {
				reason = r
			}
		}
		metrics.MemoryIndexDivergence.WithLabelValues(reason).Inc()
	}
	h.logHeartbeat(eventType, payload)
}

// RunPipeline implements mcp.Deps: production wiring simply delegates to
// orchestrator.Run. The seam exists so tests in pkg/mcp can exercise the
// cognify goroutine's post-run bookkeeping without spinning up the real
// LLM + embed stack.
func (h *mcpHandler) RunPipeline(ctx context.Context, texts []string, cfg orchestrator.Config, progress chan<- orchestrator.Progress) error {
	ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))
	if _, ok := ctx.Value(searchEvidenceKey{}).(*searchEvidence); !ok {
		ctx = context.WithValue(ctx, searchEvidenceKey{}, &searchEvidence{sources: make(map[searchDocumentSource]struct{})})
	}
	if _, ok := ctx.Value(searchEgressKey{}).(searchEgress); !ok {
		ctx = context.WithValue(ctx, searchEgressKey{}, searchEgress{cfg: h.cfg, actor: workspaceActorFromMCP(ctx)})
	}
	if h.cfg.DB != nil && cfg.DocumentID != "" {
		source := cognifySource{datasetID: cfg.DatasetID, documentID: cfg.DocumentID, contentRevision: cfg.ContentRevision, sourceRevision: cfg.SourceRevision, rawContentHash: cfg.RawContentHash, title: cfg.DocumentTitle, texts: texts}
		return runCognifySources(ctx, []cognifySource{source}, h.cfg, cfg, progress)
	}
	return orchestrator.Run(ctx, texts, cfg, progress)
}

// searchPipelineAdapter wraps the concrete *pipeline.SearchPipeline
// plus its optional *rerank.Client into the mcp.SearchPipeline seam.
// Production NewSearchPipeline returns one of these; tests bypass it.
type searchPipelineAdapter struct {
	sp           *pipeline.SearchPipeline
	rerankClient *rerank.Client
	rerankCfg    pipeline.ApplyRerankConfig
}

func (a *searchPipelineAdapter) SearchByText(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
	return a.sp.SearchByText(ctx, coll, query, topK)
}

func (a *searchPipelineAdapter) SearchByTextParentChild(ctx context.Context, coll, query string, topK int) ([]pipeline.ScoredResult, error) {
	return a.sp.SearchByTextParentChild(ctx, coll, query, topK)
}

func (a *searchPipelineAdapter) SearchByTextMultiQuery(ctx context.Context, coll, query string, topK int, provider llm.Provider, model string, n int) ([]pipeline.ScoredResult, error) {
	return a.sp.SearchByTextMultiQuery(ctx, coll, query, topK, provider, model, n)
}

func (a *searchPipelineAdapter) ApplyRerank(ctx context.Context, query string, in []pipeline.ScoredResult, topK int) (bool, []pipeline.ScoredResult) {
	var reranked bool
	var out []pipeline.ScoredResult
	if err := withSearchReadFence(ctx, func(fenced context.Context) error {
		reranked, out = pipeline.ApplyRerankToScored(fenced, a.rerankCfg, a.rerankClient, query, in, topK)
		return nil
	}); err != nil {
		return false, nil
	}
	return reranked, out
}

func (a *searchPipelineAdapter) RerankEnabled() bool {
	return a.rerankClient != nil && a.rerankClient.Enabled()
}

// NewSearchPipeline implements mcp.Deps: builds embed + rerank clients
// and the *pipeline.SearchPipeline, wraps them in the adapter. Returns
// nil when the embed service or collection manager is unconfigured —
// tool code treats nil as "no results (embedding service not
// configured)".
func (h *mcpHandler) NewSearchPipeline(doRerank bool) mcp.SearchPipeline {
	// EmbedClient nil-check as well as endpoint — misconfigured APIConfig
	// (endpoint set but client forgotten in main wiring) should return nil
	// rather than yield a pipeline that'll nil-panic on first .SearchByText.
	if h.cfg.EmbedEndpoint == "" || h.cfg.Collections == nil || h.cfg.EmbedClient == nil {
		return nil
	}
	embedClient := h.cfg.EmbedClient
	var rerankClient *rerank.Client
	if doRerank {
		rerankClient = rerank.NewClient(h.cfg.RerankEndpoint, h.cfg.RerankModel, 0, h.cfg.RerankTimeoutMs)
	}
	sp := pipeline.NewSearchPipeline(embedClient, h.cfg.Collections, rerankClient).WithResultFilter(func(ctx context.Context, results []pipeline.ScoredResult) ([]pipeline.ScoredResult, error) {
		if _, ok := ctx.Value(searchActorKey{}).(accesspkg.Actor); !ok {
			ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))
		}
		return filterMCPDocumentResults(ctx, h.cfg, results)
	})
	return &searchPipelineAdapter{
		sp:           sp,
		rerankClient: rerankClient,
		rerankCfg: pipeline.ApplyRerankConfig{
			BudgetMs:          h.cfg.RerankBudgetMs,
			ScoreGapThreshold: h.cfg.RerankScoreGapThreshold,
		},
	}
}

// LLMProvider implements mcp.Deps: forwards the cfg field for the
// multi-query search branch. Nil is acceptable — callers gate on it.
func (h *mcpHandler) LLMProvider() llm.Provider { return h.cfg.LLMProvider }

// LLMModel implements mcp.Deps: returns the active LLM model name
// from the environment (matching REST's cognify). Empty when unset.
func (h *mcpHandler) LLMModel() string { return os.Getenv("LLM_MODEL") }

// SearchCapabilities implements mcp.Deps: forwards to the package-level
// capabilitiesFromConfig helper in api.go. Potentially issues a DB
// query to detect communities; kept as a separate method so tool code
// can cache the result when it uses it multiple times.
func (h *mcpHandler) SearchCapabilities(collection string) router.Capabilities {
	caps := capabilitiesFromConfig(h.cfg, collection)
	// Match NewSearchPipeline: a configured endpoint alone cannot execute vectors.
	caps.HasEmbedding = caps.HasEmbedding && h.cfg.EmbedClient != nil
	return caps
}

// AllowedDatasetIDs implements mcp.Deps: resolves the caller's dataset/project
// scopes from the per-call MCP context. Nil means no filtering, matching REST.
func (h *mcpHandler) AllowedDatasetIDs(ctx context.Context) []string {
	userID, _ := ctx.Value(mcpUserIDKey).(string)
	return GetAllowedDatasetIDs(h.cfg.DB, ctx, userID)
}

// ListLexicalCollections implements mcp.Deps: returns collections with a BM25
// index, independent of whether the vector CollectionManager is configured.
func (h *mcpHandler) ListLexicalCollections() []string {
	return h.cfg.BM25Indexes.Names()
}

// LexicalSearch implements mcp.Deps: forwards to the shared BM25 index map.
func (h *mcpHandler) LexicalSearch(collection, query string, topK int) ([]mcp.LexicalResult, error) {
	return h.lexicalHits(collection, query, topK, false)
}

type workspaceSearchDeps struct{ *mcpHandler }

func (w workspaceSearchDeps) LexicalSearch(collection, query string, topK int) ([]mcp.LexicalResult, error) {
	return w.lexicalHits(collection, query, topK, true)
}

func (h *mcpHandler) lexicalHits(collection, query string, topK int, russian bool) ([]mcp.LexicalResult, error) {
	if h.cfg.BM25Indexes == nil {
		return nil, nil
	}
	idx := h.cfg.BM25Indexes.Get(collection)
	if idx == nil {
		return nil, nil
	}
	if err := idx.Ready(); err != nil {
		return nil, fmt.Errorf("BM25 index unavailable")
	}
	results := idx.SearchCurrent(collection, query, topK, russian, h.cfg.Collections)
	out := make([]mcp.LexicalResult, 0, len(results))
	for _, r := range results {
		out = append(out, mcp.LexicalResult{
			ID:       r.ID,
			Score:    r.Score,
			Metadata: []byte(r.Metadata),
		})
	}
	return out, nil
}

// DoSync implements mcp.Deps: orchestrates a bidirectional sync operation
// with a remote Levara instance, wrapping all the internal/http sync helpers
// (SyncManifestFromRemote, SyncPull, syncPush, syncPullCollections,
// syncPushCollections) so pkg/mcp doesn't need to know about APIConfig or
// *store.CollectionManager. Added in F-4 wave 3q for toolSync.
func (h *mcpHandler) DoSync(ctx context.Context, remoteURL, direction string, types []string, since string, collections []string) (map[string]any, map[string]any, error) {
	if err := authorizeSync(ctx, h.cfg); err != nil {
		return nil, nil, err
	}
	if permissions, _ := ctx.Value(mcpAPIKeyPermissionsKey).(string); permissions != "" && !accesspkg.APIKeyAllows(permissions, accesspkg.ActionWrite) {
		return nil, nil, fmt.Errorf("sync requires write permission")
	}
	if direction != "pull" && direction != "push" {
		return nil, nil, fmt.Errorf("direction must be pull or push")
	}
	if err := validateSyncRemote(h.cfg, remoteURL); err != nil {
		return nil, nil, err
	}
	selectedTypes, selectedCollections, selectorErr := mcp.ValidateSyncSelectors(types, collections)
	if selectorErr != nil {
		return nil, nil, selectorErr
	}
	types, collections = selectedTypes, selectedCollections
	rawManifest, err := syncManifestFromRemoteContext(ctx, remoteURL, h.cfg.SyncToken)
	if err != nil {
		return nil, nil, err
	}
	// Convert *syncManifest to map[string]any by round-tripping through JSON
	// so the tool body stays type-clean (no internal/http types in pkg/mcp).
	var manifest map[string]any
	if rawManifest != nil {
		if b, err := json.Marshal(rawManifest); err == nil {
			json.Unmarshal(b, &manifest)
		}
	}

	// Version skew check (warn-and-continue): a binary mismatch between the
	// two instances can mean incompatible schema/protocol. We don't block the
	// sync — only surface a warning so the operator can investigate.
	var versionWarning string
	if rawManifest != nil && rawManifest.Version != "" && h.cfg.Version != "" &&
		rawManifest.Version != h.cfg.Version {
		versionWarning = fmt.Sprintf("Levara version mismatch: local=%s remote=%s — proceeding with sync",
			h.cfg.Version, rawManifest.Version)
		log.Printf("[sync] %s", versionWarning)
	}

	var result map[string]any
	if direction == "pull" {
		result = syncPullContext(ctx, h.cfg, remoteURL, types, since)
		if containsType(types, "collections") && len(collections) > 0 {
			result["collections_sync"] = syncPullCollectionsContext(ctx, h.cfg, remoteURL, collections)
		}
	} else {
		result = syncPush(ctx, h.cfg, remoteURL, types, since)
		if containsType(types, "collections") && len(collections) > 0 {
			result["collections_sync"] = syncPushCollections(ctx, h.cfg, remoteURL, collections)
		}
	}
	if versionWarning != "" {
		if result == nil {
			result = map[string]any{}
		}
		result["version_warning"] = versionWarning
	}
	result["status"] = syncResultStatus(result)
	result["direction"] = direction
	return result, manifest, nil
}

// CollectionMeta implements mcp.Deps: returns observable metadata for the
// named collection without exposing the internal/store.CollectionMeta pointer
// to pkg/mcp. Returns zero CollectionInfo when the collection manager is nil
// or the collection doesn't exist. Added in F-4 wave 3o for
// toolGetProjectContext and toolCheckDrift.
func (h *mcpHandler) CollectionMeta(name string) mcp.CollectionInfo {
	if h.cfg.Collections == nil {
		return mcp.CollectionInfo{}
	}
	m := h.cfg.Collections.GetMeta(name)
	if m == nil {
		return mcp.CollectionInfo{}
	}
	return mcp.CollectionInfo{
		Name:         m.Name,
		Records:      m.RecordCount,
		Dim:          m.EmbeddingDim,
		Metric:       m.DistanceMetric,
		EmbedModel:   m.EmbeddingModel,
		EmbedVersion: m.EmbeddingVersion,
	}
}

// getOrValidateSession returns the session for the given ID, or nil if invalid.

// authenticateMCPRequest verifies the caller's identity from API key or JWT.

// deleteSession removes a session.
// Error-shape note (L1, 2026-09-03 review): transport failure shapes are
// deliberately heterogeneous for client compatibility — legacy auth
// failures use bare 404 (the Claude Code client treats it as
// "re-initialize"), latest-transport auth failures use bare 404 (same
// semantics, stateless), initialize auth failures use a JSON-RPC
// envelope with 401, and tool-level failures are HTTP 200 results with
// isError=true per the MCP spec. Unifying these would break established
// clients; treat the shapes as part of each transport's contract.
func (h *mcpHandler) handleRPC(c *fiber.Ctx) error {
	var req jsonRPCRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(400).JSON(jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32700, Message: "Parse error"},
		})
	}
	ctx, cancel := mcpRequestContext(c, req)
	defer cancel()
	c.SetUserContext(ctx)

	// Notifications (no "id") → 202 Accepted, no body
	if req.ID == nil || string(req.ID) == "null" {
		// Handle known notifications silently
		switch req.Method {
		case "notifications/initialized", "notifications/cancelled":
			// acknowledged
		}
		return c.SendStatus(202)
	}

	// Auth + session gate for non-initialize requests. Authenticate FIRST,
	// unconditionally — a request that omits the session header is no more
	// trusted than one replaying a stale id, so both must clear the same
	// gate (otherwise an anonymous caller under require-auth could reach
	// tools/list and tools/call simply by NOT sending a session id). When
	// auth fails we 404 (client should re-initialize). `ping` is a transport
	// liveness probe and stays unauthenticated like `initialize`.
	//
	// A session-id the store doesn't recognise almost always means the
	// in-memory store was reset (a backend restart) and the client is
	// replaying a now-stale id. Rather than 404 (which the Claude Code MCP
	// client surfaces as a hang mid tool-call), we adopt the replayed id and
	// rebind its owner from the just-verified identity, making restarts
	// transparent.
	sessionID := c.Get("Mcp-Session-Id")
	if req.Method != "initialize" && req.Method != "ping" {
		actor, authErr := h.authenticateMCPRequest(c)
		if authErr != nil {
			return c.SendStatus(mcpAuthFailureStatus(authErr, fiber.StatusNotFound)) // can't establish an owner → client should re-initialize
		}
		if sessionID != "" {
			sess := h.getOrValidateSession(sessionID)
			if sess == nil {
				h.adoptSession(sessionID, actor.UserID)
			} else if got := sess.GetUserID(); got != "" && actor.UserID != got {
				return c.SendStatus(404)
			}
		}
	}

	// Set session header on all responses
	if sessionID != "" {
		c.Set("Mcp-Session-Id", sessionID)
	}

	switch req.Method {
	case "initialize":
		actor, authErr := h.authenticateMCPRequest(c)
		if authErr != nil {
			return c.Status(mcpAuthFailureStatus(authErr, fiber.StatusUnauthorized)).JSON(jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32001, Message: authErr.Error()},
			})
		}
		sid := h.createSession(actor.UserID)
		if sess := h.getOrValidateSession(sid); sess != nil {
			var params struct {
				ClientInfo struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"clientInfo"`
			}
			if json.Unmarshal(req.Params, &params) == nil {
				sess.ClientName = params.ClientInfo.Name
				sess.ClientVersion = params.ClientInfo.Version
			}
		}
		c.Set("Mcp-Session-Id", sid)
		return c.JSON(jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": mcp.LegacyProtocolVersion,
				"capabilities": map[string]any{
					"tools":     map[string]any{},
					"resources": map[string]any{"subscribe": false, "listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    "levara",
					"version": "1.0.0",
				},
				"toolset": map[string]any{
					"name":              effectiveMCPToolsetName(),
					"tool_count":        len(configuredMCPToolDescriptors()),
					"contract_revision": mcp.AgentContractVersion,
				},
				"instructions": "Call the `levara_instructions` tool for the versioned agent contract (memory model, when-to-save rules, observability toolkit, anti-patterns). Contract revision: " + mcp.AgentContractVersion + ".",
			},
		})

	case "ping":
		return c.JSON(jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}})

	case "tools/list":
		return c.JSON(jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": withToolGroups(configuredMCPToolDescriptors()),
			},
		})

	case "tools/call":
		return h.handleToolCall(c, req)

	case "resources/list":
		return h.handleResourcesList(c, req)

	case "resources/read":
		return h.handleResourcesRead(c, req)

	default:
		return c.JSON(jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("Method not found: %s", req.Method)},
		})
	}
}

// resolveCollection is a thin shim around mcp.ResolveCollection kept here so
// existing call-sites inside this package don't need to change. The real
// logic lives in pkg/mcp/session.go now (F-4 wave).
func (h *mcpHandler) resolveCollection(sess *mcpSession, args map[string]any, forWrite bool) string {
	return mcp.ResolveCollection(sess, args, forWrite)
}

func (h *mcpHandler) handleToolCall(c *fiber.Ctx, req jsonRPCRequest) error {
	return h.handleToolCallWithSession(c, req, h.getOrValidateSession(c.Get("Mcp-Session-Id")))
}

func (h *mcpHandler) handleToolCallWithSession(c *fiber.Ctx, req jsonRPCRequest, sess *mcpSession) error {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return c.JSON(jsonRPCResponse{
			JSONRPC: "2.0", ID: req.ID,
			Error: &rpcError{Code: -32602, Message: "Invalid params"},
		})
	}

	// Resolve the owner for isolation. Prefer the request's own JWT/API-key —
	// it's authoritative and survives a session-store reset — and fall back to
	// the session binding only when the request carries no identity. This also
	// closes the owner_id='' footgun where a client that dropped its
	// Mcp-Session-Id would otherwise write records with no owner.
	toolCtx := c.UserContext()
	if traceID := firstNonEmpty(c.Get("X-Trace-ID"), c.Get("X-Request-ID")); traceID != "" {
		toolCtx = context.WithValue(toolCtx, mcpTraceIDKey, strings.Clone(traceID))
	}
	actor, authErr := h.authenticateMCPRequest(c)
	if authErr != nil {
		return c.SendStatus(mcpAuthFailureStatus(authErr, fiber.StatusNotFound))
	}
	if actor.UserID == "" && sess != nil && sess.GetUserID() != "" {
		return c.SendStatus(fiber.StatusNotFound)
	}
	actor, authErr = h.resolveMCPActorTenant(c, actor)
	if authErr != nil {
		return c.SendStatus(fiber.StatusNotFound)
	}
	toolCtx = context.WithValue(toolCtx, mcp.TenantIDKey, actor.TenantID)
	if actor.UserID != "" {
		toolCtx = context.WithValue(toolCtx, mcpUserIDKey, actor.UserID)
		if authorization, ok := verifiedMCPAuthorizationFor(c, actor.UserID); ok {
			toolCtx = context.WithValue(toolCtx, verifiedMCPSuperuserKey{}, authorization)
		}
		if actor.APIKeyPermissions != "" {
			toolCtx = context.WithValue(toolCtx, mcpAPIKeyPermissionsKey, actor.APIKeyPermissions)
		}
		// Keep the session's owner in sync so audit/set_context agree with the
		// identity the tool actually ran as.
		if sess != nil && sess.GetUserID() == "" {
			sess.SetUserID(actor.UserID)
		}
	}

	// Preserve verified credential facts for transactional mutations as well as reads.
	toolCtx = searchEgressContext(c, h.cfg, toolCtx)
	credential, _ := toolCtx.Value(searchEgressKey{}).(searchEgress)
	credential.actor = actor
	toolCtx = context.WithValue(toolCtx, searchEgressKey{}, credential)
	if params.Name == "workspace_context" || params.Name == "workspace_access_check" {
		ctx, cancel, err := workspaceRequestContext(toolCtx, h.MetadataActor(toolCtx), timeoutFromEnvMs("SEARCH_REQUEST_TIMEOUT_MS", defaultSearchRequestTimeout))
		if err != nil {
			return c.JSON(jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: workspaceMCPError(err)})
		}
		defer cancel()
		err = withProtectedPolicyResponse(c, h.cfg, ctx, func(ctx context.Context, p accesspkg.SQLPolicy) error {
			ctx = context.WithValue(ctx, searchReadPolicyKey{}, p)
			result := h.executeTool(ctx, sess, params.Name, params.Arguments)
			return c.JSON(jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
		})
		if err != nil {
			return c.JSON(jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: workspaceMCPError(err)})
		}
		return nil
	}
	if params.Name == "search" || params.Name == "workspace_search" || params.Name == "cross_search" || params.Name == "git_search" || params.Name == "query_entity" || params.Name == "wake_up" ||
		params.Name == "list_communities" || params.Name == "codify" || params.Name == "cognify" || params.Name == "analyze_commits" || params.Name == "cognify_status" ||
		params.Name == "ingestion_status" || params.Name == "recent_errors" || params.Name == "recall_chat" || params.Name == "search_chats" || params.Name == "save_chat" || params.Name == "list_data" || params.Name == "add" {
		var cancel context.CancelFunc
		if params.Name == "list_communities" || params.Name == "codify" || params.Name == "workspace_search" {
			var err error
			toolCtx, cancel, err = workspaceRequestContext(toolCtx, h.MetadataActor(toolCtx), timeoutFromEnvMs("SEARCH_REQUEST_TIMEOUT_MS", defaultSearchRequestTimeout))
			if err != nil {
				return c.JSON(jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: workspaceMCPError(err)})
			}
		} else {
			toolCtx, cancel = context.WithTimeout(toolCtx, timeoutFromEnvMs("SEARCH_REQUEST_TIMEOUT_MS", defaultSearchRequestTimeout))
		}
		defer cancel()
		toolCtx = context.WithValue(toolCtx, searchActorKey{}, actor)
		toolCtx = context.WithValue(toolCtx, searchEvidenceKey{}, &searchEvidence{sources: make(map[searchDocumentSource]struct{})})
		toolCtx = searchEgressContext(c, h.cfg, toolCtx)
		e, _ := toolCtx.Value(searchEgressKey{}).(searchEgress)
		e.actor = actor
		e.global = params.Name == "search" && globalSearchGraphAllowed(toolCtx, h.cfg) && actor.UserID != ""
		toolCtx = context.WithValue(toolCtx, searchEgressKey{}, e)
		result := h.executeTool(toolCtx, sess, params.Name, params.Arguments)
		if err := c.JSON(jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: result}); err != nil {
			return err
		}
		if result.IsError {
			return nil
		}
		if err := sendProtectedResponseWithFence(c, toolCtx); err != nil {
			return c.JSON(jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: mcpToolResult{Content: []mcpContent{{Type: "text", Text: "search access revoked or unavailable"}}, IsError: true}})
		}
		return nil
	}
	result := h.executeTool(toolCtx, sess, params.Name, params.Arguments)
	if err := c.JSON(jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: result}); err != nil {
		return err
	}
	if !result.IsError && (params.Name == "workspace_read" || params.Name == "workspace_manifest" || params.Name == "workspace_log" || params.Name == "workspace_context_artifacts" || params.Name == "workspace_ops_status" || params.Name == "workspace_conflicts" || params.Name == "workspace_watch_status" || params.Name == "workspace_audit_log" || params.Name == "workspace_index_jobs" || params.Name == "workspace_run_get") {
		projectID, _ := params.Arguments["project_id"].(string)
		if err := sendWorkspaceProtectedResponse(c, h.cfg, toolCtx, h.MetadataActor(toolCtx), projectID); err != nil {
			return c.JSON(jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: workspaceMCPError(err)})
		}
	}
	return nil
}

func (h *mcpHandler) executeTool(ctx context.Context, sess *mcpSession, name string, args map[string]any) mcpToolResult {
	toolStart := time.Now()
	var result mcpToolResult
	actor := workspaceActorFromMCP(ctx)
	toolset, _ := EffectiveMCPToolsetName()
	if !mcp.ToolAllowedForMode(toolset, name) {
		result = mcpToolResult{Content: []mcpContent{{Type: "text", Text: "method not found in active MCP toolset"}}, IsError: true}
	} else if !accesspkg.APIKeyAllows(actor.APIKeyPermissions, mcpToolAction(name)) {
		result = mcpToolResult{Content: []mcpContent{{Type: "text", Text: "API key permissions denied"}}, IsError: true}
	} else {
		result = h.executeToolInner(ctx, sess, name, args)
	}
	h.auditWorkspaceTool(ctx, name, args, result)
	h.updateMemoryBehaviorSession(sess, name, result)
	duration := time.Since(toolStart)
	metrics.MCPToolDuration.WithLabelValues(name).Observe(duration.Seconds())
	status := "ok"
	if result.IsError {
		status = "error"
	}
	metrics.MCPToolRequests.WithLabelValues(name, status).Inc()
	h.recordMCPAudit(ctx, sess, name, args, result, duration)
	return result
}

func mcpToolAction(name string) string {
	switch name {
	case "search", "workspace_access_check", "workspace_context", "workspace_audit_log",
		"workspace_ops_status", "workspace_context_artifacts", "workspace_conflicts",
		"workspace_search", "workspace_read", "workspace_index_jobs", "workspace_watch_status",
		"workspace_run_get", "workspace_log", "workspace_manifest", "check_drift", "list_data",
		"cognify_status", "list_communities", "recall_memory", "list_memories", "wake_up",
		"query_entity", "diary_read", "recall_chat", "search_chats", "get_project_context",
		"cross_search", "get_feedback_stats", "doctor", "levara_instructions", "runtime_stats",
		"ingestion_status", "recent_errors", "sync_status", "git_search", "task_bootstrap", "task_validate":
		return accesspkg.ActionRead
	default:
		return accesspkg.ActionWrite
	}
}

// recordMCPAudit emits the per-call audit entry (P3.3) plus the
// outcome-labelled Prometheus counters. Both the JSONL writer and the
// new metrics live behind APIConfig so they can be disabled in tests
// without changing call-sites.
func (h *mcpHandler) recordMCPAudit(ctx context.Context, sess *mcpSession, name string, args map[string]any, result mcpToolResult, duration time.Duration) {
	outcome := classifyOutcome(result)
	agentID, _ := ctx.Value(mcpUserIDKey).(string)
	sessionID := ""
	if sess != nil {
		if agentID == "" {
			agentID = sess.GetUserID()
		}
		sessionID = sess.ID
	}
	if agentID == "" {
		if userID, _ := ctx.Value(mcpUserIDKey).(string); userID != "" {
			agentID = userID
		}
	}
	agentBucket := "unknown"
	if h.cfg.MCPAgentBucket != nil {
		h.cfg.MCPAgentBucket.Observe(agentID)
		agentBucket = h.cfg.MCPAgentBucket.Label(agentID)
	}

	resultSize := resultPayloadSize(result)
	metrics.MCPToolCalls.WithLabelValues(name, agentBucket, string(outcome)).Inc()
	metrics.MCPToolLatencyMS.WithLabelValues(name, string(outcome)).Observe(float64(duration.Milliseconds()))
	metrics.MCPToolResultBytes.WithLabelValues(name).Observe(float64(resultSize))

	if h.cfg.MCPAudit == nil {
		return
	}
	entry := audit.Entry{
		TS:            time.Now().UTC().Format(time.RFC3339Nano),
		SessionID:     sessionID,
		AgentID:       agentID,
		Tool:          name,
		Args:          audit.SanitizeArgs(args),
		LatencyMS:     duration.Milliseconds(),
		Outcome:       outcome,
		ResultSize:    resultSize,
		ResponseBytes: resultSize,
		Toolset:       effectiveMCPToolsetName(),
	}
	scope := verifiedAuditScope(ctx)
	entry.TenantID, entry.ScopeVerified = scope.TenantID, scope.Verified
	if requestJSON, err := json.Marshal(args); err == nil {
		entry.RequestBytes = len(requestJSON)
	}
	if sess != nil {
		entry.ClientName = sess.ClientName
		entry.ClientVersion = sess.ClientVersion
		entry.Collection = mcp.ResolveCollection(sess, args, false)
	}
	if entry.Collection == "" {
		entry.Collection, _ = args["collection"].(string)
	}
	entry.ResultCount = auditResultCount(result)
	entry.ZeroResult = isRetrievalTool(name) && entry.ResultCount == 0 && outcome == audit.OutcomeOK
	entry.BlindSave, entry.RepeatSave = memoryBehaviorFlags(result)
	entry.TraceID, _ = ctx.Value(mcpTraceIDKey).(string)
	if outcome != audit.OutcomeOK && len(result.Content) > 0 {
		entry.ErrorMessage = truncateAuditField(result.Content[0].Text)
	}
	h.cfg.MCPAudit.Log(entry)
}

func isRetrievalTool(name string) bool {
	switch name {
	case "search", "recall_memory", "cross_search", "workspace_search", "query_entity", "git_search", "search_chats":
		return true
	default:
		return false
	}
}

func auditResultCount(result mcpToolResult) int {
	if len(result.Content) == 0 || result.Content[0].Text == "" {
		return 0
	}
	var payload any
	if json.Unmarshal([]byte(result.Content[0].Text), &payload) != nil {
		return 0
	}
	switch value := payload.(type) {
	case []any:
		return len(value)
	case map[string]any:
		for _, key := range []string{"results", "memories", "entities", "hits", "items", "rows"} {
			if rows, ok := value[key].([]any); ok {
				return len(rows)
			}
		}
	}
	return 0
}

func (h *mcpHandler) executeToolInner(ctx context.Context, sess *mcpSession, name string, args map[string]any) mcpToolResult {

	// Inject session default collection into args if not explicitly set (for collection-aware tools)
	switch name {
	case "cognify", "add", "save_chat":
		if _, ok := args["collection"]; !ok || args["collection"] == "" {
			args["collection"] = h.resolveCollection(sess, args, true)
		}
	case "save_memory", "recall_memory", "chat_distill", "memory_garden", "memory_markdown_digest", "memory_scaffold_block", "list_memories", "memory_commit_preview",
		"wake_up", "pin_memory", "unpin_memory",
		"diary_write", "diary_read", "consolidate", "supersede_memory", "task_open":
		// Memory tools: only inject session default, NOT "default" fallback.
		// Empty collection → global _memories (backward compatible with Pi data).
		if _, ok := args["collection"]; !ok || args["collection"] == "" {
			if dc := sess.GetDefaultCollection(); sess != nil && dc != "" {
				args["collection"] = dc
			}
			// else: leave empty → _memories (global, no suffix)
		}
	case "search", "recall_chat", "search_chats", "get_project_context":
		if _, ok := args["collection"]; !ok || args["collection"] == "" {
			if resolved := h.resolveCollection(sess, args, false); resolved != "" {
				args["collection"] = resolved
			}
		}
	}

	switch name {
	case "cognify":
		return h.toolCognify(ctx, args)
	case "search":
		return h.toolSearch(ctx, args)
	case "workspace_access_check":
		return h.toolWorkspaceAccessCheck(ctx, args)
	case "workspace_context":
		return h.toolWorkspaceContext(ctx, args)
	case "workspace_audit_log":
		return h.toolWorkspaceAuditLog(ctx, args)
	case "workspace_ops_status":
		return h.toolWorkspaceOpsStatus(ctx, args)
	case "workspace_context_artifacts":
		return h.toolWorkspaceContextArtifacts(ctx, args)
	case "workspace_reindex_artifacts":
		return h.toolWorkspaceReindexArtifacts(ctx, args)
	case "workspace_conflicts":
		return h.toolWorkspaceConflicts(ctx, args)
	case "workspace_search":
		return h.toolWorkspaceSearch(ctx, args)
	case "workspace_index":
		return h.toolWorkspaceIndex(ctx, args)
	case "workspace_read":
		return h.toolWorkspaceRead(ctx, args)
	case "workspace_write":
		return h.toolWorkspaceWrite(ctx, args)
	case "workspace_reindex_paths":
		return h.toolWorkspaceReindex(ctx, args)
	case "workspace_reconcile":
		return h.toolWorkspaceReconcile(ctx, args)
	case "workspace_index_jobs":
		return h.toolWorkspaceIndexJobs(ctx, args)
	case "workspace_enqueue_index_job":
		return h.toolWorkspaceEnqueueIndexJob(ctx, args)
	case "workspace_retry_index_job":
		return h.toolWorkspaceRetryIndexJob(ctx, args)
	case "workspace_watch_status":
		return h.toolWorkspaceWatchStatus(ctx, args)
	case "workspace_run_start":
		return h.toolWorkspaceRunStart(ctx, args)
	case "workspace_run_get":
		return h.toolWorkspaceRunGet(ctx, args)
	case "workspace_commit":
		return h.toolWorkspaceCommit(ctx, args)
	case "workspace_log":
		return h.toolWorkspaceLog(ctx, args)
	case "workspace_revert":
		return h.toolWorkspaceRevert(ctx, args)
	case "workspace_delete":
		return h.toolWorkspaceDelete(ctx, args)
	case "workspace_gc":
		return h.toolWorkspaceGC(ctx, args)
	case "workspace_manifest":
		return h.toolWorkspaceManifest(ctx, args)
	case "list_data":
		return h.toolListData(ctx, args)
	case "delete":
		return h.toolDelete(ctx, args)
	case "prune":
		return h.toolPrune(ctx)
	case "cognify_status":
		return h.toolCognifyStatus(ctx, args)
	case "list_communities":
		return h.toolListCommunities(ctx, args)
	case "check_drift":
		return h.toolCheckDrift(ctx, args)
	case "prune_graph":
		return h.toolPruneGraph(ctx, args)
	case "add":
		return h.toolAdd(ctx, args)
	case "analyze_commits":
		return h.toolAnalyzeCommits(ctx, args)
	case "git_search":
		return h.toolGitSearch(ctx, args)
	case "save_memory":
		return h.toolSaveMemory(ctx, sess, args)
	case "recall_memory":
		return h.toolRecallMemory(ctx, args)
	case "memory_garden":
		return mcp.ToolMemoryGarden(ctx, h, args)
	case "memory_markdown_digest":
		return mcp.ToolMemoryMarkdownDigest(ctx, h, args)
	case "memory_scaffold_block":
		return mcp.ToolMemoryScaffoldBlock(ctx, h, args)
	case "list_memories":
		return h.toolListMemories(ctx, args)
	case "consolidate":
		return h.toolConsolidateAsync(ctx, args)
	case "consolidation_status":
		return h.toolConsolidationStatus(ctx, args)
	case "consolidation_revert":
		return h.toolConsolidationRevert(ctx, args)
	case "save_chat":
		return h.toolSaveChat(ctx, args)
	case "recall_chat":
		return h.toolRecallChat(ctx, args)
	case "search_chats":
		return h.toolSearchChats(ctx, args)
	case "chat_distill":
		return mcp.ToolChatDistill(ctx, h, args)
	case "levara_status":
		return mcp.ToolLeveraStatus(ctx, h, args)
	case "get_project_context":
		return h.toolGetProjectContext(ctx, args)
	case "set_context":
		return h.toolSetContext(sess, args)
	case "cross_search":
		return h.toolCrossSearch(ctx, args)
	case "sync":
		return h.toolSync(ctx, args)
	case "add_feedback":
		return h.toolAddFeedback(ctx, args)
	case "get_feedback_stats":
		return h.toolGetFeedbackStats(ctx, args)
	case "codify":
		return h.toolCodify(ctx, args)
	case "wake_up":
		return h.toolWakeUp(ctx, args)
	case "pin_memory":
		return h.toolPinMemory(ctx, args)
	case "unpin_memory":
		return h.toolUnpinMemory(ctx, args)
	case "delete_memory":
		return h.toolDeleteMemory(ctx, args)
	case "supersede_memory":
		return mcp.ToolSupersedeMemory(ctx, h, args)
	case "memory_commit_preview":
		return mcp.ToolMemoryCommitPreview(ctx, h, args)
	case "memory_commit_apply":
		return mcp.ToolMemoryCommitApply(ctx, h, args)
	case "task_open":
		return mcp.ToolTaskOpen(ctx, h, args)
	case "task_bootstrap":
		return mcp.ToolTaskBootstrap(ctx, h, args)
	case "task_plan":
		return mcp.ToolTaskPlan(ctx, h, args)
	case "task_step":
		if err := h.verifyTaskAuthorityAtClaim(args); err != nil {
			return mcp.ToolResult{
				Content: []mcp.Content{{Type: "text", Text: "Error: " + err.Error()}},
				IsError: true,
			}
		}
		return mcp.ToolTaskStep(ctx, h, args)
	case "task_checkpoint":
		return mcp.ToolTaskCheckpoint(ctx, h, args)
	case "task_receipt":
		return mcp.ToolTaskReceipt(ctx, h, args)
	case "task_validate":
		return mcp.ToolTaskValidate(ctx, h, args)
	case "task_complete":
		return mcp.ToolTaskComplete(ctx, h, args)
	case "query_entity":
		return h.toolQueryEntity(ctx, args)
	case "diary_write":
		return h.toolDiaryWrite(ctx, args)
	case "diary_read":
		return h.toolDiaryRead(ctx, args)
	case "doctor":
		return h.toolDoctor(ctx, args)
	case "heartbeat":
		return h.toolHeartbeat(ctx, args)
	case "runtime_stats":
		return h.toolRuntimeStats(ctx, args)
	case "ingestion_status":
		return h.toolIngestionStatus(ctx, args)
	case "recent_errors":
		return h.toolRecentErrors(ctx, args)
	case "reconcile_memory":
		return h.toolReconcileMemory(ctx, args)
	case "memory_index_status":
		return h.toolMemoryIndexStatus(ctx, args)
	case "memory_index_retry":
		return h.toolMemoryIndexRetry(ctx, args)
	case "sync_status":
		return h.toolSyncStatus(ctx, args)
	case "levara_instructions":
		return mcp.ToolLevaraInstructions(ctx, h, args)
	default:
		return mcpToolResult{
			Content: []mcpContent{{Type: "text", Text: fmt.Sprintf("Unknown tool: %s", name)}},
			IsError: true,
		}
	}
}

// toolCognify is a thin shim over mcp.ToolCognify. F-4 wave 3j moved the
// body (argument parsing, pipeline goroutine, post-run bookkeeping) into
// pkg/mcp — *mcpHandler satisfies the enlarged Deps interface via the
// wave-3j forwarders (Runs, BaseCognifyConfig, OntologyPromptSuffix,
// PersistPipelineStatus, LogHeartbeat, RunPipeline) defined above.
func (h *mcpHandler) toolCognify(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolCognify(ctx, h, args)
}

// toolSearch is a thin shim over mcp.ToolSearch. F-4 wave 3k moved the
// body (arg parsing, mode gating, AUTO routing, pipeline dispatch,
// dedup, metadata filter, topK cap, response marshal) into pkg/mcp.
// *mcpHandler satisfies the enlarged Deps interface via the wave-3k
// forwarders (NewSearchPipeline, LLMProvider, LLMModel,
// SearchCapabilities) defined above.
func (h *mcpHandler) toolSearch(ctx context.Context, args map[string]any) mcpToolResult {
	ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))
	if _, ok := ctx.Value(searchEvidenceKey{}).(*searchEvidence); !ok {
		ctx = context.WithValue(ctx, searchEvidenceKey{}, &searchEvidence{sources: make(map[searchDocumentSource]struct{})})
	}
	_, workspaceScoped := ctx.Value(workspaceSearchScopeKey{}).(workspaceSearchTarget)
	var deps mcp.Deps = h
	if workspaceScoped {
		deps = workspaceSearchDeps{h}
	}
	return mcp.ToolSearch(mcp.WithSearchAccess(ctx, mcp.SearchAccess{Filter: func(ctx context.Context, results []pipeline.ScoredResult) ([]pipeline.ScoredResult, error) {
		return filterMCPDocumentResults(ctx, h.cfg, results)
	}, ReadFence: withSearchReadFence, GlobalGraph: globalSearchGraphAllowed(ctx, h.cfg), WorkspaceScoped: workspaceScoped}), deps, args)
}

// toolListData applies live inclusion policy to filtered document metadata and
// dataset-level policy to dataset names, then retains proof for the egress fence.
func (h *mcpHandler) toolListData(ctx context.Context, args map[string]any) mcpToolResult {
	return h.listDocumentMetadata(ctx, args)
}

// toolDelete is a thin shim over mcp.ToolDelete. F-4 wave 3a moved the
// body into pkg/mcp to establish the Deps-interface pattern; this wrapper
// stays until the handler itself migrates.
func (h *mcpHandler) toolDelete(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolDelete(ctx, h, args)
}

// toolPrune is a thin shim over mcp.ToolPrune. F-4 wave 3b moved the
// body into pkg/mcp; the full table list lives in pkg/mcp/deps.go's
// pruneTables.
func (h *mcpHandler) toolPrune(ctx context.Context) mcpToolResult {
	return mcp.ToolPrune(ctx, h)
}

// toolCognifyStatus is a thin shim over mcp.ToolCognifyStatus. F-4 wave 3j.
func (h *mcpHandler) toolCognifyStatus(ctx context.Context, args map[string]any) mcpToolResult {
	id, _ := args["run_id"].(string)
	status, ok := h.cfg.Runs.Load(id)
	if !ok || authorizeRunStatus(ctx, h.cfg, status) != nil {
		return mcpErrorResult("run not found or access denied")
	}
	return mcpJSONResult(status)
}

// toolAdd is a thin shim over mcp.ToolAdd. F-4 wave 3d moved the body
// into pkg/mcp; the ingest + metadata-write orchestration lives there.
func (h *mcpHandler) toolAdd(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolAdd(ctx, h, args)
}

// ── Git Commit Analyzer handlers ──

// toolAnalyzeCommits is a thin shim over mcp.ToolAnalyzeCommits. F-4
// wave 3m moved the body (git.ParseLog + optional cognify pipeline
// goroutine) into pkg/mcp. Reuses Runs/BaseCognifyConfig/LogHeartbeat
// from wave 3j; no new Deps methods.
func (h *mcpHandler) toolAnalyzeCommits(ctx context.Context, args map[string]any) mcpToolResult {
	ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))
	if !globalSearchGraphAllowed(ctx, h.cfg) {
		return mcpErrorResult("server repository access requires instance administrator")
	}
	requireAdminSearchEvidence(ctx)
	return mcp.ToolAnalyzeCommits(ctx, h, args)
}

// toolGitSearch is a thin shim over mcp.ToolGitSearch. F-4 wave 3m.
// Reuses NewSearchPipeline from wave 3k; hardcoded topK=10 against
// the git_commits collection lives in pkg/mcp.
func (h *mcpHandler) toolGitSearch(ctx context.Context, args map[string]any) mcpToolResult {
	ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))
	if !globalSearchGraphAllowed(ctx, h.cfg) {
		return mcpErrorResult("server repository access requires instance administrator")
	}
	requireAdminSearchEvidence(ctx)
	return mcp.ToolGitSearch(ctx, h, args)
}

// ── Project Memory handlers ──

// toolSaveMemory / toolRecallMemory are thin shims over pkg/mcp (F-4 wave 3i).
// First AI-seam tools: vector indexing (save) + semantic recall with SQL
// fallback (recall), both gated on EmbedAvailable() via Deps.
func (h *mcpHandler) toolSaveMemory(ctx context.Context, sess *mcpSession, args map[string]any) mcpToolResult {
	// ponytail: stateless MCP requests cannot carry session history; omit this
	// session-only advisory instead of inventing request state.
	blindSave := sess != nil && !sess.GetMemoryConsulted()
	result := h.writeMemory(ctx, args, h.memorySave.Save)
	repeatSave := result.RepeatSave
	if result.IsError {
		return result
	}
	behavior := map[string]any{}
	if blindSave {
		behavior["warning"] = "save_memory was called before recall/search/list_memories in this MCP session"
		behavior["recommendation"] = "Call recall_memory, search, or list_memories before saving to avoid duplicate or noisy memories."
	}
	if repeatSave {
		behavior["repeat_key"] = true
		if behavior["warning"] == nil {
			behavior["warning"] = "save_memory updated an existing key"
		}
		if behavior["recommendation"] == nil {
			behavior["recommendation"] = "Use recall_memory/list_memories before saving to decide whether to update or create a new key."
		}
	}
	if len(behavior) == 0 {
		return result
	}
	behavior["blind_save"] = blindSave
	behavior["repeat_save"] = repeatSave
	return attachMemoryBehavior(result, behavior)
}

func (h *mcpHandler) toolRecallMemory(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolRecallMemory(ctx, h, args)
}

func attachMemoryBehavior(result mcpToolResult, behavior map[string]any) mcpToolResult {
	payload := map[string]any{}
	if existing, ok := result.StructuredContent.(map[string]any); ok {
		for k, v := range existing {
			payload[k] = v
		}
	} else if len(result.Content) > 0 && result.Content[0].Text != "" {
		_ = json.Unmarshal([]byte(result.Content[0].Text), &payload)
	}
	if len(payload) == 0 {
		payload["ok"] = true
	}
	payload["memory_behavior"] = behavior
	out, _ := json.MarshalIndent(payload, "", "  ")
	result.StructuredContent = payload
	result.Content = []mcpContent{{Type: "text", Text: string(out)}}
	return result
}

func memoryBehaviorFlags(result mcpToolResult) (bool, bool) {
	payload, ok := result.StructuredContent.(map[string]any)
	if !ok {
		return false, false
	}
	behavior, ok := payload["memory_behavior"].(map[string]any)
	if !ok {
		return false, false
	}
	blind, _ := behavior["blind_save"].(bool)
	repeat, _ := behavior["repeat_save"].(bool)
	return blind, repeat
}

func (h *mcpHandler) updateMemoryBehaviorSession(sess *mcpSession, name string, result mcpToolResult) {
	if sess == nil || result.IsError {
		return
	}
	switch name {
	case "recall_memory", "list_memories", "wake_up", "search", "workspace_search", "cross_search":
		sess.SetMemoryConsulted(true)
	}
}

// toolListMemories is a thin shim over mcp.ToolListMemories (F-4 wave 3f).
func (h *mcpHandler) toolListMemories(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolListMemories(ctx, h, args)
}

func (h *mcpHandler) toolConsolidationRevert(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolConsolidationRevert(ctx, h, args)
}

// ── Chat History handlers ──

// Chat uses the same owner, tenant and document provenance checks as HTTP.
func (h *mcpHandler) toolSaveChat(ctx context.Context, args map[string]any) mcpToolResult {
	ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))
	sid, _ := args["session_id"].(string)
	messages, ok := args["messages"].([]any)
	if sid == "" || !ok || len(messages) == 0 || len(messages) > 100 {
		return mcpErrorResult("session_id and 1–100 messages required")
	}
	if h.cfg.DB == nil {
		return mcpErrorResult("session storage unavailable")
	}
	turns := make([]sessionTurn, 0, len(messages))
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			return mcpErrorResult("invalid message")
		}
		role, _ := message["role"].(string)
		text, _ := message["content"].(string)
		if text == "" || (role != "user" && role != "assistant" && role != "system" && role != "tool") {
			return mcpErrorResult("invalid message role or content")
		}
		turn := sessionTurn{}
		if role == "user" {
			turn.Query = text
		} else {
			turn.Response = text
		}
		turns = append(turns, turn)
	}
	for i, turn := range turns {
		if _, err := recordSessionTurn(ctx, h.cfg, sid, turn.Query, turn.Response, "chat", "client"); err != nil {
			result := mcpJSONResult(map[string]any{"ok": false, "saved": i, "error": "session write failed or access denied"})
			result.IsError = true
			return result
		}
	}
	return mcpJSONResult(map[string]any{"ok": true, "saved": len(turns), "message": fmt.Sprintf("Saved %d messages to session %s", len(turns), sid)})
}

func (h *mcpHandler) toolRecallChat(ctx context.Context, args map[string]any) mcpToolResult {
	ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))
	sid, _ := args["session_id"].(string)
	if sid == "" {
		return mcpErrorResult("session_id required")
	}
	turns, err := loadSessionTurns(ctx, h.cfg, sid, 100)
	if err != nil {
		return mcpErrorResult("session unavailable or access denied")
	}
	messages := []any{}
	for i := len(turns) - 1; i >= 0; i-- {
		turn := turns[i]
		if turn.Query != "" {
			messages = append(messages, map[string]any{"role": "user", "content": turn.Query, "created_at": turn.CreatedAt, "source_type": turn.Kind})
		}
		if turn.Response != "" {
			messages = append(messages, map[string]any{"role": "assistant", "content": turn.Response, "created_at": turn.CreatedAt, "source_type": turn.Kind})
		}
	}
	return mcpJSONResult(map[string]any{"session_id": sid, "messages": messages})
}

func (h *mcpHandler) toolSearchChats(ctx context.Context, args map[string]any) mcpToolResult {
	ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))
	query, _ := args["query"].(string)
	if query == "" {
		return mcpErrorResult("query required")
	}
	turns, err := loadSessionTurnsMatching(ctx, h.cfg, "", 20, query)
	if err != nil {
		return mcpErrorResult("session search unavailable or access denied")
	}
	results := []any{}
	for _, turn := range turns {
		results = append(results, map[string]any{"id": turn.ID, "session_id": turn.SessionID, "query": turn.Query, "response": turn.Response, "created_at": turn.CreatedAt, "source_type": turn.Kind, "snippet": firstNonEmpty(turn.Query, turn.Response), "role": "chat", "score": 1.0})
	}
	return mcpJSONResult(map[string]any{"results": results})
}

// ── MCP Resources API ──────────────────────────────────────────────────────

func (h *mcpHandler) resourceCollections() string {
	if h.cfg.Collections == nil {
		return "[]"
	}
	var colls []map[string]any
	for _, name := range h.cfg.Collections.List() {
		meta := h.cfg.Collections.GetMeta(name)
		entry := map[string]any{"name": name}
		if meta != nil {
			entry["record_count"] = meta.RecordCount
			entry["embedding_dim"] = meta.EmbeddingDim
			entry["distance_metric"] = meta.DistanceMetric
		}
		colls = append(colls, entry)
	}
	data, _ := json.Marshal(colls)
	return string(data)
}

func (h *mcpHandler) resourceCollectionDetail(name string) string {
	if h.cfg.Collections == nil {
		return "{}"
	}
	meta := h.cfg.Collections.GetMeta(name)
	if meta == nil {
		return fmt.Sprintf("{\"error\": \"collection '%s' not found\"}", name)
	}
	data, _ := json.Marshal(meta)
	return string(data)
}

func verifiedMCPResourceOwner(c *fiber.Ctx) (string, bool) {
	if identity, ok := c.Locals("verified_api_key").(accesspkg.APIKeyIdentity); ok && identity.UserID != "" {
		return identity.UserID, true
	}
	if payload, ok := c.Locals("verified_jwt").(jwtPayload); ok && payload.Sub != "" {
		return payload.Sub, true
	}
	if principal, ok := c.Locals("verified_external").(ExternalPrincipal); ok && principal.UserID != "" {
		return principal.UserID, true
	}
	return "", false
}

func (h *mcpHandler) resourceMemories(ctx context.Context, ownerID, memType, collName string) string {
	if h.cfg.DB == nil {
		return "[]"
	}
	var rows *sql.Rows
	var err error
	if collName != "" {
		rows, err = h.cfg.DB.QueryContext(ctx,
			Q(`SELECT key, value, type, collection_name, updated_at FROM memories
			 WHERE type = $1 AND collection_name = $2 AND (owner_id=$3 OR owner_id='')
			 AND superseded_by='' AND valid_until IS NULL ORDER BY updated_at DESC LIMIT 50`),
			memType, collName, ownerID)
	} else {
		rows, err = h.cfg.DB.QueryContext(ctx,
			Q(`SELECT key, value, type, collection_name, updated_at FROM memories
			 WHERE type = $1 AND (owner_id=$2 OR owner_id='') AND superseded_by='' AND valid_until IS NULL
			 ORDER BY updated_at DESC LIMIT 50`), memType, ownerID)
	}
	if err != nil {
		return "[]"
	}
	defer rows.Close()

	var items []map[string]string
	for rows.Next() {
		var key, value, typ, coll, updated string
		rows.Scan(&key, &value, &typ, &coll, &updated)
		items = append(items, map[string]string{
			"key": key, "value": value, "type": typ, "collection": coll, "updated_at": updated,
		})
	}
	data, _ := json.Marshal(items)
	return string(data)
}

// ── Tool: get_project_context ─────────────────────────────────────────────

// ── Cross-Project Tools ──

// toolCodify is a thin shim over mcp.ToolCodify. F-4 wave 3p moved the
// body (extract.AnalyzeCode + graph upserts + optional embed) into
// pkg/mcp. The pre-refactor QArgs call for ON CONFLICT parameter reuse
// was replaced by excluded.* syntax (SQLite 3.24+ / PostgreSQL 9.5+) so
// no QArgs method is needed on Deps.
func (h *mcpHandler) toolCodify(ctx context.Context, args map[string]any) mcpToolResult {
	actor := workspaceActorFromMCP(ctx)
	ctx = context.WithValue(ctx, searchActorKey{}, actor)
	if !globalSearchGraphAllowed(ctx, h.cfg) || !accesspkg.APIKeyAllows(actor.APIKeyPermissions, accesspkg.ActionWrite) {
		return mcpErrorResult("code publication requires instance administrator")
	}
	requireAdminSearchEvidence(ctx)
	return mcp.ToolCodify(ctx, h, args)
}

// toolAddFeedback / toolGetFeedbackStats / toolSetContext are thin
// shims over their pkg/mcp counterparts. F-4 wave 3e moved the bodies.
func (h *mcpHandler) toolAddFeedback(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolAddFeedback(ctx, h, args)
}

func (h *mcpHandler) toolGetFeedbackStats(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolGetFeedbackStats(ctx, h, args)
}

func (h *mcpHandler) toolSetContext(sess *mcpSession, args map[string]any) mcpToolResult {
	return mcp.ToolSetContext(sess, h, args)
}

// toolCrossSearch is a thin shim over mcp.ToolCrossSearch. F-4 wave 3l
// moved the body (plus the sensitiveKeyPatterns list and
// isSensitiveKey helper) into pkg/mcp. No Deps growth — reuses
// NewSearchPipeline + DB + Q + extractOwnerID added in earlier waves.
func (h *mcpHandler) toolCrossSearch(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolCrossSearch(ctx, h, args)
}

// toolSync is a thin shim over mcp.ToolSync. F-4 wave 3q moved the body
// (arg parsing, direction gate, manifest fetch, SyncPull/Push, heartbeat)
// into pkg/mcp. DoSync wraps all the internal/http sync helpers so
// pkg/mcp stays free of APIConfig and *store.CollectionManager.
// Retain the Deps contract while binding sync telemetry to its request deadline.
type syncContextDeps struct {
	*mcpHandler
	ctx context.Context
}

func (d *syncContextDeps) LogHeartbeat(eventType string, payload any) {
	d.logHeartbeatContext(d.ctx, eventType, payload)
}

func (h *mcpHandler) toolSync(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolSync(ctx, &syncContextDeps{mcpHandler: h, ctx: ctx}, args)
}

// toolGetProjectContext is a thin shim over mcp.ToolGetProjectContext.
// F-4 wave 3o moved the body (collection stats + memories + graph
// entities + interactions + related projects) into pkg/mcp. Uses the
// new CollectionMeta Deps method for vector stats so pkg/mcp stays free
// of internal/store pointers.
func (h *mcpHandler) toolGetProjectContext(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolGetProjectContext(ctx, h, args)
}

// ── Session Cleanup ───────────────────────────────────────────────────────

func (h *mcpHandler) updateDataMetrics() {
	// Collection records
	totalVectors := 0
	if h.cfg.Collections != nil {
		for _, meta := range h.cfg.Collections.ListWithMeta() {
			metrics.CollectionRecords.WithLabelValues(meta.Name).Set(float64(meta.RecordCount))
			totalVectors += meta.RecordCount
		}
	}
	metrics.TotalVectors.Set(float64(totalVectors))

	// Memories count
	if h.cfg.DB != nil {
		var count int
		h.cfg.DB.QueryRow(Q(`SELECT COUNT(*) FROM memories`)).Scan(&count)
		metrics.MemoriesTotal.Set(float64(count))
	}
}

// handleSSEStream implements GET /mcp for server-initiated SSE messages.
// Clients open this to receive notifications (e.g. tools/list_changed, progress).
func (h *mcpHandler) handleSSEStream(c *fiber.Ctx) error {
	sessionID := c.Get("Mcp-Session-Id")
	if sessionID == "" {
		return c.SendStatus(400)
	}
	sess := h.getOrValidateSession(sessionID)
	if sess == nil {
		return c.SendStatus(404)
	}
	owned, err := h.requestOwnsMCPSession(c, sess)
	if err != nil {
		return c.SendStatus(mcpAuthFailureStatus(err, fiber.StatusNotFound))
	}
	if !owned {
		return c.SendStatus(404)
	}

	c.Set("Content-Type", "text/event-stream")
	c.Set("Cache-Control", "no-cache")
	c.Set("Connection", "keep-alive")
	c.Set("Mcp-Session-Id", sessionID)

	c.Context().SetBodyStreamWriter(func(w *bufio.Writer) {
		// Send initial keepalive
		fmt.Fprintf(w, ": keepalive\n\n")
		w.Flush()

		for {
			select {
			case msg, ok := <-sess.SSECh:
				if !ok {
					return // session closed
				}
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
				w.Flush()
			case <-time.After(30 * time.Second):
				// Send keepalive comment every 30s
				fmt.Fprintf(w, ": keepalive\n\n")
				w.Flush()
			}
		}
	})
	return nil
}

// handleDeleteSession implements DELETE /mcp to terminate a session.
func (h *mcpHandler) handleDeleteSession(c *fiber.Ctx) error {
	sessionID := c.Get("Mcp-Session-Id")
	if sessionID == "" {
		return c.SendStatus(400)
	}
	sess := h.getOrValidateSession(sessionID)
	if sess == nil {
		return c.SendStatus(404)
	}
	owned, err := h.requestOwnsMCPSession(c, sess)
	if err != nil {
		return c.SendStatus(mcpAuthFailureStatus(err, fiber.StatusNotFound))
	}
	if !owned {
		return c.SendStatus(404)
	}
	h.deleteSession(sessionID)
	return c.SendStatus(204)
}

func (h *mcpHandler) requestOwnsMCPSession(c *fiber.Ctx, sess *mcpSession) (bool, error) {
	if sess == nil {
		return false, nil
	}
	previous := c.UserContext()
	ctx, cancel := apiRequestContext(c)
	c.SetUserContext(ctx)
	defer func() { c.SetUserContext(previous); cancel() }()
	actor, err := h.authenticateMCPRequest(c)
	if err != nil {
		return false, err
	}
	if sess.GetUserID() == "" {
		return !h.cfg.RequireAuth || actor.UserID != "", nil
	}
	return actor.UserID != "" && actor.UserID == sess.GetUserID(), nil
}

// MCPHealthHandler returns MCP-specific health info.
func MCPHealthHandler() fiber.Handler {
	return func(c *fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"status":  "ok",
			"server":  "levara-mcp",
			"version": "1.0.0",
			"tools":   len(configuredMCPToolDescriptors()),
		})
	}
}

// toolListCommunities is a thin shim over mcp.ToolListCommunities. F-4
// wave 3n moved the body (SQL query + JSON marshal) into pkg/mcp. No
// new Deps methods — DB() and Q() were already in the interface.
func (h *mcpHandler) toolListCommunities(ctx context.Context, args map[string]any) mcpToolResult {
	ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))
	if !globalSearchGraphAllowed(ctx, h.cfg) {
		return mcp.ToolResult{Content: []mcp.Content{{Type: "text", Text: "global community summaries require instance administrator"}}, IsError: true}
	}
	requireAdminSearchEvidence(ctx)
	result := mcp.ToolListCommunities(ctx, h, args)
	if result.IsError {
		return result
	}
	actor := workspaceActorFromMCP(ctx)
	for _, evidence := range result.CommunityEvidence {
		allowed, err := checkCommunityPublicationSources(ctx, h.cfg, actor, evidence)
		if err != nil || !allowed {
			return mcpToolResult{Content: []mcpContent{{Type: "text", Text: "community access unavailable"}}, IsError: true}
		}
	}
	return result
}

// toolCheckDrift is a thin shim over mcp.ToolCheckDrift. F-4 wave 3o
// moved the body into pkg/mcp using CollectionMeta so pkg/mcp stays free
// of the *store.CollectionManager pointer. The embedded drift logic
// (iterate → skip empty/"_" → compare model+dim) is inlined there.
func (h *mcpHandler) toolCheckDrift(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolCheckDrift(ctx, h, args)
}

// toolPruneGraph is a thin shim over mcp.ToolPruneGraph. F-4 wave 3n
// moved the body (community.PruneGraph + LogHeartbeat) into pkg/mcp.
// No new Deps methods — DB() and LogHeartbeat() already in interface.
func (h *mcpHandler) toolPruneGraph(ctx context.Context, args map[string]any) mcpToolResult {
	return mcp.ToolPruneGraph(ctx, h, args)
}

// withToolGroups stamps each tool descriptor with its functional group
// (memory, search, workspace, ...) so tools/list matches the generated
// contract inventory (finding L2, 2026-09-03 review).
func withToolGroups(tools []mcp.Tool) []mcp.Tool {
	for i := range tools {
		if tools[i].Group == "" {
			tools[i].Group = mcp.ToolGroupFor(tools[i].Name)
		}
	}
	return tools
}
