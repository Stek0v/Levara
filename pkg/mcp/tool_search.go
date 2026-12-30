package mcp

// Vector + hybrid search tool. Migrated from internal/http during
// F-4 wave 3k. Drives *pipeline.SearchPipeline (abstracted behind the
// SearchPipeline interface on Deps) with one of five strategies
// picked from a small flag matrix, then applies dedup + metadata
// post-filter + topK cap before marshaling the JSON response.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/stek0v/levara/pipeline"
	"github.com/stek0v/levara/pkg/bm25"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/graph"
	"github.com/stek0v/levara/pkg/graphrank"
	"github.com/stek0v/levara/pkg/router"
)

// SearchAccess is supplied by the authenticated transport. Missing callbacks
// retain the legacy dataset policy for independent pipeline clients.
type SearchAccess struct {
	Filter          func(context.Context, []pipeline.ScoredResult) ([]pipeline.ScoredResult, error)
	ReadFence       func(context.Context, func(context.Context) error) error
	GlobalGraph     bool
	WorkspaceScoped bool
}
type searchAccessKey struct{}

func WithSearchAccess(ctx context.Context, access SearchAccess) context.Context {
	return context.WithValue(ctx, searchAccessKey{}, access)
}
func filterSearchAccess(ctx context.Context, results []pipeline.ScoredResult, allowedDatasets []string) ([]pipeline.ScoredResult, error) {
	if access, ok := ctx.Value(searchAccessKey{}).(SearchAccess); ok && access.Filter != nil {
		return access.Filter(ctx, results)
	}
	return pipeline.FilterScoredByAllowedDatasets(results, allowedDatasets), nil
}

const (
	// searchDefaultTopK is the result cap when the caller omits top_k.
	searchDefaultTopK = 10
	// searchMetaOverfetchFactor controls how much extra we fetch when a
	// room/tags filter is active. Post-filter discards non-matching
	// rows so we need slack to still return topK.
	searchMetaOverfetchFactor = 3
	// searchDedupThreshold is the cosine threshold for merging near-
	// duplicate results. Matches pre-refactor (0.85).
	searchDedupThreshold = 0.85
	// searchMultiQueryN is the number of rewritten queries the
	// multi-query branch generates per call. Matches pre-refactor.
	searchMultiQueryN = 3
)

// extractQueryEntitiesForSearch finds graph entity names whose
// lowercased `name` matches any whitespace-separated word of the
// query (length > 2, alphanumeric-cleaned). Returns up to 10 names.
// Used by the GRAPH_RERANK branch to feed graphrank.RerankWithGraph.
// Port of internal/http's extractQueryEntities.
func extractQueryEntitiesForSearch(ctx context.Context, deps Deps, query string) []string {
	db := deps.DB()
	if db == nil || query == "" {
		return nil
	}
	words := strings.Fields(strings.ToLower(query))
	var conditions []string
	var args []any
	for i, w := range words {
		cleaned := strings.TrimFunc(w, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		if len([]rune(cleaned)) > 2 {
			conditions = append(conditions, fmt.Sprintf("LOWER(name) LIKE $%d", i+1))
			args = append(args, "%"+cleaned+"%")
		}
	}
	if len(conditions) == 0 {
		return nil
	}
	rows, err := db.QueryContext(ctx,
		deps.Q(fmt.Sprintf("SELECT name FROM graph_nodes WHERE %s LIMIT 10", strings.Join(conditions, " OR "))),
		args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			names = append(names, n)
		}
	}
	return names
}

// searchArgs captures all flag and parameter parsing for ToolSearch.
// Kept as a struct so the decision logic (mode gating, routing,
// type→flag mapping) stays testable without touching infrastructure.
type searchArgs struct {
	query         string
	searchType    string
	mode          string
	collection    string
	topK          int
	roomFilter    string
	tagFilters    []string
	doRerank      bool
	doParentChild bool
	doMultiQuery  bool
	doDedup       bool
	doGraphRerank bool
	vectorWeight  float64
	bm25Weight    float64
}

