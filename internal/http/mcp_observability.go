// mcp_observability.go — Agent-facing runtime observability MCP tools.
//
// `doctor` and `heartbeat` already cover health checks and recent event
// history. These tools fill the gap between them: a single snapshot of
// live runtime state (`runtime_stats`) and a queryable view of in-flight
// + recent ingestion runs (`ingestion_status`).
package http

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/stek0v/levara/pkg/runreg"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/stek0v/levara/internal/metrics"
	"github.com/stek0v/levara/pkg/governor"
	"github.com/stek0v/levara/pkg/mcp"
)

// toolRuntimeStats returns a compact snapshot of the running instance:
// per-collection record counts and embedding model, dependency
// configuration (embed/llm/rerank/neo4j endpoints + flags), and basic
// process metrics. Read-only and safe to call frequently.
func (h *mcpHandler) toolRuntimeStats(ctx context.Context, args map[string]any) mcpToolResult {
	type collectionEntry struct {
		Name           string `json:"name"`
		Records        int    `json:"records"`
		Dim            int    `json:"dim"`
		Metric         string `json:"metric"`
		EmbeddingModel string `json:"embedding_model"`
		Domain         string `json:"domain,omitempty"`
	}

	var collections []collectionEntry
	totalRecords := 0
	if h.cfg.Collections != nil {
		for _, m := range h.cfg.Collections.ListWithMeta() {
			collections = append(collections, collectionEntry{
				Name:           m.Name,
				Records:        m.RecordCount,
				Dim:            m.EmbeddingDim,
				Metric:         m.DistanceMetric,
				EmbeddingModel: m.EmbeddingModel,
				Domain:         m.Domain,
			})
			totalRecords += m.RecordCount
		}
	}

	llmModel := ""
	llmProvider := ""
	if h.cfg.LLMProvider != nil {
		llmProvider = "configured"
		llmModel = os.Getenv("LLM_MODEL")
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	taskRuntime := map[string]any{"enabled": longHorizonRuntimeEnabled(), "active_tasks": 0, "blocked_tasks": 0, "stuck_leases": 0}
	if h.cfg.DB != nil && longHorizonRuntimeEnabled() {
		var active, blocked, stuck int
		_ = h.cfg.DB.QueryRowContext(ctx, Q(`SELECT COUNT(*) FROM tasks WHERE status IN ('draft','planned','running','validating')`)).Scan(&active)
		_ = h.cfg.DB.QueryRowContext(ctx, Q(`SELECT COUNT(*) FROM tasks WHERE status='blocked'`)).Scan(&blocked)
		_ = h.cfg.DB.QueryRowContext(ctx, Q(`SELECT COUNT(*) FROM task_leases WHERE expires_at<= $1`), time.Now().UTC().Format(time.RFC3339Nano)).Scan(&stuck)
		taskRuntime["active_tasks"], taskRuntime["blocked_tasks"], taskRuntime["stuck_leases"] = active, blocked, stuck
	}

	toolsetName, toolsetSource := EffectiveMCPToolsetName()
	out := map[string]any{
		"collections":        collections,
		"collection_count":   len(collections),
		"total_records":      totalRecords,
		"embed_endpoint":     h.cfg.EmbedEndpoint,
		"embed_model":        h.cfg.EmbedModel,
		"llm_provider":       llmProvider,
		"llm_model":          llmModel,
		"rerank_enabled":     h.cfg.RerankEndpoint != "",
		"rerank_model":       h.cfg.RerankModel,
		"neo4j_enabled":      h.cfg.Neo4jCfg.Neo4jURL != "",
		"goroutines":         runtime.NumGoroutine(),
		"rss_bytes":          governor.ProcessRSS(),
		"heap_alloc_bytes":   ms.HeapAlloc,
		"heap_sys_bytes":     ms.HeapSys,
		"num_gc":             ms.NumGC,
		"snapshot_taken_at":  time.Now().UTC().Format(time.RFC3339),
		"mcp_toolset":        toolsetName,
		"mcp_toolset_source": toolsetSource,
		"mcp_tool_count":     len(mcp.ToolDescriptorsForMode(toolsetName)),
		"task_runtime":       taskRuntime,
	}

	return mcpJSONResult(out)
}

func longHorizonRuntimeEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LEVARA_LONG_HORIZON_RUNTIME"))) {
	case "1", "true", "yes", "on", "enabled":
		return true
	default:
		return false
	}
}

