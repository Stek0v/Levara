// Levara server — HTTP + gRPC vector database with HNSW indexing and WAL durability.
//
// Usage:
//
//	# Standalone mode (default) — WAL-only, no Raft consensus
//	./server -standalone -dim 1024 -shards 3 -port 8080 -grpc-port 50051 -data-dir /data
//
//	# Raft consensus mode (multi-node)
//	./server -bootstrap -standalone=false -dim 1024
//
// Flags:
//
//	-dim           Vector dimension (default 128; must match embedding model output)
//	-port          HTTP API port (default 8080)
//	-grpc-port     gRPC API port, 0 to disable (default 50051)
//	-shards        Number of independent HNSW shards (default 3)
//	-data-dir      Root directory for WAL and metadata files (default "data")
//	-standalone    Use WAL-only mode without Raft (default true)
//	-bootstrap     Bootstrap Raft cluster as leader (Raft mode only)
//	-hnsw-m        HNSW M: max neighbors per node (default 16)
//	-hnsw-ef-mult  HNSW efSearch multiplier: efSearch = k * mult (default 8)
//	-hnsw-ef-min   HNSW minimum efSearch value (default 64)
//
// HTTP endpoints (prefix /api/v1):
//
//	POST /insert           Insert a single record
//	POST /batch_insert     Insert multiple records in one fsync
//	POST /search           Vector similarity search
//	POST /delete           Delete a record by ID
//	GET  /metrics          Prometheus metrics
//
// The server handles SIGTERM and SIGINT with graceful shutdown: all WAL buffers
// are flushed and disk stores are closed before the process exits.
//
// Swagger / OpenAPI (T13): the swaggo annotations below generate
// docs/swagger.{json,yaml} via `make swag`. Swagger UI is mounted at
// /swagger/* — publicly in dev, admin-gated in prod. The /auth/* and /prune/*
// endpoints are deliberately annotated so security reviewers can diff the
// contract in CI.
//
// @title       Levara API
// @version     v1
// @description Levara HNSW + BM25 + Neo4j vector DB HTTP API.
// @description See CLAUDE.md for architecture; pkg/mcp for the MCP alternate transport.
// @BasePath    /api/v1
// @schemes     http https
// @securityDefinitions.apikey BearerAuth
// @in          header
// @name        Authorization
// @description "Bearer <jwt>" from POST /auth/login or an API key from POST /auth/keys.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"       // pgx via database/sql (binary protocol, prepared stmts)
	_ "github.com/ncruces/go-sqlite3/driver" // pure-Go SQLite driver (no CGO, ARM64 ready)
	"github.com/prometheus/client_golang/prometheus"
	vectorGrpc "github.com/stek0v/levara/internal/grpc"
	"github.com/stek0v/levara/internal/metrics"
	"github.com/stek0v/levara/internal/store"

	_ "github.com/stek0v/levara/docs" // swaggo-generated OpenAPI spec (T13)
	accesspkg "github.com/stek0v/levara/pkg/access"
	"github.com/stek0v/levara/pkg/audit"
	vectorAuth "github.com/stek0v/levara/pkg/auth"
	"github.com/stek0v/levara/pkg/backup"
	"github.com/stek0v/levara/pkg/bm25"
	"github.com/stek0v/levara/pkg/consolidate"
	"github.com/stek0v/levara/pkg/embcontract"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/graphdb"
	"github.com/stek0v/levara/pkg/ingest"
	"github.com/stek0v/levara/pkg/llm"
	"github.com/stek0v/levara/pkg/llmcache"
	"github.com/stek0v/levara/pkg/mcp"
	"github.com/stek0v/levara/pkg/memoryindex"
	"github.com/stek0v/levara/pkg/observe"
	"github.com/stek0v/levara/pkg/profile"
	"github.com/stek0v/levara/pkg/router"
	"github.com/stek0v/levara/pkg/runreg"
	pb "github.com/stek0v/levara/proto/pb"

	"github.com/gofiber/fiber/v2"

	vectorHttp "github.com/stek0v/levara/internal/http"
)

// Build metadata injected via -ldflags "-X main.GitSHA=… -X main.BuildTime=…".
// Defaults make the unset case ("go run") obvious instead of empty strings.
var (
	GitSHA    = "dev"
	BuildTime = "unknown"
)

const mcpProtocolVersion = mcp.ProtocolVersion

func versionPayload() fiber.Map {
	return fiber.Map{
		"version":    GitSHA,
		"build_time": BuildTime,
		"go_version": runtime.Version(),
		"protocol_versions": fiber.Map{
			"grpc": []string{"v1", "v2"},
			"mcp":  mcpProtocolVersion,
		},
	}
}