// parseSearchArgs pulls values from the args map, applying the
// pre-refactor defaults. Does NOT apply mode gating or AUTO routing —
// those touch deployment state (router.Capabilities).
func parseSearchArgs(args map[string]any) searchArgs {
	out := searchArgs{
		searchType:   "AUTO",
		mode:         "auto",
		topK:         searchDefaultTopK,
		doDedup:      true, // enabled by default
		vectorWeight: 1.0,
		bm25Weight:   1.0,
	}
	out.query, _ = args["search_query"].(string)
	if st, _ := args["search_type"].(string); st != "" {
		out.searchType = strings.ToUpper(strings.TrimSpace(st))
	}
	if tk, ok := numericArg(args["top_k"]); ok && tk > 0 {
		out.topK = int(tk)
	}
	out.collection, _ = args["collection"].(string)
	out.roomFilter, _ = args["room"].(string)
	if rawTags, ok := args["tags"].([]any); ok {
		for _, t := range rawTags {
			if s, ok := t.(string); ok && s != "" {
				out.tagFilters = append(out.tagFilters, s)
			}
		}
	}
	out.doRerank, _ = args["rerank"].(bool)
	out.doParentChild, _ = args["parent_child"].(bool)
	out.doMultiQuery, _ = args["multi_query"].(bool)
	if dd, ok := args["dedup"].(bool); ok {
		out.doDedup = dd
	}
	out.doGraphRerank, _ = args["graph_rerank"].(bool)
	if w, ok := numericArg(args["vector_weight"]); ok {
		out.vectorWeight = w
	}
	if w, ok := numericArg(args["bm25_weight"]); ok {
		out.bm25Weight = w
	}
	if m, _ := args["mode"].(string); m != "" {
		out.mode = strings.ToLower(strings.TrimSpace(m))
	}
	return out
}