// toolIngestionStatus surfaces in-flight and recently completed
// background pipeline runs (cognify, codify, analyze_commits) from the
// in-memory run registry. Filter by status (RUNNING|COMPLETED|FAILED) or
// limit the result set.
func (h *mcpHandler) toolIngestionStatus(ctx context.Context, args map[string]any) mcpToolResult {
	if h.cfg.Runs == nil {
		return mcpToolResult{Content: []mcpContent{{Type: "text", Text: `{"error":"run registry unavailable"}`}}, IsError: true}
	}

	statusFilter, _ := args["status"].(string)
	limit := 20
	if v, ok := args["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}
	if limit > 100 {
		limit = 100
	}

	ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))
	all := make([]*runreg.Status, 0)
	for _, status := range h.cfg.Runs.Snapshot() {
		if err := authorizeRunStatus(ctx, h.cfg, status); err != nil {
			if errors.Is(err, errSessionForbidden) {
				continue
			}
			return mcpErrorResult("run authorization unavailable")
		}
		all = append(all, status)
	}
	running := 0
	completed := 0
	failed := 0
	filtered := make([]any, 0, len(all))
	for _, s := range all {
		switch s.Status {
		case "RUNNING":
			running++
		case "COMPLETED":
			completed++
		case "FAILED":
			failed++
		}
		if statusFilter != "" && s.Status != statusFilter {
			continue
		}
		if len(filtered) >= limit {
			continue
		}
		filtered = append(filtered, map[string]any{
			"pipeline_run_id":    s.RunID,
			"status":             s.Status,
			"stage":              s.Stage,
			"message":            s.Message,
			"chunks_created":     s.Chunks,
			"entities_extracted": s.Entities,
			"edges_extracted":    s.Edges,
			"elapsed_ms":         s.ElapsedMs,
			"started_at":         s.StartedAt.UTC().Format(time.RFC3339),
		})
	}

	out := map[string]any{
		"summary": map[string]any{
			"total":     len(all),
			"running":   running,
			"completed": completed,
			"failed":    failed,
		},
		"runs": filtered,
	}
	return mcpJSONResult(out)
}