func workspaceWatchEnabled() bool {
	v := strings.TrimSpace(os.Getenv("LEVARA_WORKSPACE_WATCH"))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

func embeddingQueryAliasEnabled() bool {
	v := strings.TrimSpace(os.Getenv("EMBEDDING_QUERY_ALIAS"))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

func workspaceIndexWorkerEnabled() bool {
	v := strings.TrimSpace(os.Getenv("LEVARA_WORKSPACE_INDEX_WORKER"))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

func workspaceWatchAsyncIndexEnabled() bool {
	v := strings.TrimSpace(os.Getenv("LEVARA_WORKSPACE_WATCH_ASYNC_INDEX"))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

// taskWorkerEnabled reports whether the autonomous task worker (B2) is on.
// resolveRuntimeDSN applies the single-source-of-truth DSN contract
// (backlog C6): the -pg-url flag wins, then $DATABASE_URL, then
// $POSTGRES_DSN (preset governance variable honored as a last fallback).
// When two or more sources are set and disagree, startup fails with an
// explicit error instead of silently picking one.
func resolveRuntimeDSN(explicitFlag, databaseURL, postgresDSN string) (string, error) {
	type src struct {
		name string
		val  string
	}
	sources := []src{
		{"-pg-url", explicitFlag},
		{"DATABASE_URL", databaseURL},
		{"POSTGRES_DSN", postgresDSN},
	}
	var chosen string
	var chosenName string
	for _, s := range sources {
		if s.val == "" {
			continue
		}
		if chosen == "" {
			chosen, chosenName = s.val, s.name
			continue
		}
		if s.val != chosen {
			return "", fmt.Errorf("conflicting PostgreSQL DSNs: %s and %s are both set but differ; keep exactly one source of truth (flag -pg-url > $DATABASE_URL > $POSTGRES_DSN)", chosenName, s.name)
		}
	}
	return chosen, nil
}

func taskWorkerEnabled() bool {
	v := strings.TrimSpace(os.Getenv("LEVARA_TASK_WORKER"))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

func durationEnv(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err == nil && d > 0 {
		return d
	}
	n, err := strconv.Atoi(v)
	if err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return fallback
}

func memoryIndexWorkerCount() int {
	if n := envInt("LEVARA_MEMORY_INDEX_WORKERS"); n > 0 {
		return n
	}
	// A second indexer can occupy the local encoder's last slot while
	// interactive recall waits. SQLite publication is already serialized.
	if personalWorker() {
		return 1
	}
	return 2
}

func memoryIndexWorkerInterval() time.Duration {
	return durationEnv("LEVARA_MEMORY_INDEX_WORKER_INTERVAL", 250*time.Millisecond)
}

func intEnv(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

// firstNonEmpty returns the first non-empty string (for flag/env fallback pattern).
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func main() {
	if err := runServer(); err != nil {
		log.Fatal(err)
	}
}

func runServer() (result error) {
	if len(os.Args) >= 2 && os.Args[1] == "personal" {
		return runPersonal(os.Args[2:])
	}
	if len(os.Args) >= 2 && os.Args[1] == "mcp" {
		return runMCPStdio(os.Args[2:])
	}
	rebuildCollection := flag.String("rebuild-collection", "", "Offline maintenance: rebuild a collection by removing orphaned/superseded vector records (dry-run unless -rebuild-apply)")
	rebuildApply := flag.Bool("rebuild-apply", false, "Execute the -rebuild-collection plan (default is dry-run)")
	rebuildManifest := flag.String("rebuild-manifest", "", "Path for the removal manifest JSON (default: <data-dir>/rebuild-snapshots/)")
	bootstrap := flag.Bool("bootstrap", false, "Bootstrap the Raft cluster (Leader only)")
	standalone := flag.Bool("standalone", true, "Standalone mode: WAL-only, no Raft consensus (fastest)")
	dim := flag.Int("dim", 128, "Vector dimension size (must match embedding model output)")
	defaultHTTPHost := firstNonEmpty(strings.TrimSpace(os.Getenv("LEVARA_HTTP_HOST")), "127.0.0.1")
	host := flag.String("host", defaultHTTPHost, "HTTP bind host (defaults to loopback; containers should set LEVARA_HTTP_HOST=0.0.0.0)")
	port := flag.Int("port", 8080, "HTTP API port")
	numShardsFlag := flag.Int("shards", 3, "Number of shards")
	defaultDataDir := "data"
	if envDir := strings.TrimSpace(os.Getenv("LEVARA_DATA_DIR")); envDir != "" {
		defaultDataDir = envDir
	}
	dataDir := flag.String("data-dir", defaultDataDir, "Directory for persistent data storage (overrides $LEVARA_DATA_DIR)")
	grpcHost := flag.String("grpc-host", firstNonEmpty(strings.TrimSpace(os.Getenv("LEVARA_GRPC_HOST")), defaultHTTPHost), "gRPC bind host (defaults to HTTP host)")
	grpcPort := flag.Int("grpc-port", 50051, "gRPC API port (0 to disable)")
	hnswM := flag.Int("hnsw-m", 16, "HNSW M parameter: max neighbors per node")
	hnswEfMult := flag.Int("hnsw-ef-mult", 8, "HNSW efSearch multiplier: efSearch = k * this value")
	hnswEfMin := flag.Int("hnsw-ef-min", 64, "HNSW minimum efSearch value")
	projectIdle := flag.Duration("project-idle-timeout", 0, "Experimental lazy native and BM25 indexes, evict after inactivity (0 keeps eager loading)")
	hnswSnapshots := flag.Bool("hnsw-snapshots", false, "Opt in to exact HNSW graph snapshots for faster collection startup")
	llmProxyPort := flag.Int("llm-proxy-port", 0, "LLM proxy port (0 to disable)")
	llmUpstream := flag.String("llm-upstream", "", "LLM upstream URL (e.g. http://localhost:11434/v1)")
	llmCacheSize := flag.Int("llm-cache-size", 10000, "LLM response cache max entries")
	llmMaxInflight := flag.Int("llm-max-inflight", 10, "Max concurrent LLM requests")
	neo4jURL := flag.String("neo4j-url", "", "Neo4j bolt URL for graph visualization (e.g. bolt://localhost:7687)")
	neo4jUser := flag.String("neo4j-user", "neo4j", "Neo4j username")
	neo4jPassword := flag.String("neo4j-password", "", "Neo4j password")
	neo4jDatabase := flag.String("neo4j-database", "neo4j", "Neo4j database name")
	requireAuth := flag.Bool("require-auth", false, "Require JWT auth on protected endpoints (default: dev mode, no auth)")
	nodeIDFlag := flag.String("node-id", "", "Unique node identifier (default: hostname or 'node1')")
	raftAddr := flag.String("raft-addr", "127.0.0.1", "Raft bind address (e.g. 0.0.0.0 or 10.23.0.53)")
	raftPortBase := flag.Int("raft-port", 9000, "Base port for Raft (shard N listens on base+N)")
	joinAddr := flag.String("join-addr", "", "Primary node address to join as replica (e.g. 10.23.0.53:8080)")
	mcpAuditPath := flag.String("mcp-audit-log", "", "Directory for daily-rolled MCP audit logs (empty = stderr; '-' disables)")
	configCheck := flag.Bool("config-check", false, "Validate the resolved profile/config from env + flags and exit (no listeners, no DB, no network)")
	embedKeepalive := flag.String("embed-keepalive-interval", "10m", "Embed keep-alive ping interval (0 or negative to disable, e.g. 5m, 30m). Default 10m — prevents Ollama/vLLM eviction")
	embedEndpointF := flag.String("embed-endpoint", os.Getenv("EMBEDDING_ENDPOINT"), "Embedding API endpoint URL (falls back to $EMBEDDING_ENDPOINT)")
	embedModelF := flag.String("embed-model", os.Getenv("EMBEDDING_MODEL"), "Embedding model name (falls back to $EMBEDDING_MODEL)")
	embedQueryAlias := flag.Bool("embed-query-alias", embeddingQueryAliasEnabled(), "Use the same encoder's <model>:query alias for search-pipeline queries (falls back to $EMBEDDING_QUERY_ALIAS)")
	embedRequire := flag.Bool("embed-require", false, "Fail startup if embedding endpoint is unreachable")
	pgURL := flag.String("pg-url", os.Getenv("DATABASE_URL"), "PostgreSQL connection URL (falls back to $DATABASE_URL)")
	structuredExtractEndpoint := flag.String("structured-extract-endpoint", firstNonEmpty(os.Getenv("STRUCTURED_EXTRACT_ENDPOINT"), os.Getenv("LIFT_ENDPOINT")), "Schema-driven document extraction sidecar endpoint (falls back to $STRUCTURED_EXTRACT_ENDPOINT or $LIFT_ENDPOINT)")
	structuredExtractTimeoutMs := flag.Int("structured-extract-timeout-ms", intEnv("STRUCTURED_EXTRACT_TIMEOUT_MS", 0), "Structured extraction sidecar timeout in milliseconds (0 = handler default)")
	profileName := flag.String("profile", "", "Functional profile: standalone, standalone-embed, or full (default)")
	// pgSuppressed records that a functional profile disabled PostgreSQL
	// without an explicit --pg-url; the DB_HOST env path in initSQLRuntime
	// must then stay off too (finding M22, 2026-09-03 review).
	var pgSuppressed bool

	flag.Parse()
	if *projectIdle < 0 {
		log.Fatal("-project-idle-timeout must be non-negative")
	}

	// Profiling first: the heavy boot work below (WAL replay, BM25 build,
	// collection load) is exactly what needs to be profileable.
	if pprofAddr := pprofAddrFromEnv(); pprofAddr != "" {
		if bound, err := startPprofServer(pprofAddr); err != nil {
			log.Printf("[pprof] disabled: %v", err)
		} else {
			log.Printf("[pprof] listening on http://%s/debug/pprof/", bound)
		}
	}

	// Build a set of explicitly-provided flags so profile doesn't overwrite them.
	provided := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) { provided[f.Name] = true })

	// Functional profile source: explicit --profile wins; otherwise fall
	// back to LEVARA_PROFILE so validation and functional behavior read the
	// same variable (finding M21, 2026-09-03 review).
	funcProfile := *profileName
	if funcProfile == "" && !provided["profile"] {
		funcProfile = strings.ToLower(strings.TrimSpace(os.Getenv("LEVARA_PROFILE")))
		if funcProfile == "personal" || funcProfile == "" {
			funcProfile = ""
		} else {
			// Product profiles map onto functional behavior: governance
			// tiers run the full stack (validation enforces the rest).
			funcProfile = "full"
		}
		if funcProfile != "" {
			log.Printf("Profile: using functional profile %q from LEVARA_PROFILE", funcProfile)
		}
	}

	// Apply functional profile — pre-sets flags for common use cases.
	// Explicit flags always override profile defaults (checked via `provided`).
	switch funcProfile {
	case "standalone":
		if !provided["grpc-port"] {
			*grpcPort = 0
		}
		if !provided["require-auth"] {
			*requireAuth = false
		}
		if !provided["raft-port"] {
			*raftPortBase = 0
		}
		if !provided["bootstrap"] {
			*bootstrap = false
		}
		if !provided["join-addr"] {
			*joinAddr = ""
		}
		if !provided["llm-proxy-port"] {
			*llmProxyPort = 0
		}
		if !provided["neo4j-url"] {
			*neo4jURL = ""
		}
		if !provided["pg-url"] {
			*pgURL = ""
			pgSuppressed = true
		}
		if !provided["embed-endpoint"] {
			*embedEndpointF = ""
		}
		log.Printf("Profile: standalone — Raft, gRPC, Neo4j, PG, LLM, auth, embed disabled")
	case "standalone-embed":
		if !provided["grpc-port"] {
			*grpcPort = 0
		}
		if !provided["require-auth"] {
			*requireAuth = false
		}
		if !provided["raft-port"] {
			*raftPortBase = 0
		}
		if !provided["bootstrap"] {
			*bootstrap = false
		}
		if !provided["join-addr"] {
			*joinAddr = ""
		}
		if !provided["llm-proxy-port"] {
			*llmProxyPort = 0
		}
		if !provided["neo4j-url"] {
			*neo4jURL = ""
		}
		if !provided["pg-url"] {
			*pgURL = ""
			pgSuppressed = true
		}
		log.Printf("Profile: standalone-embed — as standalone, embed left enabled")
	case "full", "":
		// all flags available (default)
	default:
		log.Fatalf("Unknown profile %q — valid: standalone, standalone-embed, full", *profileName)
	}

	// A raw-vector server keeps its historic dimensions. Only the local text
	// profile supplies an embedding endpoint when none was configured.
	const localEmbedEndpoint = "http://127.0.0.1:9101/v1/embeddings"
	if funcProfile == "standalone-embed" && !provided["embed-endpoint"] && *embedEndpointF == "" && (*embedModelF == "" || *embedModelF == embed.GemmaModel) {
		*embedEndpointF = localEmbedEndpoint
	}
	if *embedModelF == "" {
		if *embedEndpointF == localEmbedEndpoint {
			*embedModelF = embed.GemmaModel
		} else if *embedEndpointF != "" {
			*embedModelF = "text-embedding-3-small"
		}
	}
	if *embedEndpointF != "" && *embedModelF == embed.GemmaModel {
		if !provided["dim"] {
			*dim = embed.GemmaDimensions
		}
		if *dim != embed.GemmaDimensions {
			log.Fatalf("%s requires -dim=%d, got %d", embed.GemmaModel, embed.GemmaDimensions, *dim)
		}
	}

	// Dry-run config validation: resolve and check the runtime profile, then
	// exit. Runs before any external init (storage, vector, SQL, listeners) so
	// an operator — or `make profile-smoke` — can verify a profile preset with
	// no services up. Exit 0 = acceptable, 1 = strict-mode fatal.
	// DSN contract (C6): when -pg-url was defaulted from $DATABASE_URL, treat
	// it as the env source, not an explicit flag source. Diverging sources
	// fail before anything starts — including -config-check.
	flagDSN := *pgURL
	if !provided["pg-url"] {
		flagDSN = ""
	}
	runtimeDSN, dsnErr := resolveRuntimeDSN(flagDSN, os.Getenv("DATABASE_URL"), os.Getenv("POSTGRES_DSN"))
	if dsnErr != nil {
		fmt.Fprintf(os.Stderr, "levara: %v\n", dsnErr)
		os.Exit(1)
	}

	if *configCheck {
		os.Exit(runConfigCheck(os.Stdout, *requireAuth, *mcpAuditPath, truthyEnv("LEVARA_PROFILE_STRICT")))
	}
	// The writer lease is held until process exit: the flock on the lock file
	// stays active for the lifetime of the process, so an offline snapshot can
	// never acquire the data root while this writer is alive.
	writerLease, leaseErr := backup.AcquireWriterLease(*dataDir)
	if leaseErr != nil {
		log.Fatalf("data root writer lock: %v", leaseErr)
	}
	defer func() { result = errors.Join(result, writerLease.Close()) }()
	creating := personalWorker() && os.Getenv("LEVARA_PERSONAL_INIT") == "1"
	if creating {
		if err := publishPersonalProject(); err != nil {
			log.Fatalf("personal project publication: %v", err)
		}
		os.Unsetenv("LEVARA_PERSONAL_INIT")
	}
	// Verify identity before native WAL replay, retaining the validated
	// pool for the registry's fixed project path.
	var sqlRuntime sqlRuntime
	if personalWorker() && os.Getenv("DB_PROVIDER") == "sqlite" && *dataDir == "data" && os.Getenv("DB_PATH") == "" {
		sqlRuntime = initSQLiteRuntime(*dataDir, !creating)
		if sqlRuntime.DB == nil {
			log.Fatal("personal preflight: SQLite unavailable")
		}
	} else if personalWorker() {
		if err := verifyPersonalDB(); err != nil {
			log.Fatalf("personal preflight: %v", err)
		}
	}

	// ---------------------------------------------------------------
	// Structured logging + error tracker (P3.4)
	// ---------------------------------------------------------------
	srvLog := observe.NewLogger("server")
	errTracker := observe.NewErrorTracker(200)

	// ---------------------------------------------------------------
	// Storage backend (P3.5): STORAGE_BACKEND=local|s3
	// ---------------------------------------------------------------
	fileStore, storageBackend, storagePath := initStorageBackend(*dataDir, srvLog)

	hnswCfg := store.HNSWConfig{
		M:            *hnswM,
		M0:           *hnswM * 2,
		EfSearchMult: *hnswEfMult,
		EfSearchMin:  *hnswEfMin,
		LevelMult:    1.0 / 0.69,
	}

	nodeID := *nodeIDFlag
	if nodeID == "" {
		if h, err := os.Hostname(); err == nil && h != "" {
			nodeID = h
		} else {
			nodeID = "node1"
		}
	}

	if *rebuildCollection != "" {
		if err := runCollectionRebuild(*rebuildCollection, *pgURL, *dataDir, nodeID, *dim, *rebuildApply, *rebuildManifest); err != nil {
			log.Fatalf("rebuild: %v", err)
		}
		return nil
	}
	basePort := *raftPortBase
	numShards := *numShardsFlag

	if *standalone {
		log.Printf("Levara standalone mode (WAL-only, no Raft)")
	} else {
		log.Printf("Levara Raft consensus mode")
	}

	// Personal's unlabelled WAL predates selectable encoders. Only named
	// collections carry their own dimension and embedding contract.
	rawDim := *dim
	if personalWorker() {
		rawDim = 128
	}
	// Only the registry's private, standalone worker has no public listeners.
	personalCore := personalWorker() && os.Getenv("LEVARA_PROFILE") == "personal" &&
		os.Getenv("LEVARA_MCP_TOOLSET") == "core" && *standalone && *joinAddr == "" &&
		*port == 0 && *grpcPort == 0 && !*requireAuth && *mcpAuditPath == "-"
	vectorRuntime := initVectorRuntime(vectorRuntimeConfig{
		PersonalCore: personalCore,
		Dim:          rawDim,
		DataDir:      *dataDir,
		NodeID:       nodeID,
		NumShards:    numShards,
		Standalone:   *standalone,
		Bootstrap:    *bootstrap,
		RaftAddr:     *raftAddr,
		RaftPort:     basePort,
		JoinAddr:     *joinAddr,
		HNSW:         hnswCfg,
	})
	shards := vectorRuntime.Shards
	c := vectorRuntime.Cluster
	replServer := vectorRuntime.Replication
	replDB := replicationDB(shards)

	httpRuntime := initHTTPRuntime(c, rawDim, replServer, errTracker, *hnswSnapshots, personalCore)
	app := httpRuntime.App
	api := httpRuntime.API
	handler := httpRuntime.VectorHandler

	// Neo4j schema bootstrap is one-time at startup. Per-request handlers
	// should not execute DDL for latency and side-effect reasons.
	if *neo4jURL != "" && shouldBootstrapNeo4jSchema(os.Getenv("NEO4J_BOOTSTRAP_SCHEMA")) {
		neoCtx, neoCancel := context.WithTimeout(context.Background(), 10*time.Second)
		w, neoErr := graphdb.NewWriterWithSchema(neoCtx, *neo4jURL, *neo4jUser, *neo4jPassword, *neo4jDatabase)
		if neoErr != nil {
			log.Printf("[startup] neo4j schema bootstrap skipped: %v", neoErr)
		} else {
			_ = w.Close(neoCtx)
			log.Printf("[startup] neo4j schema bootstrap complete")
		}
		neoCancel()
	} else if *neo4jURL != "" {
		log.Printf("[startup] neo4j schema bootstrap disabled (NEO4J_BOOTSTRAP_SCHEMA=%q)", os.Getenv("NEO4J_BOOTSTRAP_SCHEMA"))
	}

	// Graph visualization config (used by both public and protected routes)
	vizCfg := vectorHttp.GraphVisualizationConfig{
		Neo4jURL: *neo4jURL, Neo4jUser: *neo4jUser,
		Neo4jPassword: *neo4jPassword, Neo4jDatabase: *neo4jDatabase,
		// DB set after pgDB init below
	}

	// api.Get("/visualize", ...) — moved below after DB init to include cfg.DB

	// Initialize CollectionManager for native collections (used by gRPC + the
	// collection-aware HTTP write/search/delete paths).
	colManager, err := store.NewCollectionManagerWithOptions(*dim, *dataDir+"/"+nodeID, store.CollectionManagerOptions{
		HNSWSnapshots: *hnswSnapshots, Lazy: *projectIdle > 0,
		SerializedMemoryWrites: personalWorker(),
	}, hnswCfg)
	if err != nil {
		log.Fatalf("Failed to init CollectionManager: %v", err)
	}
	// Wire CollectionManager into the HTTP handler so requests carrying a
	// `collection` field route to the per-tenant HNSW stack instead of the
	// shared cluster store. Requests without `collection` keep using cluster
	// for backward compatibility.
	handler.SetCollections(colManager)

	if sqlRuntime.DB == nil {
		sqlRuntime = initSQLRuntimeSuppressed(*dataDir, runtimeDSN, pgSuppressed, creating)
	}
	pgDSN := sqlRuntime.DSN
	pgDB := sqlRuntime.DB
	// A newly published private database cannot contain abandoned uploads.
	if pgDB != nil && (!creating || !personalCore) {
		writer, err := ingest.NewMetadataWriterForStorage(pgDB, fileStore)
		if err != nil {
			log.Fatalf("ingest storage configuration: %v", err)
		}
		// Recovery requires exclusive ownership of SQL and the storage namespace.
		// The process lease provides that only for standalone local SQLite here.
		if *standalone && vectorHttp.GetDBProvider() == vectorHttp.DBSQLite && storageBackend == "local" {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			n, err := writer.RecoverPendingIngestOffline(ctx, *dataDir+"/uploads", fileStore)
			cancel()
			if err != nil {
				log.Fatalf("offline ingest recovery: %v", err)
			}
			if n > 0 {
				log.Printf("recovered %d abandoned ingest attempts", n)
			}
		}
	}
	profileStrict := truthyEnv("LEVARA_PROFILE_STRICT")
	if enforceRuntimeProfile(srvLog, buildRuntimeProfileConfig(pgDB, *requireAuth, *mcpAuditPath), profileStrict) {
		srvLog.Error("runtime_profile_strict_fatal", nil, map[string]any{
			"profile": profile.Normalize(os.Getenv("LEVARA_PROFILE")),
			"hint":    "fix the profile requirements above or unset LEVARA_PROFILE_STRICT to start in warn-only mode",
		})
		os.Exit(1)
	}
	if !personalCore {
		vizCfg.DB = pgDB // PostgreSQL/SQLite fallback for graph visualization
		api.Get("/visualize", vectorHttp.VisualizeHTML(&vizCfg))
	}
	if pgDB != nil {
		log.Printf("Graph visualization: SQL fallback enabled")
	}

	// One-shot raw-data location backfill for non-local storage backends.
	// Migrates data.raw_data_location from file://... to storage://... keys so
	// dataset raw downloads and cognify reads can use shared object storage.
	if pgDB != nil && storageBackend != "" && storageBackend != "local" {
		backfillLimit := 5000
		if v := os.Getenv("STORAGE_BACKFILL_LIMIT"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				backfillLimit = n
			}
		}
		backfillTimeout := 10 * time.Minute
		if v := os.Getenv("STORAGE_BACKFILL_TIMEOUT_SECONDS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				backfillTimeout = time.Duration(n) * time.Second
			}
		}
		backfillCtx, backfillCancel := context.WithTimeout(context.Background(), backfillTimeout)
		report, backfillErr := vectorHttp.BackfillRawLocationsToStorage(backfillCtx, vectorHttp.APIConfig{
			DB:          pgDB,
			FileStorage: fileStore,
		}, backfillLimit)
		backfillCancel()
		if backfillErr != nil {
			srvLog.Warn("storage backfill failed", map[string]any{"error": backfillErr.Error()})
		} else if report.Scanned > 0 {
			srvLog.Info("storage backfill completed", map[string]any{
				"scanned":  report.Scanned,
				"migrated": report.Migrated,
				"skipped":  report.Skipped,
				"missing":  report.Missing,
				"failed":   report.Failed,
				"limit":    backfillLimit,
			})
		}
	}

	embedEndpoint := *embedEndpointF
	embedModel := *embedModelF
	// Resolve keep-alive interval from flag; 0 or negative disables it.
	keepaliveDur, err := time.ParseDuration(*embedKeepalive)
	if err != nil || keepaliveDur <= 0 {
		if *embedKeepalive != "0" {
			log.Printf("embed-keepalive-interval: invalid or disabled (%q), keep-alive off", *embedKeepalive)
		}
		keepaliveDur = 0
	}
	// Embed-require: fail startup if embed endpoint is configured but unreachable.
	if *embedRequire && embedEndpoint != "" {
		ec := embed.NewClient(embedEndpoint, embedModel, 1, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, perr := ec.EmbedSingle(ctx, "startup-check"); perr != nil {
			log.Fatalf("embed-require: embedding endpoint unreachable: %v", perr)
		}
		log.Printf("embed-require: embedding endpoint reachable (%s/%s)", embedEndpoint, embedModel)
	}
	// Stamp the configured embedder onto collections auto-created by the lazy
	// Insert path (e.g. _memories_* sidecars from a memory write) so they don't
	// inherit empty embedding_model metadata (findings P2.1).
	colManager.SetDefaultModel(embedModel)
	colManager.SetDefaultEmbeddingContract(embcontract.FromEnv(embedModel, *dim, "cosine"))

	// Resolve identity stores and providers before accepting auth requests.
	authCfg, samlSP, oidcAuth, oidcBrowser, err := prepareIdentityAuth(context.Background(), pgDB, os.Getenv("JWT_SECRET"), *requireAuth)
	if err != nil {
		log.Fatalf("identity auth: %v", err)
	}
	if !personalCore {
		authCfg.PostgresDSN = pgDSN
		authCfg.DirectoryAuth, err = newDirectoryAuthFromEnv(*authCfg)
		if err != nil {
			log.Fatalf("directory auth: %v", err)
		}
		vectorHttp.RegisterAuthAPI(api, authCfg)
		registerAuthMethods(api, *authCfg, samlSP != nil, oidcBrowser != nil)
		if samlSP != nil {
			returnPath, err := vectorHttp.BrowserReturnPath(os.Getenv("LEVARA_AUTH_BROWSER_RETURN_PATH"))
			if err != nil {
				log.Fatalf("browser return path: %v", err)
			}
			samlRoutes(api, samlSP, *authCfg, returnPath)
		}
		if oidcBrowser != nil {
			oidcBrowser.routes(api)
		}

		// SCIM HTTP surface (backlog A3, ADR-003) — inactive unless
		// LEVARA_SCIM_TOKEN is set. Scoped to the dedicated token; no JWT or
		// API-key auth reaches these routes. Disabled without a live DB (the
		// identity tables do not exist in sqlite-less embedded mode).
		if pgDB != nil {
			scimStore := accesspkg.SCIMStore{DB: pgDB, Q: vectorHttp.SQLRewriter()}
			scimQuery := pgSCIMQuery{DB: pgDB, Q: vectorHttp.SQLRewriter()}
			// Canonical RFC 7644 base path is top-level /scim/v2 (IdP base URL),
			// not under /api/v1 — directories configure the prefix verbatim.
			if err := SCIMRoutes(app, scimStore, scimQuery, nil); err != nil {
				log.Fatalf("scim: %v", err)
			}
			if os.Getenv("LEVARA_SCIM_TOKEN") != "" {
				issuer := os.Getenv("LEVARA_SCIM_ISSUER")
				if issuer == "" {
					issuer = "scim-directory"
				}
				log.Printf("scim http surface enabled: issuer=%s", issuer)
			}
		}

	}
	// Inject DB for API key verification (used by JWTMiddleware).
	// IMPORTANT: Wrap in DBRef to prevent fasthttp from calling Close() on it.
	// fasthttp calls io.Closer.Close() on all c.Locals values when the request
	// context is recycled — storing *sql.DB directly kills the connection pool.
	authDB := &vectorHttp.DBRef{DB: pgDB}
	api.Use(func(c *fiber.Ctx) error {
		c.Locals("auth_db", authDB)
		return c.Next()
	})

	a2aOrigin := strings.TrimSpace(os.Getenv("LEVARA_A2A_PUBLIC_URL"))
	if a2aOrigin != "" {
		vectorHttp.RegisterA2AEvidenceBearerGuard(api)
	}
	api.Use(vectorHttp.JWTMiddlewareWithOIDC(authCfg.JWTSecret, *requireAuth, oidcAuth, authCfg.CookieOrigins...))
	api.Use(vectorHttp.APIKeyPermissionMiddleware())

	// Per-user rate limit (T2 / D10): 100 req/min keyed on the user_id resolved
	// by JWTMiddleware above, falling back to source IP for anonymous paths.
	// Must come AFTER JWTMiddleware so c.Locals("user_id") is populated.
	//
	// Tunable via env so the integrated stack (where the MemoryFS indexer
	// hammers /api/v1/batch_insert from a single source IP) can lift the cap
	// without recompiling. Empty/invalid → defaults (100 req/min).
	rlCfg := vectorHttp.RateLimitConfig{}
	if v := os.Getenv("RATE_LIMIT_USER_MAX"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			rlCfg.UserMax = n
		}
	}
	if v := os.Getenv("RATE_LIMIT_USER_WINDOW_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			rlCfg.UserWindow = time.Duration(n) * time.Second
		}
	}
	api.Use(vectorHttp.UserRateLimiter(rlCfg))

	if !personalCore {
		// Per-endpoint Prometheus instrumentation with bounded user_id
		// cardinality (T17 / D14). UserBucket promotes the top-50 active users
		// to real labels and buckets the long tail into "other"; refreshed
		// every minute so a burst can't permanently pin a user.
		userBucket := metrics.NewUserBucket(50, time.Minute)
		defer userBucket.Stop()
		api.Use(vectorHttp.PromInstrumentationMiddleware("api", userBucket))
	}

	// Tenant isolation middleware (resolves tenant from user or X-Tenant-Id header)
	api.Use(vectorHttp.TenantMiddleware(vectorHttp.AccessConfig{DB: pgDB}))

	if !personalCore {
		// API key management (requires auth)
		vectorHttp.RegisterAPIKeyEndpoints(api, *authCfg)
	}

	// Raw-vector compatibility routes are global resources without document
	// lineage. In authenticated deployments they are active-superuser only.
	vectorHttp.RegisterLegacyVectorAPI(api, vectorHttp.APIConfig{DB: pgDB, RequireAuth: *requireAuth}, handler)
	if !personalCore {
		vizCfg.Authority = &vectorHttp.APIConfig{DB: pgDB, RequireAuth: *requireAuth}
		api.Get("/datasets/:id/graph", vectorHttp.DatasetGraph(vizCfg))

		// Error tracker inspection (protected). Previously registered in
		// initHTTPRuntime before the JWT middleware, which made GET/DELETE
		// /api/v1/errors unauthenticated — operational error details and a
		// state-changing clear were reachable without credentials. The errTracker
		// is threaded into RegisterAPI via APIConfig below.
		// (auth-bypass finding, 2026-09-03 review H12)
		api.Get("/errors", func(c *fiber.Ctx) error {
			limit := c.QueryInt("limit", 50)
			return c.JSON(fiber.Map{
				"errors": errTracker.Recent(limit),
				"total":  errTracker.Count(),
			})
		})
		api.Delete("/errors", func(c *fiber.Ctx) error {
			errTracker.Clear()
			return c.JSON(fiber.Map{"cleared": true})
		})
	}

	// Lexical indexes belong to the process, independent of enabled transports.
	bm25Indexes := bm25.NewIndexRegistry()
	bm25Store := bm25.NewSnapshotStore(*dataDir + "/bm25")
	if colManager.Lazy() {
		if err := bm25Store.RegisterLazy(bm25Indexes); err != nil {
			log.Fatalf("BM25 catalog: %v", err)
		}
	} else if loaded, err := bm25Store.LoadAll(); err != nil {
		log.Printf("BM25 snapshot load failed (%v), starting with empty lexical indexes", err)
	} else {
		for collection, idx := range loaded {
			bm25Indexes.Insert(collection, idx)
		}
		if len(loaded) > 0 {
			log.Printf("loaded %d BM25 lexical indexes from disk", len(loaded))
		}
	}

	stopBM25Autosave := bm25Store.StartAutosave(context.Background(), bm25Indexes, 5*time.Minute)

	// Standalone deployments never had a WAL compaction trigger (Checkpoint
	// was gRPC/Raft-only) — compact after 512 MiB of appended growth, checked
	// periodically. Large live WALs are the baseline after boot, so they are
	// not pointlessly rewritten every 15 minutes.
	background, cancelBackground := context.WithCancel(context.Background())
	defer cancelBackground()
	var maintenance sync.WaitGroup
	maintenance.Go(func() {
		check := func() {
			n, err := colManager.CheckpointIfWALExceeds(512 << 20)
			if err != nil {
				log.Printf("[checkpoint] %v", err)
				return
			}
			if n > 0 {
				log.Printf("[checkpoint] compacted %d oversized collection WAL(s)", n)
			}
		}
		// Lazy collections have no appended growth before the first request.
		if !colManager.Lazy() {
			check()
		}
		ticker := time.NewTicker(15 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-background.Done():
				return
			case <-ticker.C:
				check()
			}
		}
	})

	var llmCache llmcache.LLMCacher
	var llmProvider llm.Provider
	var adaptiveWeights *router.AdaptiveWeights
	if !personalCore {
		// LLM response cache — eliminates redundant LLM calls for identical inputs
		// PersistentCache: survives restarts via append-only JSONL file
		cachePath := *dataDir + "/llm_cache.jsonl"
		if pc, err := llmcache.NewPersistent(10000, cachePath); err != nil {
			log.Printf("LLM cache persistence failed (%v), using in-memory only", err)
			llmCache = llmcache.New(10000, 0)
		} else {
			llmCache = pc
			defer pc.Close()
		}

		// LLM provider + Langfuse + outbound rate-limit are all driven by env
		// vars; bootstrap.go owns the wiring so this file stays scannable.
		llmProvider = initLLMProvider()
		adaptiveWeights = router.NewAdaptiveWeights(pgDB, 0.1)
	}

	// Shared background-pipeline registry. Must be the same *runreg.Registry
	// for both REST and MCP so a cognify run started via /api/v1/cognify is
	// visible to MCP's cognify_status, and vice versa.
	runs := runreg.New()
	// Background janitor: evict terminal (COMPLETED / FAILED) runs older
	// than 1h every 10m. Without this the registry grows unbounded for the
	// lifetime of the process (M3 from the 20.04 review). Active RUNNING
	// entries are always kept — a stuck run is a bug we want to preserve.
	var runsJanitorStop func()
	if !personalCore {
		runsJanitorStop = runs.StartJanitor(10*time.Minute, time.Hour)
	}

	// Shared embedding client (T3). Replaces 20+ per-request embed.NewClient()
	// calls in http handlers. Personal keeps separate pools for background work.
	// Handlers needing non-default params (custom endpoint/model/batchSize, e.g.
	// reembed migration, per-collection dual-search, gRPC request-driven params)
	// still construct their own client.
	sharedEmbed := embed.NewClient(embedEndpoint, embedModel, 16, 3)
	if personalWorker() {
		sharedEmbed = sharedEmbed.WithoutRedirects()
	}
	if *embedQueryAlias {
		sharedEmbed = sharedEmbed.WithQueryAlias()
	}
	sharedEmbed, err = sharedEmbed.WithCollectionRoutes(os.Getenv("LEVARA_EMBEDDING_ROUTES"), embcontract.FromEnv(embedModel, *dim, "cosine"))
	if err != nil {
		log.Fatalf("configure embedding routes: %v", err)
	}
	// P4 embedder QoS: one admission gate, foreground (search/recall) keeps
	// queue priority. LEVARA_EMBED_BG_CONCURRENCY (default 2) limits batches
	// within each background EmbedTexts call; the gate bounds admitted calls.
	// Already admitted calls finish before waiting foreground can proceed.
	var embedGate *embed.PriorityGate
	if personalWorker() {
		embedGate = embed.NewPersonalPriorityGate()
	} else {
		embedGate = embed.NewPriorityGate(embedderGateCapacity())
	}

	// Shared search-strategy registry (T5) — owned by main so tests can
	// substitute strategies without touching NewDefaultStrategyRegistry.
	var searchStrategies *vectorHttp.StrategyRegistry
	if !personalCore {
		searchStrategies = vectorHttp.NewDefaultStrategyRegistry()
	}
	rerankCfg := rerankConfigFromEnv()
	workspaceWatcher := vectorHttp.NewWorkspaceWatchState()

	// Optional enterprise audit-export adapter (Phase 4A). When enabled it sits
	// in the WorkspaceAuditSink slot the workspace handlers already mirror
	// sanitized events into — pluggable without editing those handlers. Shared
	// (concurrency-safe) across the REST and MCP configs; drained on shutdown.
	var wsAuditSink audit.EventSink
	if wsAuditExporter := initWorkspaceAuditExporter(*dataDir, srvLog); wsAuditExporter != nil {
		// Compliance note (finding L8, 2026-09-03 review): the exporter is
		// non-blocking by design and drops events under sustained
		// backpressure. Treat it as best-effort observability, not a
		// durable compliance sink.
		srvLog.Warn("workspace audit export is best-effort; events may be dropped under backpressure", nil)
		wsAuditSink = wsAuditExporter
		defer wsAuditExporter.Close()
	}
	var stopRetention func()
	mcpPrimaryAudit := initMCPAuditSink(*mcpAuditPath, srvLog)
	if closer, ok := mcpPrimaryAudit.(interface{ Close() error }); ok {
		defer func() {
			if err := closer.Close(); err != nil {
				result = errors.Join(result, fmt.Errorf("primary audit log: %w", err))
			}
		}()
	}
	var mcpAuditReadModel *audit.ReadModel
	var memoryIndexOutbox *memoryindex.Store
	if pgDB != nil {
		if store, err := memoryindex.NewStore(pgDB); err != nil {
			srvLog.Warn("memory_index_outbox_init_failed", map[string]any{"err": err.Error()})
		} else {
			memoryIndexOutbox = store
			if sharedEmbed.RoutingEnabled() {
				store.SetEncoderResolver(func(collection string) (string, int, error) {
					sidecar := "_memories"
					if collection != "" {
						sidecar += "_" + collection
					}
					client, err := sharedEmbed.ForCollection(colManager, sidecar)
					if err != nil {
						return "", 0, err
					}
					return client.Model(), client.Contract().Dim, nil
				})
			}
		}
		if mcpPrimaryAudit != nil {
			if readModel, err := audit.NewReadModel(pgDB, 32768); err != nil {
				srvLog.Warn("mcp_audit_read_model_init_failed", map[string]any{"err": err.Error()})
			} else {
				mcpAuditReadModel = readModel
				if *mcpAuditPath != "" && *mcpAuditPath != "-" {
					maintenance.Go(func() {
						if imported, importErr := readModel.ImportDir(background, *mcpAuditPath); importErr != nil {
							srvLog.Warn("mcp_audit_import_failed", map[string]any{"err": importErr.Error()})
						} else if background.Err() == nil {
							srvLog.Info("mcp_audit_import_complete", map[string]any{"events_scanned": imported})
						}
					})
				}
				retentionDays := 90
				if raw := os.Getenv("MCP_AUDIT_READ_MODEL_RETENTION_DAYS"); raw != "" {
					if parsed, parseErr := strconv.Atoi(raw); parseErr == nil && parsed > 0 {
						retentionDays = parsed
					}
				}
				stopRetention = readModel.StartRetention(retentionDays)
			}
		}
	}
	var mcpAuditSink audit.MultiSink
	if mcpPrimaryAudit != nil {
		mcpAuditSink = append(mcpAuditSink, mcpPrimaryAudit)
	}
	if mcpAuditReadModel != nil {
		mcpAuditSink = append(mcpAuditSink, mcpAuditReadModel)
	}
	auditWebhookCfg, err := auditWebhookFromEnv(os.Getenv)
	if err != nil {
		log.Fatalf("audit webhook configuration: %v", err)
	}
	auditWebhook, err := startAuditWebhook(context.Background(), pgDB, string(vectorHttp.GetDBProvider()), auditWebhookCfg, prometheus.DefaultRegisterer, func(error) { srvLog.Warn("audit webhook admission or delivery failed; inspect spool metrics", nil) })
	if err != nil {
		log.Fatalf("audit webhook initialization: %v", err)
	}
	var stopAuditWebhook func()
	if auditWebhook != nil {
		stopAuditWebhook = auditWebhook.stop
		mcpAuditSink = append(mcpAuditSink, auditWebhook.sink)
		legacyWorkspaceAudit := wsAuditSink
		wsAuditSink = audit.EventSinkFunc(func(e audit.Event) {
			auditWebhook.sink.LogEvent(e)
			if legacyWorkspaceAudit != nil {
				legacyWorkspaceAudit.LogEvent(e)
			}
		})
	}

	var activeMCPAudit audit.Sink
	if len(mcpAuditSink) > 0 {
		activeMCPAudit = mcpAuditSink
	}
	var backgroundEmbed *embed.Client
	if !personalCore || embedEndpoint != "" {
		backgroundEmbed = sharedEmbed.WithPriorityGate(embedGate).WithBackground()
		if personalWorker() {
			backgroundEmbed = backgroundEmbed.WithIsolatedTransport().WithConcurrency(1)
		} else {
			backgroundEmbed = backgroundEmbed.WithConcurrency(embedderBackgroundConcurrency())
		}
	}
	startBackground := func(job func(context.Context)) {
		maintenance.Go(func() { job(background) })
	}
	apiCfg := vectorHttp.APIConfig{
		PersonalCore:               personalCore,
		StartBackground:            startBackground,
		PostgresDSN:                pgDSN,
		StoragePath:                *dataDir + "/uploads",
		WorkspacePath:              *dataDir + "/workspace",
		JWTSecret:                  authCfg.JWTSecret,
		RequireAuth:                *requireAuth,
		Version:                    GitSHA,
		SyncToken:                  os.Getenv("LEVARA_TOKEN"),
		SyncRemoteURL:              os.Getenv("LEVARA_SYNC_REMOTE_URL"),
		WorkspaceWatcher:           workspaceWatcher,
		EmbedEndpoint:              embedEndpoint,
		EmbedModel:                 embedModel,
		EmbedClient:                sharedEmbed.WithPriorityGate(embedGate),
		EmbedClientBackground:      backgroundEmbed,
		Collections:                colManager,
		Neo4jCfg:                   vizCfg,
		DB:                         pgDB,
		BM25Indexes:                bm25Indexes,
		BM25Store:                  bm25Store,
		LLMCache:                   llmCache,
		LLMProvider:                llmProvider,
		ErrorTracker:               errTracker,
		FileStorage:                fileStore,
		Logger:                     srvLog,
		RerankEndpoint:             rerankCfg.Endpoint,
		RerankModel:                rerankCfg.Model,
		RerankTimeoutMs:            rerankCfg.TimeoutMs,
		RerankBudgetMs:             rerankCfg.BudgetMs,
		RerankScoreGapThreshold:    rerankCfg.ScoreGapThreshold,
		StructuredExtractEndpoint:  *structuredExtractEndpoint,
		StructuredExtractTimeoutMs: *structuredExtractTimeoutMs,
		AdaptiveWeights:            adaptiveWeights,
		Runs:                       runs,
		SearchStrategies:           searchStrategies,
		WorkspaceAuditSink:         wsAuditSink,
		MCPAudit:                   activeMCPAudit,
		MCPAuditReadModel:          mcpAuditReadModel,
		MemoryIndexOutbox:          memoryIndexOutbox,
	}

	var grpcSvc *vectorGrpc.Service
	if *grpcPort > 0 {
		grpcSvc = vectorGrpc.NewServiceWithBM25(colManager, c, *dim, bm25Indexes)
		grpcSvc.SetIngestStorage(*dataDir+"/uploads", fileStore)
		grpcSvc.SetIngestMetadata(pgDB, *requireAuth, vectorHttp.SQLRewriter())
		grpcSvc.SetBM25Store(bm25Store)
		grpcSvc.SetEmbedDefaults(sharedEmbed.WithPriorityGate(embedGate), embedEndpoint, embedModel)
		grpcSvc.SetDocumentCognify(
			func(ctx context.Context, actor accesspkg.MetadataActor, req *pb.DocumentCognifyReq) (string, error) {
				return vectorHttp.StartGRPCDocumentCognify(ctx, apiCfg, actor, req)
			},
			func(ctx context.Context, actor accesspkg.MetadataActor, runID string, send func(*pb.DocumentCognifyStatus) error) error {
				return vectorHttp.WatchGRPCDocumentCognify(ctx, apiCfg, actor, runID, send)
			})
	}
	vectorHttp.RegisterAPI(api, apiCfg)

	mcpCfg := vectorHttp.APIConfig{
		PersonalCore:               personalCore,
		StartBackground:            startBackground,
		StoragePath:                *dataDir + "/uploads",
		FileStorage:                fileStore,
		EmbedEndpoint:              embedEndpoint,
		EmbedModel:                 embedModel,
		EmbedClient:                sharedEmbed.WithPriorityGate(embedGate),
		WorkspacePath:              *dataDir + "/workspace",
		JWTSecret:                  authCfg.JWTSecret,
		RequireAuth:                *requireAuth,
		Version:                    GitSHA,
		SyncToken:                  os.Getenv("LEVARA_TOKEN"),
		SyncRemoteURL:              os.Getenv("LEVARA_SYNC_REMOTE_URL"),
		WorkspaceWatcher:           workspaceWatcher,
		Collections:                colManager,
		DB:                         pgDB,
		BM25Indexes:                bm25Indexes,
		BM25Store:                  bm25Store,
		LLMCache:                   llmCache,
		LLMProvider:                llmProvider,
		RerankEndpoint:             rerankCfg.Endpoint,
		RerankModel:                rerankCfg.Model,
		RerankTimeoutMs:            rerankCfg.TimeoutMs,
		RerankBudgetMs:             rerankCfg.BudgetMs,
		RerankScoreGapThreshold:    rerankCfg.ScoreGapThreshold,
		StructuredExtractEndpoint:  *structuredExtractEndpoint,
		StructuredExtractTimeoutMs: *structuredExtractTimeoutMs,
		Runs:                       runs,
		MCPAudit:                   activeMCPAudit,
		MCPAuditReadModel:          mcpAuditReadModel,
		MemoryIndexOutbox:          memoryIndexOutbox,

		WorkspaceAuditSink: wsAuditSink,
		OIDCBearer:         oidcAuth, // nil unless LEVARA_OIDC_JWKS_URL set
		AuthCookieOrigins:  authCfg.CookieOrigins,
	}

	if !personalCore {
		mcpCfg.MCPAgentBucket = metrics.NewUserBucket(20, time.Minute)
	}
	if personalWorker() {
		if memoryIndexOutbox == nil {
			log.Fatal("personal memory index outbox unavailable")
		}
		memoryIndexOutbox.Paused = embedEndpoint == ""
		memoryIndexOutbox.RearmRunning = true
		memoryIndexOutbox.IndexDuty = intEnv("LEVARA_PERSONAL_INDEX_DUTY", 0)
		if memoryIndexOutbox.IndexDuty > 0 || memoryIndexOutbox.Paused {
			if err := memoryIndexOutbox.PrepareWrites(); err != nil {
				log.Fatalf("personal index statements: %v", err)
			}
		}
		colManager.SetSearchResultFilter(personalMemoryFilter(pgDB))
		if !memoryIndexOutbox.Paused {
			if err := checkPersonalPendingEncoder(pgDB, embedModel, *dim); err != nil {
				log.Fatal(err)
			}
			if err := resumePersonalIndex(pgDB); err != nil {
				log.Fatalf("personal memory index recovery: %v", err)
			}
		}
		resolve, err := personalEvidenceResolver()
		if err != nil {
			log.Fatalf("personal evidence: %v", err)
		}
		mcpCfg.PersonalEvidence = resolve
	}

	if personalWorker() && colManager.Lazy() {
		mcpCfg.PersonalMemoryWriter = make(chan struct{}, 1)
		if !memoryIndexOutbox.Paused {
			mcpCfg.PersonalMemoryReady = make(chan struct{}, 1)
			if memoryIndexWorkerCount() == 1 {
				memoryIndexOutbox.SetCommitSignal(sqlRuntime.indexCommits)
			}
		}
	}
	// MCP (Model Context Protocol) server — JSON-RPC 2.0 for AI agent integration
	vectorHttp.RegisterMCPAPI(app, mcpCfg)
	if err := vectorHttp.RegisterA2ATaskEvidence(app, api, mcpCfg, a2aOrigin); err != nil {
		return fmt.Errorf("A2A task evidence: %w", err)
	}
	if !creating || !personalCore {
		vectorHttp.StartConsolidationRecovery(mcpCfg)
	}
	memoryWorkerCfg := mcpCfg
	memoryWorkerCfg.EmbedClient = backgroundEmbed
	stopIndex := vectorHttp.StartMemoryIndexWorker(memoryWorkerCfg, memoryIndexWorkerInterval(), memoryIndexWorkerCount())
	stopMemoryIndexWorker := func() {
		stopIndex()
		if sqlRuntime.stopCheckpoints != nil {
			sqlRuntime.stopCheckpoints()
		}
	}
	var stopJanitor, stopTasks func()

	// Opt-in background memory-consolidation janitor. Off unless
	// CONSOLIDATION_INTERVAL is a positive Go duration (e.g. "30m"). Sweeps
	// every non-internal collection against its own _memories_<c> sidecar.
	if v := os.Getenv("CONSOLIDATION_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			// DefaultConfig.MaxLLMCalls is per-collection; this caps total LLM
			// calls across the whole sweep (0/unset = unbounded).
			sweepBudget := intEnv("CONSOLIDATION_MAX_LLM_CALLS_PER_SWEEP", 0)
			stopJanitor = consolidate.StartJanitor(background, mcp.NewConsolidationRunner(vectorHttp.NewMCPDeps(mcpCfg), sweepBudget), d)
			log.Printf("consolidation janitor enabled (interval=%s, max_llm_calls_per_sweep=%d)", d, sweepBudget)
		} else {
			log.Printf("CONSOLIDATION_INTERVAL=%q invalid; janitor disabled", v)
		}
	}

	// Autonomous task worker (backlog B2) — off by default. When enabled it
	// advances auto_run tasks through the SAME MCP task_step CAS path as
	// external hosts; kill-switch = process exit (leases expire naturally).
	if taskWorkerEnabled() && pgDB != nil {
		worker := mcp.NewTaskWorker(vectorHttp.NewMCPDeps(mcpCfg), vectorHttp.NewTaskExecutor(mcpCfg), mcp.TaskWorkerConfig{})
		worker.Start(background)
		stopTasks = worker.StopAndWait
		log.Printf("autonomous task worker enabled (actor=levara:task-worker)")
	}

	var stopWorkspaceIndexWorker func()
	if workspaceIndexWorkerEnabled() {
		stopWorkspaceIndexWorker = vectorHttp.StartWorkspaceIndexWorker(context.Background(), apiCfg, vectorHttp.WorkspaceIndexWorkerOptions{
			Interval:    durationEnv("LEVARA_WORKSPACE_INDEX_WORKER_INTERVAL", 2*time.Second),
			Backoff:     durationEnv("LEVARA_WORKSPACE_INDEX_WORKER_BACKOFF", 5*time.Second),
			MaxAttempts: intEnv("LEVARA_WORKSPACE_INDEX_WORKER_MAX_ATTEMPTS", 3),
		})
		log.Printf("workspace index worker enabled for %s", apiCfg.WorkspacePath)
	}

	var stopWorkspaceWatcher func()
	if workspaceWatchEnabled() {
		stopWorkspaceWatcher = vectorHttp.StartWorkspaceWatcher(context.Background(), apiCfg, vectorHttp.WorkspaceWatchOptions{
			Interval:      durationEnv("LEVARA_WORKSPACE_WATCH_INTERVAL", 2*time.Second),
			Debounce:      durationEnv("LEVARA_WORKSPACE_WATCH_DEBOUNCE", 1500*time.Millisecond),
			ChunkStrategy: os.Getenv("LEVARA_WORKSPACE_WATCH_CHUNK_STRATEGY"),
			MinChunkChars: intEnv("LEVARA_WORKSPACE_WATCH_MIN_CHARS", 0),
			MaxChunkChars: intEnv("LEVARA_WORKSPACE_WATCH_MAX_CHARS", 0),
			AsyncIndex:    workspaceWatchAsyncIndexEnabled(),
		})
		log.Printf("workspace watcher enabled for %s", apiCfg.WorkspacePath)
		if workspaceWatchAsyncIndexEnabled() {
			log.Printf("workspace watcher async indexing enabled; start LEVARA_WORKSPACE_INDEX_WORKER=1 to process queued jobs")
		}
	}

	if !personalCore {
		// Cache stats endpoint
		api.Get("/cache/stats", func(c *fiber.Ctx) error {
			return c.JSON(llmCache.Stats())
		})
	}
	toolsetName, toolsetSource := vectorHttp.EffectiveMCPToolsetName()
	log.Printf("MCP server registered at POST /mcp (%d tools, mode=%s, source=%s)",
		len(mcp.ToolDescriptorsForMode(toolsetName)), toolsetName, toolsetSource)

	if !personalCore {
		// Detailed /health/details with per-dependency probes lives in
		// bootstrap.go.
		registerHealthDetails(app, healthDeps{
			port:           *port,
			grpcPort:       *grpcPort,
			dim:            *dim,
			dbProvider:     string(vectorHttp.GetDBProvider()),
			storageBackend: storageBackend,
			storagePath:    storagePath,
			pgDB:           pgDB,
			neo4jURL:       *neo4jURL,
			neo4jUser:      *neo4jUser,
			neo4jPassword:  *neo4jPassword,
			neo4jDatabase:  *neo4jDatabase,
			embedEndpoint:  embedEndpoint,
			embedModel:     embedModel,
			rerankEndpoint: rerankCfg.Endpoint,
			rerankModel:    rerankCfg.Model,
			llmProvider:    llmProvider,
			colManager:     colManager,
		})
	}

	// gRPC server (v1 + v2) starts in a goroutine. nil when disabled.
	grpcServer := startGRPCServer(*grpcHost, *grpcPort, authCfg.JWTSecret, *requireAuth, accesspkg.SQLPolicy{DB: pgDB, Q: vectorHttp.SQLRewriter()}, grpcSvc)

	// Optional LLM proxy on its own port.
	stopProxy := startLLMProxyIfConfigured(*llmProxyPort, *llmUpstream, *dataDir, nodeID, *llmCacheSize, *llmMaxInflight)
	defer stopProxy()

	// Start replica client if joining a primary.
	var stopReplica func()
	if *joinAddr != "" && replServer != nil && replDB != nil {
		stopReplica = startReplicaClient(*joinAddr, nodeID, replDB, colManager)
	}

	addr := net.JoinHostPort(*host, strconv.Itoa(*port))
	mode := "standalone/WAL"
	if !*standalone {
		mode = "raft"
	}
	if *joinAddr != "" {
		mode = "replica"
	}
	log.Printf("Levara listening on HTTP:%d gRPC:%d (dim=%d, shards=%d, mode=%s, node=%s)", *port, *grpcPort, *dim, numShards, mode, nodeID)

	stopIdle := startIdleEviction(*projectIdle, colManager, bm25Indexes)

	// Graceful shutdown — see bootstrap.go for the full close ordering.
	// Both server exits and signals use one ordered drain, before DB.Close.
	waitCognify := vectorHttp.ResumeUnfinishedCognify(background, pgDB,
		vectorHttp.LoopbackCognifyStarter{BaseURL: "http://" + addr, Token: os.Getenv("LEVARA_COGNIFY_RESUME_TOKEN")})
	stopChat := vectorHttp.StartChatSourcesDaemon(background, pgDB, "http://"+addr, apiCfg.RequireAuth)
	var projectionErr error
	shutdown := installGracefulShutdown(app, shards, colManager, pgDB, grpcServer,
		cancelBackground, stopReplica, stopWorkspaceWatcher, stopWorkspaceIndexWorker,
		stopTasks, stopJanitor, stopChat, waitCognify, maintenance.Wait,
		stopIdle, stopBM25Autosave, runsJanitorStop, stopMemoryIndexWorker,
		stopAuditWebhook, stopRetention, func() {
			if mcpCfg.MCPAgentBucket != nil {
				mcpCfg.MCPAgentBucket.Stop()
			}
			if mcpAuditReadModel != nil {
				if err := mcpAuditReadModel.CloseWithError(); err != nil {
					projectionErr = fmt.Errorf("audit SQL projection: %w", err)
				}
			}
		})

	startEmbedKeepAlive(embedEndpoint, embedModel, keepaliveDur)
	listenErr := listenHTTP(app, addr, pgDB)
	closeErr := shutdown()
	if listenErr == nil && closeErr == nil && projectionErr == nil {
		sqlRuntime.history.publish()
	}
	return errors.Join(listenErr, closeErr, projectionErr)
}