func numericArg(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// applyTypeFlags maps the (possibly routed) search_type into the
// corresponding feature flag. The flag is ORed with args-derived
// flags — a tool call with both rerank:true and search_type=BASIC
// still reranks.
func applyTypeFlags(searchType string, a *searchArgs) {
	switch strings.ToUpper(searchType) {
	case "PARENT_CHILD":
		a.doParentChild = true
	case "MULTI_QUERY":
		a.doMultiQuery = true
	case "RERANK":
		a.doRerank = true
	case "GRAPH_RERANK":
		a.doGraphRerank = true
	}
}

func isLexicalSearchType(searchType string) bool {
	return strings.ToUpper(searchType) == "CHUNKS_LEXICAL"
}

func isHybridSearchType(searchType string) bool {
	switch strings.ToUpper(searchType) {
	case "HYBRID", "WEIGHTED_HYBRID":
		return true
	default:
		return false
	}
}

func searchNeedsVector(a searchArgs) bool {
	return !isLexicalSearchType(a.searchType)
}

// ToolSearch runs vector, lexical, or hybrid search (+ optional rerank / graph /
// multi-query variants for vector search) and returns a JSON payload with the
// top results plus routing metadata.
//
// High-level flow:
//  1. Parse and validate supported retrieval types and modes.
//  2. If search_type is AUTO/FEELING_LUCKY, consult the router with
//     the deployment's capabilities and keep implemented retrieval candidates.
//  3. Build a SearchPipeline via Deps when the selected strategy needs vectors.
//     nil → "embedding not configured" short-circuit for vector strategies.
//  4. For each collection (configured filter or all), dispatch on the
//     flag combination and execute the matching strategy.
//  5. Apply room/tags filters before dedup (when enabled) and the topK cap.
//  6. Marshal results + routing metadata to JSON.
func ToolSearch(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	a := parseSearchArgs(args)
	if a.query == "" {
		return ToolResult{
			Content: []Content{{Type: "text", Text: "Error: 'search_query' required"}},
			IsError: true,
		}
	}

	if a.searchType == "" {
		a.searchType = "AUTO"
	}
	if a.searchType == "BM25" {
		a.searchType = "CHUNKS_LEXICAL"
	}
	switch a.searchType {
	case "AUTO", "FEELING_LUCKY", "CHUNKS", "BASIC", "CHUNKS_LEXICAL", "HYBRID", "WEIGHTED_HYBRID", "PARENT_CHILD", "MULTI_QUERY", "RERANK", "GRAPH_RERANK", "PRECISE":
	default:
		return toolError("unsupported search_type: " + a.searchType)
	}
	switch a.mode {
	case "", "auto", "full", "rag":
	default:
		return toolError("unsupported search mode: " + a.mode)
	}

	// AUTO / FEELING_LUCKY → consult router.
	var routingInfo *router.Decision
	upper := strings.ToUpper(a.searchType)
	if upper == "AUTO" || upper == "FEELING_LUCKY" {
		caps := deps.SearchCapabilities(a.collection)
		d := router.Route(a.query, caps)
		// The shared router also serves REST generation/graph handlers.
		// MCP retains only candidates it can actually dispatch.
		candidates := []router.Alternative{{SearchType: d.SearchType, Score: d.Confidence}}
		candidates = append(candidates, d.Alternatives...)
		selected := router.Alternative{SearchType: "CHUNKS", Score: 0.1}
		var supported []router.Alternative
		for _, candidate := range candidates {
			switch candidate.SearchType {
			case "CHUNKS", "CHUNKS_LEXICAL", "HYBRID":
				supported = append(supported, candidate)
				if candidate.Score > selected.Score {
					selected = candidate
				}
			}
		}
		if selected.SearchType != d.SearchType {
			d.Reason = "MCP retrieval fallback; " + d.SearchType + " is unavailable"
		}
		d.SearchType, d.Confidence = selected.SearchType, selected.Score
		d.Alternatives = nil
		for _, candidate := range supported {
			if candidate.SearchType != selected.SearchType {
				d.Alternatives = append(d.Alternatives, candidate)
			}
		}
		routingInfo = &d
		a.searchType = d.SearchType
	}

	precise := a.searchType == "PRECISE"
	if precise {
		if a.doParentChild || a.doGraphRerank || a.doMultiQuery {
			return toolError("PRECISE cannot be combined with parent_child, graph_rerank or multi_query")
		}
		a.doRerank = false // PRECISE has its own endpoint and ranks once across collections.
	}
	applyTypeFlags(a.searchType, &a)
	if access, ok := ctx.Value(searchAccessKey{}).(SearchAccess); ok && !access.GlobalGraph {
		a.doGraphRerank = false
	}

	var sp SearchPipeline
	if searchNeedsVector(a) {
		sp = deps.NewSearchPipeline(a.doRerank)
	}
	hybridFallback := isHybridSearchType(a.searchType) && sp == nil
	if hybridFallback {
		a.searchType = "CHUNKS_LEXICAL"
		a.doRerank = false
	}
	if searchNeedsVector(a) && sp == nil {
		if precise {
			return toolError("precise search requires vector retrieval")
		}
		return ToolResult{Content: []Content{{
			Type: "text",
			Text: "No results (embedding service not configured)",
		}}}
	}

	// Report the branch selected by the existing precedence, including
	// degraded feature flags, without changing retrieval or ACL fences.
	effectiveType := a.searchType
	switch {
	case precise, isLexicalSearchType(a.searchType), isHybridSearchType(a.searchType):
	case a.doParentChild:
		effectiveType = "PARENT_CHILD"
	case a.doMultiQuery && deps.LLMProvider() != nil:
		effectiveType = "MULTI_QUERY"
	case a.doRerank && sp.RerankEnabled():
		effectiveType = "RERANK"
	case a.doGraphRerank && deps.DB() != nil:
		effectiveType = "GRAPH_RERANK"
	default:
		if a.searchType != "BASIC" {
			effectiveType = "CHUNKS"
		}
	}

	var colls []string
	if a.collection != "" {
		colls = []string{a.collection}
	} else if isLexicalSearchType(a.searchType) {
		colls = deps.ListLexicalCollections()
	} else {
		colls = deps.ListCollections()
	}

	hasMetaFilter := a.roomFilter != "" || len(a.tagFilters) > 0
	fetchK := a.topK
	if hasMetaFilter {
		fetchK *= searchMetaOverfetchFactor
	}
	allowedDatasetIDs := deps.AllowedDatasetIDs(ctx)
	if access, ok := ctx.Value(searchAccessKey{}).(SearchAccess); ok && access.Filter != nil {
		allowedDatasetIDs = nil
	}
	if allowedDatasetIDs != nil && len(allowedDatasetIDs) == 0 {
		if effectiveType == "RERANK" {
			effectiveType = "CHUNKS"
		}
		return jsonResult(map[string]any{
			"search_type": effectiveType,
			"reranked":    false,
			"results":     []any{},
		})
	}

	var results []map[string]any
	var precisePool pipeline.PrecisePool
	wasReranked := false

	if precise {
		var err error
		precisePool, err = collectPreciseCandidates(ctx, deps, sp, colls, a, allowedDatasetIDs)
		if ctx.Err() != nil {
			return toolError("search canceled")
		}
		if errors.Is(err, errPreciseVectorRetrieval) {
			return toolError("precise search vector retrieval failed")
		}
		if err != nil {
			return toolError("search authorization unavailable")
		}
	} else {
		for _, coll := range colls {
			res, reranked, err := runSearchStrategy(ctx, deps, sp, coll, a.query, fetchK, a, allowedDatasetIDs, hybridFallback)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return toolError("search canceled")
			}
			if err != nil {
				return toolError("search authorization unavailable")
			}
			res, err = filterSearchAccess(ctx, res, allowedDatasetIDs)
			if err != nil {
				return toolError("search authorization unavailable")
			}
			if reranked {
				wasReranked = true
			}

			res = filterSearchMetadata(res, a)
			if a.doDedup && len(res) > 1 {
				res = pipeline.DeduplicateResults(res, searchDedupThreshold)
			}

			for _, r := range res {
				if !searchMetadataAllowed(r.Metadata, allowedDatasetIDs) {
					continue
				}
				if hasMetaFilter && !ChunkMetaMatches(r.Metadata, a.roomFilter, a.tagFilters) {
					continue
				}
				results = append(results, map[string]any{
					"id":         r.ID,
					"score":      r.Score,
					"collection": coll,
					"metadata":   string(r.Metadata),
				})
				if len(results) >= a.topK {
					break
				}
			}
			if len(results) >= a.topK {
				break
			}
		}

	}

	if precise && len(precisePool) > 0 {
		rank := func(ctx context.Context) error {
			hits, err := precisePool.Rank(ctx, a.query, a.topK)
			if err != nil {
				return err
			}
			for _, hit := range hits {
				row := precisePool[hit.Index]
				results = append(results, map[string]any{
					"id": row.ID, "collection": row.Collection, "metadata": string(row.Metadata),
					"score": row.Score, "rerank_score": hit.Score, "reranked": true,
				})
			}
			return nil
		}
		var err error
		if access, ok := ctx.Value(searchAccessKey{}).(SearchAccess); ok && access.ReadFence != nil {
			err = access.ReadFence(ctx, rank)
		} else {
			err = rank(ctx)
		}
		if err != nil {
			if ctx.Err() != nil {
				return toolError("search canceled")
			}
			if errors.Is(err, pipeline.ErrPreciseUnavailable) {
				return toolError(pipeline.ErrPreciseUnavailable.Error())
			}
			return toolError("search authorization unavailable")
		}
		wasReranked = true
	}
	response := map[string]any{
		"search_type": effectiveType,
		"reranked":    wasReranked,
	}
	if effectiveType == "RERANK" && !wasReranked {
		effectiveType = "CHUNKS"
		response["search_type"] = effectiveType
	}
	a.searchType = effectiveType
	response["interaction_id"] = recordSearchInteraction(ctx, deps, args, a, results)
	if len(results) == 0 {
		response["results"] = []any{}
	} else {
		response["results"] = results
	}
	if routingInfo != nil {
		if effectiveType != routingInfo.SearchType {
			routingInfo.Reason += "; feature flags selected " + effectiveType
		}
		altStrings := make([]string, 0, len(routingInfo.Alternatives))
		for _, a := range routingInfo.Alternatives {
			altStrings = append(altStrings, a.SearchType)
		}
		response["routing"] = map[string]any{
			"selected_type": effectiveType,
			"reason":        routingInfo.Reason,
			"confidence":    routingInfo.Confidence,
			"alternatives":  altStrings,
			"source":        "routed",
		}
	}

	return jsonResult(response)
}