// toolRecentErrors aggregates recent error signals from two sources:
// FAILED background runs in the registry, and doctor heartbeats whose
// payload reported any check with status=fail. Designed to answer
// "what's been going wrong lately?" without grepping logs.
func (h *mcpHandler) toolRecentErrors(ctx context.Context, args map[string]any) mcpToolResult {
	limit := 20
	if v, ok := args["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}
	if limit > 100 {
		limit = 100
	}

	type errorEntry struct {
		Source    string `json:"source"` // "pipeline_run" | "doctor"
		Stage     string `json:"stage,omitempty"`
		Message   string `json:"message"`
		Reference string `json:"reference,omitempty"` // run_id or heartbeat_id
		At        string `json:"at"`
	}

	var entries []errorEntry
	ctx = context.WithValue(ctx, searchActorKey{}, workspaceActorFromMCP(ctx))

	if h.cfg.Runs != nil {
		for _, s := range h.cfg.Runs.Snapshot() {
			if err := authorizeRunStatus(ctx, h.cfg, s); err != nil {
				if errors.Is(err, errSessionForbidden) {
					continue
				}
				return mcpErrorResult("run authorization unavailable")
			}
			if s.Status != "FAILED" {
				continue
			}
			entries = append(entries, errorEntry{
				Source:    "pipeline_run",
				Stage:     s.Stage,
				Message:   s.Message,
				Reference: s.RunID,
				At:        s.StartedAt.UTC().Format(time.RFC3339),
			})
		}
	}

	if h.cfg.DB != nil && globalSearchGraphAllowed(ctx, h.cfg) {
		requireAdminSearchEvidence(ctx)
		rows, err := h.cfg.DB.QueryContext(ctx,
			Q(`SELECT id, payload, created_at FROM heartbeats
			   WHERE event_type = 'doctor' ORDER BY created_at DESC LIMIT $1`), 50)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var id, payload, createdAt string
				if err := rows.Scan(&id, &payload, &createdAt); err != nil {
					continue
				}
				var report struct {
					Status string `json:"status"`
					Checks []struct {
						Name    string `json:"name"`
						Status  string `json:"status"`
						Message string `json:"message"`
					} `json:"checks"`
				}
				if json.Unmarshal([]byte(payload), &report) != nil {
					continue
				}
				for _, ch := range report.Checks {
					if ch.Status != "fail" {
						continue
					}
					entries = append(entries, errorEntry{
						Source:    "doctor",
						Stage:     ch.Name,
						Message:   ch.Message,
						Reference: id,
						At:        createdAt,
					})
				}
			}
		}
	}

	// Already mostly-sorted (registry first, then doctor desc); cap.
	if len(entries) > limit {
		entries = entries[:limit]
	}

	return mcpJSONResult(map[string]any{
		"count":  len(entries),
		"errors": entries,
	})
}