// embedderGateCapacity bounds admitted foreground and background EmbedTexts
// calls. Foreground has queue priority but may wait for admitted calls.
func embedderGateCapacity() int {
	if n := envInt("LEVARA_EMBED_GATE_CAPACITY"); n > 0 {
		return n
	}
	return 4
}

// embedderBackgroundConcurrency limits batches within each background call.
// Concurrent calls have separate batch limits; the shared gate admits calls.
func embedderBackgroundConcurrency() int {
	if n := envInt("LEVARA_EMBED_BG_CONCURRENCY"); n > 0 {
		return n
	}
	return 2
}

func envInt(key string) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}

// oidcBearerAuth binds the raw OIDC verifier (pkg/auth) to the identity
// adapter (pkg/access) at the composition root, keeping protocol adapter
// code out of internal/http per the architecture guard (pkg/access
// oidc_test.go).
type oidcBearerAuth struct {
	verifier *vectorAuth.OIDCVerifier
	adapter  accesspkg.OIDCAdapter
}

func (o *oidcBearerAuth) Authenticate(ctx context.Context, token string) (vectorHttp.ExternalPrincipal, error) {
	claims, err := o.verifier.Verify(token)
	if err != nil {
		return vectorHttp.ExternalPrincipal{}, err
	}
	principal, err := o.adapter.ResolveVerified(ctx, accesspkg.OIDCClaims{
		Issuer:      claims.Issuer,
		Subject:     claims.Subject,
		Email:       claims.Email,
		DisplayName: claims.DisplayName,
		Groups:      claims.Groups,
	})
	if err != nil {
		return vectorHttp.ExternalPrincipal{}, err
	}
	return vectorHttp.ExternalPrincipal{UserID: principal.UserID, Email: principal.Email, IssuedAt: claims.IssuedAt, ExpiresAt: claims.ExpiresAt}, nil
}