// A wider approximate search can replace earlier neighbors. Rebuild the pool
// at each depth, preserving first-seen subquery order for a single collection.
func collectPreciseCandidates(ctx context.Context, deps Deps, sp SearchPipeline, colls []string, a searchArgs, allowedDatasets []string) (pipeline.PrecisePool, error) {
	queries := graph.DecomposeQuery(a.query)
	if len(queries) <= 1 {
		queries = []string{a.query}
	}
	var pool pipeline.PrecisePool
	for _, depth := range pipeline.PreciseDepths(a.roomFilter != "" || len(a.tagFilters) > 0) {
		pool = nil
		exhausted := true
		for _, coll := range colls {
			meta := deps.CollectionMeta(coll)
			if meta.Name != coll || meta.Records > depth {
				exhausted = false
			}
			var rows []pipeline.ScoredResult
			byID := make(map[string]int)
			for _, q := range queries {
				res, _, err := runSearchStrategy(ctx, deps, sp, coll, q, depth, a, allowedDatasets, false)
				if err != nil {
					return nil, err
				}
				res, err = filterSearchAccess(ctx, res, allowedDatasets)
				if err != nil {
					return nil, err
				}
				for _, hit := range filterSearchMetadata(res, a) {
					hit.Collection = coll
					if i, ok := byID[hit.ID]; ok {
						if len(colls) > 1 && hit.Score > rows[i].Score {
							rows[i] = hit
						}
						continue
					}
					byID[hit.ID] = len(rows)
					rows = append(rows, hit)
				}
			}
			if a.doDedup {
				rows = pipeline.DeduplicateResults(rows, searchDedupThreshold)
			}
			if len(colls) == 1 {
				if access, ok := ctx.Value(searchAccessKey{}).(SearchAccess); ok && access.GlobalGraph && !access.WorkspaceScoped && len(rows) > 1 {
					rows = searchGraphOrder(ctx, deps, coll, a.query, rows)
				}
				pool = rows[:min(pipeline.PreciseCandidates, len(rows))]
			} else {
				pool.Add(rows)
			}
		}
		if len(pool) == pipeline.PreciseCandidates || exhausted {
			break
		}
	}
	return pool, ctx.Err()
}