// toolSyncStatus summarizes recent sync events per direction (push|pull)
// from the heartbeats table, preserving reported outcomes and per-type details.
// Missing historical outcome remains unknown, never inferred as success.
func (h *mcpHandler) toolSyncStatus(ctx context.Context, args map[string]any) mcpToolResult {
	if err := authorizeSync(ctx, h.cfg); err != nil {
		return mcpToolResult{Content: []mcpContent{{Type: "text", Text: err.Error()}}, IsError: true}
	}
	if h.cfg.DB == nil {
		return mcpToolResult{Content: []mcpContent{{Type: "text", Text: `{"error":"no database configured"}`}}, IsError: true}
	}

	limit := 10
	if v, ok := args["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}
	if limit > 50 {
		limit = 50
	}

	rows, err := h.cfg.DB.QueryContext(ctx,
		Q(`SELECT id, payload, created_at FROM heartbeats
		   WHERE event_type = 'sync' ORDER BY created_at DESC LIMIT $1`), limit)
	if err != nil {
		return mcpToolResult{Content: []mcpContent{{Type: "text", Text: `{"error":"sync heartbeats query failed"}`}}, IsError: true}
	}
	defer rows.Close()

	type perDirection struct {
		Count      int    `json:"count"`
		LastAt     string `json:"last_at"`
		LastRemote string `json:"last_remote"`
		LastStatus string `json:"last_status"`
	}
	byDir := map[string]*perDirection{}
	type evt struct {
		ID        string          `json:"id"`
		Direction string          `json:"direction"`
		Remote    string          `json:"remote"`
		Types     json.RawMessage `json:"types,omitempty"`
		At        string          `json:"at"`
		Status    string          `json:"status"`
		Error     string          `json:"error,omitempty"`
		Result    json.RawMessage `json:"result,omitempty"`
	}
	events := []evt{}

	for rows.Next() {
		var id, payload, createdAt string
		if err := rows.Scan(&id, &payload, &createdAt); err != nil {
			continue
		}
		var p struct {
			Direction string          `json:"direction"`
			Remote    string          `json:"remote"`
			Types     json.RawMessage `json:"types"`
			Status    string          `json:"status"`
			Error     string          `json:"error"`
			Result    json.RawMessage `json:"result"`
		}
		if json.Unmarshal([]byte(payload), &p) != nil {
			continue
		}
		if p.Status == "" {
			p.Status = "unknown"
		}
		dir := p.Direction
		if dir == "" {
			dir = "unknown"
		}
		entry := byDir[dir]
		if entry == nil {
			entry = &perDirection{LastAt: createdAt, LastRemote: p.Remote, LastStatus: p.Status}
			byDir[dir] = entry
		}
		entry.Count++
		events = append(events, evt{
			ID:        id,
			Direction: dir,
			Remote:    p.Remote,
			Types:     p.Types,
			At:        createdAt,
			Status:    p.Status, Error: p.Error, Result: p.Result,
		})
	}

	if err := rows.Err(); err != nil {
		return mcpToolResult{Content: []mcpContent{{Type: "text", Text: "sync heartbeats query failed"}}, IsError: true}
	}
	return mcpJSONResult(map[string]any{
		"by_direction": byDir,
		"events":       events,
	})
}

// memorySidecarName mirrors pkg/mcp.memoryCollectionName: the vector
// collection backing memories at a given logical context. "" (no pinned
// context) maps to "_memories", otherwise "_memories_<context>".
func memorySidecarName(collectionName string) string {
	if collectionName == "" {
		return "_memories"
	}
	return "_memories_" + collectionName
}

// toolReconcileMemory systematically verifies SQL↔vector consistency for
// the memory palace and (optionally) repairs it. The SQL `memories` table
// is the source of truth; each `_memories_*` sidecar should hold exactly
// one vector per live row of the matching collection_name. This is the
// durable backstop to the per-write verification in indexMemoryAsync: it
// catches gaps that predate the check, slipped through a crash, or were
// left by a botched migration (the Cause-B class).
//
// Two divergence kinds per sidecar:
//   - missing_vector: a SQL row whose id is absent from the sidecar.
//     With apply=true, re-embedded (embed(key+" "+value)) and inserted
//     under the canonical id — exactly as the live save path does.
//   - orphan_vector: a sidecar id with no live SQL row. Reported always;
//     deleted only with apply=true AND delete_orphans=true.
//
// Dry-run by default (apply=false): reports counts and a capped sample
// without mutating anything. Read-only and safe to call routinely.
func (h *mcpHandler) toolReconcileMemory(ctx context.Context, args map[string]any) mcpToolResult {
	if h.cfg.DB == nil {
		return mcpToolResult{Content: []mcpContent{{Type: "text", Text: `{"error":"no database configured"}`}}, IsError: true}
	}
	if h.cfg.Collections == nil {
		return mcpToolResult{Content: []mcpContent{{Type: "text", Text: `{"error":"collections not configured"}`}}, IsError: true}
	}

	onlyCollection, _ := args["collection"].(string)
	apply, _ := args["apply"].(bool)
	deleteOrphans, _ := args["delete_orphans"].(bool)

	// 1. SQL truth: every active memory row, grouped by its sidecar. Retired
	//    rows must have no live vector and are therefore reported as orphans.
	type memRow struct{ id, key, value, mtype string }
	bySidecar := map[string][]memRow{}
	rows, err := h.cfg.DB.QueryContext(ctx,
		Q(`SELECT id, key, value, type, collection_name FROM memories WHERE superseded_by='' AND valid_until IS NULL`))
	if err != nil {
		return mcpToolResult{Content: []mcpContent{{Type: "text", Text: `{"error":"memories query failed"}`}}, IsError: true}
	}
	for rows.Next() {
		var r memRow
		var coll string
		if err := rows.Scan(&r.id, &r.key, &r.value, &r.mtype, &coll); err != nil {
			continue
		}
		sc := memorySidecarName(coll)
		if onlyCollection != "" && sc != memorySidecarName(onlyCollection) {
			continue
		}
		bySidecar[sc] = append(bySidecar[sc], r)
	}
	rows.Close()

	type sidecarReport struct {
		Sidecar       string   `json:"sidecar"`
		SQLRows       int      `json:"sql_rows"`
		VectorsBefore int      `json:"vectors_before"`
		Missing       int      `json:"missing_vector"`
		Orphan        int      `json:"orphan_vector"`
		Repaired      int      `json:"repaired"`
		RepairFailed  int      `json:"repair_failed"`
		OrphanDeleted int      `json:"orphan_deleted"`
		Sample        []string `json:"sample,omitempty"`
	}

	const sampleCap = 10
	var reports []sidecarReport
	totMissing, totOrphan, totRepaired, totFailed, totDeleted := 0, 0, 0, 0, 0

	for sidecar, memRows := range bySidecar {
		ids, _, _, allErr := h.cfg.Collections.AllRecords(sidecar)
		present := map[string]bool{}
		if allErr == nil {
			for _, id := range ids {
				present[id] = true
			}
		}
		sqlIDs := map[string]bool{}
		rep := sidecarReport{Sidecar: sidecar, SQLRows: len(memRows), VectorsBefore: len(present)}

		// missing_vector: SQL row with no vector.
		for _, mr := range memRows {
			sqlIDs[mr.id] = true
			if present[mr.id] {
				continue
			}
			rep.Missing++
			metrics.MemoryReconcile.WithLabelValues("missing_vector").Inc()
			if len(rep.Sample) < sampleCap {
				rep.Sample = append(rep.Sample, "missing:"+mr.key)
			}
			if !apply {
				continue
			}
			vec, version, embErr := h.EmbedCollection(ctx, sidecar, mr.key+" "+mr.value, false)
			if embErr != nil {
				rep.RepairFailed++
				metrics.MemoryReconcile.WithLabelValues("repair_failed").Inc()
				continue
			}
			metadata := map[string]string{
				"key": mr.key, "value": mr.value, "type": mr.mtype,
				"collection": strings.TrimPrefix(strings.TrimPrefix(sidecar, "_memories_"), "_memories"),
				"memory_id":  mr.id,
			}
			if version != "" {
				metadata["embedding_version"] = version
			}
			meta, _ := json.Marshal(metadata)
			if insErr := h.cfg.Collections.Insert(sidecar, mr.id, vec, meta); insErr != nil {
				rep.RepairFailed++
				metrics.MemoryReconcile.WithLabelValues("repair_failed").Inc()
				continue
			}
			rep.Repaired++
			metrics.MemoryReconcile.WithLabelValues("repaired").Inc()
		}

		// orphan_vector: sidecar id with no live SQL row.
		for id := range present {
			if sqlIDs[id] {
				continue
			}
			rep.Orphan++
			metrics.MemoryReconcile.WithLabelValues("orphan_vector").Inc()
			if len(rep.Sample) < sampleCap {
				rep.Sample = append(rep.Sample, "orphan:"+id)
			}
			if apply && deleteOrphans {
				if delErr := h.cfg.Collections.Delete(sidecar, id); delErr == nil {
					rep.OrphanDeleted++
					metrics.MemoryReconcile.WithLabelValues("orphan_deleted").Inc()
				}
			}
		}

		if rep.Missing == 0 && rep.Orphan == 0 {
			metrics.MemoryReconcile.WithLabelValues("ok").Inc()
		}
		totMissing += rep.Missing
		totOrphan += rep.Orphan
		totRepaired += rep.Repaired
		totFailed += rep.RepairFailed
		totDeleted += rep.OrphanDeleted
		reports = append(reports, rep)
	}

	return mcpJSONResult(map[string]any{
		"apply":                apply,
		"delete_orphans":       deleteOrphans,
		"sidecars_scanned":     len(reports),
		"total_missing":        totMissing,
		"total_orphan":         totOrphan,
		"total_repaired":       totRepaired,
		"total_repair_failed":  totFailed,
		"total_orphan_deleted": totDeleted,
		"sidecars":             reports,
	})
}