func recordSearchInteraction(ctx context.Context, deps Deps, args map[string]any, a searchArgs, results []map[string]any) string {
	id := uuid.NewString()
	db := deps.DB()
	if db == nil {
		return id
	}
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS search_interactions_v2 (id TEXT PRIMARY KEY,session_id TEXT NOT NULL DEFAULT '',owner_id TEXT NOT NULL DEFAULT '',query_fingerprint TEXT NOT NULL,search_type TEXT NOT NULL,collection_name TEXT NOT NULL DEFAULT '',result_ids TEXT NOT NULL DEFAULT '[]',result_count INTEGER NOT NULL DEFAULT 0,zero_result INTEGER NOT NULL DEFAULT 0,used_result_ids TEXT NOT NULL DEFAULT '[]',created_at TEXT NOT NULL)`)
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS implicit_feedback (id TEXT PRIMARY KEY,interaction_id TEXT NOT NULL,previous_interaction_id TEXT NOT NULL DEFAULT '',owner_id TEXT NOT NULL DEFAULT '',signal TEXT NOT NULL,confidence TEXT NOT NULL DEFAULT 'uncertain',created_at TEXT NOT NULL)`)
	session, _ := args["session_id"].(string)
	owner := extractOwnerID(ctx)
	fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(a.query)))
	ids := make([]string, 0, len(results))
	for _, result := range results {
		if value, ok := result["id"].(string); ok {
			ids = append(ids, value)
		}
	}
	rawIDs, _ := json.Marshal(ids)
	used, _ := json.Marshal(args["used_result_ids"])
	now := time.Now().UTC()
	_, _ = db.ExecContext(ctx, deps.Q(`INSERT INTO search_interactions_v2(id,session_id,owner_id,query_fingerprint,search_type,collection_name,result_ids,result_count,zero_result,used_result_ids,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`), id, session, owner, fingerprint, a.searchType, a.collection, string(rawIDs), len(results), len(results) == 0, string(used), now.Format(time.RFC3339Nano))
	if session != "" {
		var previousID, previousFingerprint string
		var previousZero int
		err := db.QueryRowContext(ctx, deps.Q(`SELECT id,query_fingerprint,zero_result FROM search_interactions_v2 WHERE session_id=$1 AND owner_id=$2 AND id<>$3 AND created_at>=$4 ORDER BY created_at DESC LIMIT 1`), session, owner, id, now.Add(-2*time.Minute).Format(time.RFC3339Nano)).Scan(&previousID, &previousFingerprint, &previousZero)
		if err == nil && previousFingerprint != fingerprint {
			signal, confidence := "reformulation", "uncertain"
			if previousZero != 0 && len(results) > 0 {
				signal, confidence = "recovery", "positive"
			}
			_, _ = db.ExecContext(ctx, deps.Q(`INSERT INTO implicit_feedback(id,interaction_id,previous_interaction_id,owner_id,signal,confidence,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`), uuid.NewString(), id, previousID, owner, signal, confidence, now.Format(time.RFC3339Nano))
		}
	}
	return id
}

func searchMetadataAllowed(metadata json.RawMessage, allowedIDs []string) bool {
	if allowedIDs == nil {
		return true
	}
	if len(allowedIDs) == 0 {
		return false
	}
	dsID := searchMetadataDatasetID(metadata)
	if dsID == "" {
		return true
	}
	for _, allowed := range allowedIDs {
		if dsID == allowed {
			return true
		}
	}
	return false
}

func searchMetadataDatasetID(metadata json.RawMessage) string {
	if len(metadata) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(metadata, &m); err != nil {
		return ""
	}
	if dsID, _ := m["dataset_id"].(string); dsID != "" {
		return dsID
	}
	projectID, _ := m["project_id"].(string)
	return projectID
}

var errPreciseVectorRetrieval = errors.New("precise vector retrieval failed")

func terminalSearchError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, embed.ErrGuardRejected) || errors.Is(err, embed.ErrCollectionRoute) || errors.Is(err, pipeline.ErrResultFilterRejected) {
		return err
	}
	return nil
}

// runSearchStrategy dispatches to one of the five search branches
// based on the flag combination. Returns the results and whether a
// rerank actually ran (HYBRID or the explicit rerank branch).
// Errors from the pipeline are swallowed per branch — the caller
// continues to the next collection, matching pre-refactor behavior.
func runSearchStrategy(ctx context.Context, deps Deps, sp SearchPipeline, coll, query string, fetchK int, a searchArgs, allowedDatasetIDs []string, hybridFallback bool) (results []pipeline.ScoredResult, reranked bool, authErr error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	ctx = pipeline.WithSearchResultFilter(ctx, func(_ context.Context, currentCollection string, in []pipeline.ScoredResult) ([]pipeline.ScoredResult, error) {
		// Child chunks may omit parent room/tags; match resolved parents.
		if a.doParentChild && currentCollection == coll+"_child" {
			return in, nil
		}
		return filterSearchMetadata(in, a), nil
	})
	switch {
	case isLexicalSearchType(a.searchType):
		res, err := runLexicalSearch(deps, coll, query, fetchK)
		if terminal := terminalSearchError(ctx, err); terminal != nil {
			return nil, false, terminal
		}
		if hybridFallback && err != nil {
			return nil, false, err
		}
		return res, false, nil
	case isHybridSearchType(a.searchType):
		candidates, err := runHybridSearch(ctx, deps, sp, coll, query, fetchK, a, allowedDatasetIDs)
		if err != nil {
			return nil, false, err
		}
		if !a.doRerank || !sp.RerankEnabled() {
			return candidates, false, nil
		}
		// Preserve filtered fusion order when reranking is skipped/fails.
		fallback := append([]pipeline.ScoredResult(nil), candidates[:min(fetchK, len(candidates))]...)
		filtered, err := filterSearchAccess(ctx, candidates, allowedDatasetIDs)
		if err != nil {
			return nil, false, err
		}
		filtered = filterSearchMetadata(filtered, a)
		if len(filtered) == 0 {
			return nil, false, nil
		}
		rr, ordered := sp.ApplyRerank(ctx, query, filtered, fetchK)
		// Empty output may signal a rejected authorization fence; keep it empty.
		if !rr && len(ordered) > 0 {
			return fallback, false, nil
		}
		return ordered, rr, nil
	case a.doParentChild:
		res, err := sp.SearchByTextParentChild(ctx, coll, query, fetchK)
		if terminal := terminalSearchError(ctx, err); terminal != nil {
			return nil, false, terminal
		}
		if err != nil {
			return nil, false, nil
		}
		return res, false, nil
	case a.doMultiQuery && deps.LLMProvider() != nil:
		res, err := sp.SearchByTextMultiQuery(ctx, coll, query, fetchK,
			deps.LLMProvider(), deps.LLMModel(), searchMultiQueryN)
		if terminal := terminalSearchError(ctx, err); terminal != nil {
			return nil, false, terminal
		}
		if err != nil {
			return nil, false, nil
		}
		return res, false, nil
	case a.doRerank && sp.RerankEnabled():
		// Phase 2.5: overfetch → ACL pre-filter → shared rerank helper.
		// Mirrors internal/http chunksSearch so forbidden chunks never
		// reach the third-party reranker even when the JWT scope hides
		// them from the response.
		overfetch := fetchK * 3
		if overfetch < 10 {
			overfetch = 10
		}
		candidates, err := sp.SearchByText(ctx, coll, query, overfetch)
		if terminal := terminalSearchError(ctx, err); terminal != nil {
			return nil, false, terminal
		}
		if err != nil {
			return nil, false, nil
		}
		filtered, err := filterSearchAccess(ctx, candidates, allowedDatasetIDs)
		if err != nil {
			return nil, false, err
		}
		filtered = filterSearchMetadata(filtered, a)
		if len(filtered) == 0 {
			return nil, false, nil
		}
		rr, ordered := sp.ApplyRerank(ctx, query, filtered, fetchK)
		return ordered, rr, nil
	case a.doGraphRerank && deps.DB() != nil:
		res, err := sp.SearchByText(ctx, coll, query, fetchK)
		if terminal := terminalSearchError(ctx, err); terminal != nil {
			return nil, false, terminal
		}
		if err != nil || len(res) == 0 {
			return res, false, nil
		}
		return searchGraphOrder(ctx, deps, coll, query, res), false, nil
	default:
		res, err := sp.SearchByText(ctx, coll, query, fetchK)
		if terminal := terminalSearchError(ctx, err); terminal != nil {
			return nil, false, terminal
		}
		if err != nil {
			if a.searchType == "PRECISE" {
				return nil, false, fmt.Errorf("%w: %w", errPreciseVectorRetrieval, err)
			}
			return nil, false, nil
		}
		return res, false, nil
	}
}

func searchGraphOrder(ctx context.Context, deps Deps, coll, query string, res []pipeline.ScoredResult) []pipeline.ScoredResult {
	queryEntities := extractQueryEntitiesForSearch(ctx, deps, query)
	if len(queryEntities) == 0 {
		return res
	}
	// Convert to graphrank.ScoredResult, rerank, convert back.
	grRes := make([]graphrank.ScoredResult, len(res))
	for i, r := range res {
		grRes[i] = graphrank.ScoredResult{ID: r.ID, Score: r.Score, Metadata: r.Metadata}
	}
	grReranked := graphrank.RerankWithGraph(ctx, deps.DB(), queryEntities, grRes, graphrank.DefaultConfig())
	for i, r := range grReranked {
		if i >= len(res) {
			break
		}
		res[i] = pipeline.ScoredResult{Collection: coll, ID: r.ID, Score: r.Score, Metadata: r.Metadata}
	}
	return res
}

func filterSearchMetadata(results []pipeline.ScoredResult, a searchArgs) []pipeline.ScoredResult {
	if a.roomFilter == "" && len(a.tagFilters) == 0 {
		return results
	}
	filtered := make([]pipeline.ScoredResult, 0, len(results))
	for _, r := range results {
		if ChunkMetaMatches(r.Metadata, a.roomFilter, a.tagFilters) {
			filtered = append(filtered, r)
		}
	}
	return filtered
}

func runLexicalSearch(deps Deps, coll, query string, fetchK int) ([]pipeline.ScoredResult, error) {
	results, err := deps.LexicalSearch(coll, query, fetchK)
	if err != nil {
		return nil, err
	}
	out := make([]pipeline.ScoredResult, 0, len(results))
	for _, r := range results {
		out = append(out, pipeline.ScoredResult{
			Collection: coll,
			ID:         r.ID,
			Score:      float32(r.Score),
			Metadata:   json.RawMessage(r.Metadata),
		})
	}
	return out, nil
}

func runHybridSearch(ctx context.Context, deps Deps, sp SearchPipeline, coll, query string, fetchK int, a searchArgs, allowedDatasetIDs []string) ([]pipeline.ScoredResult, error) {
	if sp == nil {
		return nil, nil
	}
	fusionK := fetchK * 2
	if fusionK < fetchK {
		fusionK = fetchK
	}
	reranking := a.doRerank && sp.RerankEnabled()
	vectorResults, err := sp.SearchByText(ctx, coll, query, fusionK)
	vectorErr := err
	if terminal := terminalSearchError(ctx, err); terminal != nil {
		return nil, terminal
	}
	if err != nil {
		vectorResults = nil
	}
	lexicalResults, lexicalErr := runLexicalSearch(deps, coll, query, fusionK)
	if terminal := terminalSearchError(ctx, lexicalErr); terminal != nil {
		return nil, terminal
	}
	if lexicalErr != nil {
		lexicalResults = nil
	}
	// Revalidate live authority on each surviving leg before fusion caps it.
	vectorResults, err = filterSearchAccess(ctx, vectorResults, allowedDatasetIDs)
	if err != nil {
		return nil, err
	}
	vectorResults = filterSearchMetadata(vectorResults, a)
	br, err := filteredHybridLexicalResults(ctx, lexicalResults, a, allowedDatasetIDs)
	if err != nil {
		return nil, err
	}
	if vectorErr != nil && lexicalErr != nil {
		return nil, errors.Join(vectorErr, lexicalErr)
	}

	vr := make([]bm25.VectorResult, 0, len(vectorResults))
	for _, r := range vectorResults {
		vr = append(vr, bm25.VectorResult{
			ID:       r.ID,
			Score:    r.Score,
			Metadata: string(r.Metadata),
		})
	}
	var supplemental []bm25.Result
	access, _ := ctx.Value(searchAccessKey{}).(SearchAccess)
	if access.WorkspaceScoped && !reranking && fusionK < bm25.RRFK && len(lexicalResults) >= fusionK &&
		len(vr) > 0 && len(br) > 0 && !hybridLegsOverlap(vr, br) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		deeper, lookupErr := runLexicalSearch(deps, coll, query, bm25.RRFK)
		if terminal := terminalSearchError(ctx, lookupErr); terminal != nil {
			return nil, terminal
		}
		if errors.Is(lookupErr, context.Canceled) || errors.Is(lookupErr, context.DeadlineExceeded) {
			return nil, lookupErr
		}
		if lookupErr == nil {
			supplemental, err = filteredHybridLexicalResults(ctx, deeper, a, allowedDatasetIDs)
			if err != nil {
				return nil, err
			}
		}
	}

	fuseK := fetchK
	if reranking {
		// Retain the union for reranking without changing retrieval budgets.
		fuseK = len(vr) + len(br)
	}
	hybrid := bm25.HybridSearchWithLexicalEvidence(vr, br, supplemental, fuseK, a.vectorWeight, a.bm25Weight)
	out := make([]pipeline.ScoredResult, 0, len(hybrid))
	for _, r := range hybrid {
		out = append(out, pipeline.ScoredResult{
			Collection: coll,
			ID:         r.ID,
			Score:      float32(r.FusedScore),
			Metadata:   json.RawMessage(r.Metadata),
		})
	}
	return out, nil
}

func filteredHybridLexicalResults(ctx context.Context, rows []pipeline.ScoredResult, a searchArgs, allowedDatasetIDs []string) ([]bm25.Result, error) {
	rows, err := filterSearchAccess(ctx, rows, allowedDatasetIDs)
	if err != nil {
		return nil, err
	}
	rows = filterSearchMetadata(rows, a)
	out := make([]bm25.Result, 0, len(rows))
	for _, r := range rows {
		out = append(out, bm25.Result{ID: r.ID, Score: float64(r.Score), Metadata: string(r.Metadata)})
	}
	return out, nil
}

func hybridLegsOverlap(vector []bm25.VectorResult, lexical []bm25.Result) bool {
	ids := make(map[string]struct{}, len(vector))
	for _, r := range vector {
		ids[r.ID] = struct{}{}
	}
	for _, r := range lexical {
		if _, ok := ids[r.ID]; ok {
			return true
		}
	}
	return false
}
