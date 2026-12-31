package mcp

// AI-backed memory palace tools: save_memory, recall_memory.
// Extracted from deps.go during F-4 wave 3j-split.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/memoryindex"
)

const (
	// memoryValueLogMaxLen bounds the value echo in ToolSaveMemory's
	// success message (full value stays in the DB row).
	memoryValueLogMaxLen = 100
	// recallMemorySQLLimit caps rows returned by the SQL-LIKE fallback
	// path. Matches pre-refactor.
	recallMemorySQLLimit = 20
	// recallMemoryVectorTopK is the topK passed to CollectionSearch in
	// the vector-semantic path.
	recallMemoryVectorTopK = 10
	// Sparse ANN pages can be completed from SQL when the whole collection
	// fits within the same scan budget as our expanded ANN lookup.
	recallMemoryCandidateLimit = 8 * recallMemoryVectorTopK
	// saveMemoryEmbedTimeout is the hard ceiling on the synchronous
	// embed+index step. A healthy local embed returns in milliseconds; this
	// only bites when the embed service is stuck, bounding how long a save
	// can block before it degrades to a divergence heartbeat.
	saveMemoryEmbedTimeout = 30 * time.Second
)

// baseMemoryCollection is the vector-collection name for the base memory
// store — the rows kept at collection_name=” (no pinned context).
const baseMemoryCollection = "_memories"

// memoryCollectionName returns the vector-collection name where
// memory embeddings live. "_memories" by default, with per-collection
// shards like "_memories_levara" when the user pinned a context.
func memoryCollectionName(collectionName string) string {
	if collectionName != "" {
		return baseMemoryCollection + "_" + collectionName
	}
	return baseMemoryCollection
}

const archiveMemorySQL = `UPDATE memories SET key=key || '#retired:' || id,updated_at=$1
		WHERE key=$2 AND owner_id=$3 AND collection_name=$4 AND (superseded_by<>'' OR valid_until IS NOT NULL)`

const upsertMemorySQL = `
		INSERT INTO memories (id, key, value, type, owner_id, collection_name, room, hall, is_pinned, pin_priority,
		 source_task_id, source_receipt_ids, verification_status, supersedes_memory_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		ON CONFLICT(key, owner_id, collection_name) DO UPDATE SET value=excluded.value, type=excluded.type,
		 room=excluded.room, hall=excluded.hall, is_pinned=excluded.is_pinned, pin_priority=excluded.pin_priority,
		 source_task_id=excluded.source_task_id, source_receipt_ids=excluded.source_receipt_ids,
		 verification_status=excluded.verification_status, supersedes_memory_id=excluded.supersedes_memory_id,
		 updated_at=excluded.updated_at
		RETURNING id
	`

// MemorySaveStatements belongs to one project DB. A nil receiver uses the
// ordinary SQL path. Do not retain request data or a transaction here.
type MemorySaveStatements struct {
	archive, upsert *sql.Stmt
}

func PrepareMemorySave(deps Deps) (*MemorySaveStatements, error) {
	archive, err := deps.DB().Prepare(deps.Q(archiveMemorySQL))
	if err != nil {
		return nil, err
	}
	upsert, err := deps.DB().Prepare(deps.Q(upsertMemorySQL))
	if err != nil {
		archive.Close()
		return nil, err
	}
	return &MemorySaveStatements{archive, upsert}, nil
}

// ToolSaveMemory commits the canonical source and its index intent together.
func ToolSaveMemory(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	return (*MemorySaveStatements)(nil).Save(ctx, deps, args)
}

func (s *MemorySaveStatements) Save(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	key, _ := args["key"].(string)
	value, _ := args["value"].(string)
	if key == "" || value == "" {
		return ToolResult{
			Content: []Content{{Type: "text", Text: "Error: 'key' and 'value' required"}},
			IsError: true,
		}
	}
	memType, _ := args["type"].(string)
	if memType == "" {
		memType = "project"
	}
	collectionName, _ := args["collection"].(string)
	room, _ := args["room"].(string)
	hall, _ := args["hall"].(string)
	if hall != "" && !IsValidHall(hall) {
		return ToolResult{
			Content: []Content{{Type: "text", Text: fmt.Sprintf("Error: invalid hall '%s'. Valid values: %s", hall, strings.Join(ValidHalls(), ", "))}},
			IsError: true,
		}
	}
	pin, _ := args["pin"].(bool)
	pinPriority := 0
	if pp, ok := args["pin_priority"].(float64); ok {
		pinPriority = int(pp)
	}

	db := deps.DB()
	if db == nil {
		return ToolResult{
			Content: []Content{{Type: "text", Text: "Error: database not configured"}},
			IsError: true,
		}
	}
	id := uuid.New().String()
	now := time.Now().UTC().Format(time.RFC3339)
	ownerID := extractOwnerID(ctx)
	evidence, err := memorySourceEvidence(args)
	if err != nil {
		return toolError(err.Error())
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return toolError(err.Error())
	}
	defer tx.Rollback()
	// Take the eventual INSERT lock before proof/task row locks, matching
	// prepared memory commits and avoiding a PostgreSQL lock-order cycle.
	if !memoryCommitSQLite(deps) {
		if _, err := tx.ExecContext(ctx, "LOCK TABLE memories IN ROW EXCLUSIVE MODE"); err != nil {
			return toolError(err.Error())
		}
	}
	verificationStatus, err := memoryCommitValidateEvidence(ctx, tx, deps, ownerID, collectionName, evidence)
	if err != nil {
		return toolError(err.Error())
	}
	sourceTaskID := evidence.SourceTaskID
	sourceReceiptIDs := memoryReceiptJSON(evidence.SourceReceiptIDs)
	supersedesMemoryID, _ := args["supersedes_memory_id"].(string)
	if s == nil {
		err = archiveRetiredMemoryKey(ctx, tx, deps, key, ownerID, collectionName, now)
	} else {
		_, err = tx.StmtContext(ctx, s.archive).ExecContext(ctx, now, key, ownerID, collectionName)
	}
	if err != nil {
		return toolError(err.Error())
	}

	// RETURNING id yields the *canonical* row id: the freshly minted uuid
	// on a real insert, or the pre-existing row's id on conflict. We index
	// the vector under that canonical id (P1.4 fix) so a re-save overwrites
	// the prior vector in place instead of leaving an orphan in HNSW —
	// CollectionInsert replaces by id (store.replaceExistingLocked).
	canonicalID := id
	queryArgs := []any{id, key, value, memType, ownerID, collectionName, room, hall, pin, pinPriority,
		sourceTaskID, sourceReceiptIDs, verificationStatus, supersedesMemoryID, now, now}
	var indexJob memoryindex.Job
	if s == nil {
		err = tx.QueryRowContext(ctx, deps.Q(upsertMemorySQL), queryArgs...).Scan(&canonicalID)
	} else {
		err = tx.StmtContext(ctx, s.upsert).QueryRowContext(ctx, queryArgs...).Scan(&canonicalID)
	}
	if err == nil {
		provider, _ := deps.(interface{ MemoryIndexOutbox() *memoryindex.Store })
		if provider != nil && provider.MemoryIndexOutbox() != nil && (provider.MemoryIndexOutbox().Paused || deps.EmbedAvailable()) {
			digest := fmt.Sprintf("%x", sha256.Sum256([]byte(key+"\x00"+value)))
			indexJob, err = provider.MemoryIndexOutbox().EnqueueTx(ctx, tx, memoryindex.Job{MemoryID: canonicalID, Operation: "upsert_vector", Collection: collectionName, OwnerID: ownerID, Digest: digest, Model: deps.EmbedModel()})
		}
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		reportMemoryPersistFailure(deps, key, ownerID, collectionName, err.Error())
		return ToolResult{
			Content: []Content{{Type: "text", Text: fmt.Sprintf("Error: memory save failed: %s", err.Error())}},
			IsError: true,
		}
	}

	if indexJob.ID == "" && deps.EmbedAvailable() {
		indexMemorySync(deps, collectionName, canonicalID, key, value, memType)
	}
	// The committed row, not a pre-transaction lookup, distinguishes an
	// update from the first save of a new or previously retired key.
	var result ToolResult
	if indexJob.ID != "" {
		result = jsonResult(map[string]any{"ok": true, "message": fmt.Sprintf("Memory saved: %s = %s (type: %s)", key, Truncate(value, memoryValueLogMaxLen), memType), "index_status": string(indexJob.Status), "index_job_id": indexJob.ID})
	} else {
		result = statusResult(true, fmt.Sprintf("Memory saved: %s = %s (type: %s)", key, Truncate(value, memoryValueLogMaxLen), memType))
	}
	result.RepeatSave = canonicalID != id
	return result
}

func memoryReceiptJSON(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	encoded, _ := json.Marshal(ids)
	return string(encoded)
}

type memorySQLExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func archiveRetiredMemoryKey(ctx context.Context, exec memorySQLExecer, deps Deps, key, ownerID, collection, now string) error {
	_, err := exec.ExecContext(ctx, deps.Q(archiveMemorySQL), now, key, ownerID, collection)
	return err
}

// indexMemorySync vector-indexes the memory inline — before ToolSaveMemory
// returns — so the fresh record is immediately discoverable by semantic
// recall, including filtered recall_memory(query, room=…).
//
// This used to run in a goroutine. The embed window between the synchronous
// SQL commit and the asynchronous vector insert was a race: a recall fired
// right after a save found nothing via the vector path (the vector wasn't in
// the collection yet) and fell through to the literal SQL-LIKE fallback,
// which misses any paraphrased/semantic query. Indexing synchronously closes
// that window so recall stays on the fast vector path instead of leaning on
// the slower SQL substring scan.
//
// A detached, bounded context decouples the embed/insert from the caller's
// ctx so an MCP client that closes its connection on receipt of the save
// confirmation cannot cancel indexing mid-flight (the property the old
// goroutine bought, kept here without the race). The SQL row is already
// committed (source of truth) and the save still succeeds regardless; every
// failure mode is verified rather than swallowed: an embed error, an insert
// error, or a vector absent on read-back each emit a
// "memory_index_divergence" heartbeat (mirrored to
// levara_memory_index_divergence_total). The insert+verify is retried once;
// the reconcile_memory sweep is the durable backstop beyond that.
func indexMemorySync(deps Deps, collectionName, id, key, value, memType string) {
	embedCtx, cancel := context.WithTimeout(context.Background(), saveMemoryEmbedTimeout)
	defer cancel()
	_ = indexMemoryContext(embedCtx, deps, collectionName, id, key, value, memType)
}

// A collection-aware provider returns the actual vector-space fingerprint for
// the insert fence. Custom providers implementing only Embed retain the old API.
func embedForCollection(ctx context.Context, deps Deps, collection, text string, query bool) ([]float32, string, error) {
	if provider, ok := deps.(interface {
		EmbedCollection(context.Context, string, string, bool) ([]float32, string, error)
	}); ok {
		return provider.EmbedCollection(ctx, collection, text, query)
	}
	vec, err := deps.Embed(ctx, text)
	return vec, "", err
}

func searchEmbeddedCollection(deps Deps, collection string, vector []float32, limit int, version string) ([]SearchResult, error) {
	if version == "" {
		return deps.CollectionSearch(collection, vector, limit)
	}
	if provider, ok := deps.(interface {
		CollectionSearchWithVersion(string, []float32, int, string) ([]SearchResult, error)
	}); ok {
		return provider.CollectionSearchWithVersion(collection, vector, limit, version)
	}
	return nil, fmt.Errorf("%w: collection cannot verify query fingerprint", store.ErrEmbeddingContractMismatch)
}

// indexMemoryContext retains the caller's lifetime for synchronous distillation.
// SQL is already committed; non-cancellation indexing failures remain best effort.
// Native collection calls cannot interrupt an insertion that has already started.
func indexMemoryContext(ctx context.Context, deps Deps, collectionName, id, key, value, memType string) error {
	return indexMemoryContextFenced(ctx, deps, collectionName, id, key, value, memType, "", nil)
}

// acquire fences source authority only during insertion/read-back, after embedding.
// Release before callbacks or heartbeat SQL so a one-connection pool cannot self-wait.
func indexMemoryContextFenced(ctx context.Context, deps Deps, collectionName, id, key, value, memType, ownerID string, acquire func() (func(), error)) error {
	sidecar := memoryCollectionName(collectionName)
	checkContext := func() error {
		err := ctx.Err()
		if err != nil {
			reportMemoryDivergence(deps, sidecar, id, "index_canceled", err.Error())
		}
		return err
	}
	if err := checkContext(); err != nil {
		return err
	}
	vec, version, err := embedForCollection(ctx, deps, sidecar, key+" "+value, false)
	if err != nil {
		reportMemoryDivergence(deps, sidecar, id, "embed_failed", err.Error())
		if errors.Is(err, store.ErrEmbeddingContractMismatch) {
			return err
		}
		return ctx.Err()
	}
	if err := checkContext(); err != nil {
		return err
	}

	metadata := map[string]string{
		"key":        key,
		"value":      value,
		"type":       memType,
		"collection": collectionName,
		"memory_id":  id,
	}
	if version != "" {
		metadata["embedding_version"] = version
	}
	if ownerID != "" {
		metadata["owner_id"] = ownerID
	}
	meta, _ := json.Marshal(metadata)

	// Insert, then verify under the same source authority fence.
	for attempt := 1; attempt <= memoryIndexMaxAttempts; attempt++ {
		if err := checkContext(); err != nil {
			return err
		}
		release := func() {}
		if acquire != nil {
			var err error
			release, err = acquire()
			if err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			release()
			return checkContext()
		}
		var hook func()
		var insErr error
		if acquire != nil {
			deferred, ok := deps.(interface {
				CollectionInsertDeferredHook(string, string, []float32, any) (func(), error)
			})
			if !ok {
				release()
				return fmt.Errorf("source-fenced indexing requires deferred collection callbacks")
			}
			hook, insErr = deferred.CollectionInsertDeferredHook(sidecar, id, vec, meta)
		} else {
			insErr = deps.CollectionInsert(sidecar, id, vec, meta)
		}
		present := false
		if insErr == nil && ctx.Err() == nil {
			present = deps.CollectionHasRecord(sidecar, id)
		}
		release()
		if err := checkContext(); err != nil {
			return err
		}
		if hook != nil {
			hook()
		}
		if err := checkContext(); err != nil {
			return err
		}
		if insErr != nil {
			if attempt == memoryIndexMaxAttempts {
				reportMemoryDivergence(deps, sidecar, id, "insert_failed", insErr.Error())
			}
			continue
		}
		if present {
			return nil
		}
		if attempt == memoryIndexMaxAttempts {
			reportMemoryDivergence(deps, sidecar, id, "missing_after_insert", "vector absent on read-back")
		}
	}
	return nil
}

// memoryIndexMaxAttempts bounds the insert+verify retry loop in
// indexMemorySync. One retry covers a transient collection/disk hiccup;
// reconcile_memory is the durable backstop beyond that.
const memoryIndexMaxAttempts = 2

// reportMemoryDivergence records a single SQL↔vector mismatch for the
// memory write path. Routed through LogHeartbeat (the pkg/mcp
// observability seam) so the row is queryable via the heartbeat tools and
// mirrored to Prometheus by the concrete handler — pkg/mcp keeps no
// internal/metrics dependency.
func reportMemoryDivergence(deps Deps, collection, id, reason, detail string) {
	deps.LogHeartbeat("memory_index_divergence", map[string]any{
		"collection": collection,
		"memory_id":  id,
		"reason":     reason,
		"detail":     Truncate(detail, memoryValueLogMaxLen),
		"at":         time.Now().UTC().Format(time.RFC3339),
	})
}

// reportMemoryPersistFailure records a SQL write failure for save_memory.
// Surfaces in doctor/recent_errors instead of silently returning success.
func reportMemoryPersistFailure(deps Deps, key, ownerID, collectionName, detail string) {
	deps.LogHeartbeat("memory_persist_failure", map[string]any{
		"key":        key,
		"owner_id":   ownerID,
		"collection": collectionName,
		"detail":     Truncate(detail, memoryValueLogMaxLen),
		"at":         time.Now().UTC().Format(time.RFC3339),
	})
}

// ToolRecallMemory ranks active exact keys first, followed by scoped semantic
// candidates or, if semantic recall misses, SQL substring and lexical matches.
// Historical recall retains its separate literal/semantic traversal.
func ToolRecallMemory(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	query, _ := args["query"].(string)
	if query == "" {
		return ToolResult{
			Content: []Content{{Type: "text", Text: "Error: 'query' required"}},
			IsError: true,
		}
	}
	collectionName, _ := args["collection"].(string)
	room, _ := args["room"].(string)
	hall, _ := args["hall"].(string)
	includeSuperseded, _ := args["include_superseded"].(bool)
	ownerID := extractOwnerID(ctx)

	db := deps.DB()
	if db == nil {
		return jsonResult(map[string]any{"results": []any{}})
	}
	if includeSuperseded {
		return recallWithHistory(ctx, deps, db, query, collectionName, room, hall, ownerID)
	}

	mode := recallRefinement()
	if mode == "adaptive" {
		rows, err := adaptiveRecall(ctx, db, deps.Q, query, collectionName, room, hall, ownerID, deps.EmbedAvailable())
		if err != nil {
			return toolError(err.Error())
		}
		if len(rows) > 0 {
			return jsonResult(map[string]any{"results": rows})
		}
	}

	// Strategy 1: vector semantic search, always hydrated through SQL so the
	// owner scope (and any optional room/hall filter) is enforced
	// authoritatively without losing semantic recall. The unfiltered path used
	// to return vector hits' Data verbatim with no owner check, leaking other
	// owners' rows; routing every recall through the SQL-hydrated path closes
	// that. Empty/error is a soft miss → fall through to the SQL LIKE path.
	if deps.EmbedAvailable() {
		if res, ok := recallViaVectorFiltered(ctx, deps, db, deps.Q, query, collectionName, room, hall, ownerID, includeSuperseded); ok {
			return res
		}
	}

	// A project may have no encoder, or its vector jobs may still be pending.
	// Reuse the same snapshot, exact-key priority and filtered sparse page.
	if mode == "incremental" || mode == "adaptive" {
		rows, err := hydrateRecallHits(ctx, db, deps.Q, nil, query, collectionName, room, hall, ownerID, false)
		if err != nil {
			return toolError(err.Error())
		}
		if len(rows) > 0 {
			return jsonResult(map[string]any{"results": rows})
		}
	}

	// Strategy 2: literal SQL match, then scoped lexical ranking on a miss.
	return recallViaSQLLike(ctx, db, deps.Q, query, collectionName, room, hall, ownerID, includeSuperseded)
}

// memoryRowColumns is the SELECT list shared by the SQL recall paths so
// recallViaSQLLike and recallViaVectorFiltered hydrate an identical shape.
const memoryRowColumns = `id, key, value, type, owner_id, room, hall, created_at, updated_at,
	verification_status, source_task_id, source_receipt_ids, supersedes_memory_id, superseded_by,
	COALESCE(NULLIF(supersession_reason, ''), (SELECT supersession_reason FROM memories predecessor WHERE predecessor.id=memories.supersedes_memory_id AND predecessor.collection_name=memories.collection_name AND predecessor.owner_id=memories.owner_id AND predecessor.superseded_by=memories.id), '') AS supersession_reason,
	COALESCE(CAST(valid_until AS TEXT), (SELECT CAST(valid_until AS TEXT) FROM memories predecessor WHERE predecessor.id=memories.supersedes_memory_id AND predecessor.collection_name=memories.collection_name AND predecessor.owner_id=memories.owner_id AND predecessor.superseded_by=memories.id), '') AS superseded_at,
	CASE WHEN superseded_by='' AND valid_until IS NULL THEN 1 ELSE 0 END AS is_active`

// appendMemoryFilters appends the structural filters shared by both SQL
// recall paths — owner and collection scope, then optional room/hall, then
// the superseded guard — starting at placeholder position pos. Keeping it
// in one place ensures the LIKE-fallback and vector-hydration paths filter
// identically. Returns the grown conds/qargs and the next free position.
func appendMemoryFilters(conds []string, qargs []any, pos int, collectionName, room, hall, ownerID string, includeSuperseded bool) ([]string, []any, int) {
	conds = append(conds, fmt.Sprintf("(owner_id = $%d OR owner_id = '')", pos))
	qargs = append(qargs, ownerID)
	pos++
	// The empty name selects the base memory shard, just as memoryCollectionName does.
	conds = append(conds, fmt.Sprintf("collection_name = $%d", pos))
	qargs = append(qargs, collectionName)
	pos++
	if room != "" {
		conds = append(conds, fmt.Sprintf("room = $%d", pos))
		qargs = append(qargs, room)
		pos++
	}
	if hall != "" {
		conds = append(conds, fmt.Sprintf("hall = $%d", pos))
		qargs = append(qargs, hall)
		pos++
	}
	if !includeSuperseded {
		conds = append(conds, "superseded_by = ''", "valid_until IS NULL")
	}
	return conds, qargs, pos
}

// scanMemoryRows decodes rows from a memoryRowColumns SELECT into the JSON
// shape both recall SQL paths return.
func scanMemoryRows(rows *sql.Rows) ([]map[string]any, error) {
	var results []map[string]any
	for rows.Next() {
		var id, key, value, typ, oid, rm, hl, ca, ua, verification, taskID, receiptJSON, supersedes, supersededBy, reason, supersededAt string
		var active int
		if err := rows.Scan(&id, &key, &value, &typ, &oid, &rm, &hl, &ca, &ua, &verification, &taskID, &receiptJSON, &supersedes, &supersededBy, &reason, &supersededAt, &active); err != nil {
			return nil, err
		}
		var receipts []string
		_ = json.Unmarshal([]byte(receiptJSON), &receipts)
		if receipts == nil {
			receipts = []string{}
		}
		state := "superseded"
		if active == 1 {
			state = "active"
		}
		results = append(results, map[string]any{
			"id": id, "key": key, "value": value, "type": typ,
			"owner_id": oid, "room": rm, "hall": hl,
			"created_at": ca, "updated_at": ua,
			"verification_status": verification, "source_task_id": taskID, "source_receipt_ids": receipts,
			"supersedes_memory_id": supersedes, "superseded_by": supersededBy, "supersession_state": state,
			"superseded_at": supersededAt, "supersession_reason": reason,
		})
	}
	return results, rows.Err()
}

// recallViaVectorFiltered runs semantic recall under a room/hall filter.
// Vector search ranks candidates, then SQL hydrates them with the
// structural filters applied authoritatively (SQL is the source of truth
// for room/hall/owner/superseded), preserving vector rank order. Old
// vectors whose metadata predates room/hall propagation still filter
// correctly because the filter runs on the SQL row keyed by the vector id.
// Returns (result, true) on hit; (_, false) to fall through to SQL LIKE —
// embed/search errors and an empty filtered set are all soft misses.
func recallViaVectorFiltered(ctx context.Context, deps Deps, db *sql.DB, rewrite func(string) string, query, collectionName, room, hall, ownerID string, includeSuperseded bool) (ToolResult, bool) {
	sidecar := memoryCollectionName(collectionName)
	vec, version, err := embedForCollection(ctx, deps, sidecar, query, true)
	if err != nil {
		if errors.Is(err, store.ErrEmbeddingContractMismatch) {
			return toolError(err.Error()), true
		}
		return ToolResult{}, false
	}
	results, err := searchEmbeddedCollection(deps, sidecar, vec, recallMemoryVectorTopK, version)
	if errors.Is(err, store.ErrEmbeddingContractMismatch) {
		return toolError(err.Error()), true
	}
	if err != nil || len(results) == 0 {
		return ToolResult{}, false
	}

	hydrate := func(hits []SearchResult) ([]map[string]any, error) {
		return hydrateRecallHits(ctx, db, rewrite, hits, query, collectionName, room, hall, ownerID, includeSuperseded)
	}
	out, err := hydrate(results)
	if err == nil && len(results) == recallMemoryVectorTopK && len(out) < recallMemoryVectorTopK {
		// Owner, room and lifecycle are authoritative in SQL. A full ANN page
		// can consist entirely of other agents' notes. Expand once, keeping
		// the original rank prefix even if the approximate index reorders it.
		more, searchErr := searchEmbeddedCollection(deps, sidecar, vec, recallMemoryCandidateLimit, version)
		if errors.Is(searchErr, store.ErrEmbeddingContractMismatch) {
			return toolError(searchErr.Error()), true
		}
		if searchErr == nil && len(more) > 0 {
			expanded, hydrateErr := hydrate(append(results, more...))
			if hydrateErr == nil {
				out = expanded
			} else if includeSuperseded || len(out) == 0 {
				err = hydrateErr
			}
		}
	}
	if err != nil && includeSuperseded {
		return toolError(err.Error()), true
	}
	if err != nil || len(out) == 0 {
		return ToolResult{}, false
	}
	return jsonResult(map[string]any{"results": out}), true
}

func hydrateRecallHits(ctx context.Context, db *sql.DB, rewrite func(string) string, results []SearchResult, query, collectionName, room, hall, ownerID string, includeSuperseded bool) ([]map[string]any, error) {
	// Candidate ids in vector-rank order (de-duped). The vector record id
	// is the canonical SQL row id (see indexMemoryAsync), so it keys the
	// hydration directly.
	rank := make(map[string]int, len(results))
	ids := make([]string, 0, len(results))
	for i, r := range results {
		if r.ID == "" {
			continue
		}
		if _, seen := rank[r.ID]; seen {
			continue
		}
		rank[r.ID] = i
		ids = append(ids, r.ID)
	}
	mode := recallRefinement()
	// Adaptive misses use the same E5 + FTS5 hydration and offline fallback.
	if mode == "adaptive" {
		mode = "incremental"
	}
	if len(ids) == 0 && (includeSuperseded || mode != "incremental") {
		return nil, nil
	}

	values := make([]string, len(ids))
	qargs := make([]any, 0, len(ids)+7)
	for i, id := range ids {
		values[i] = fmt.Sprintf("($%d)", i+1)
		qargs = append(qargs, id)
	}
	candidates := "VALUES " + strings.Join(values, ", ")
	if len(ids) == 0 {
		candidates = "SELECT id FROM memories WHERE 0"
	}
	if !includeSuperseded {
		// A committed key can be missing from the ANN page while its outbox job
		// is pending. Probe the unique (key, owner_id, collection_name) index
		// and hydrate both sets in the same SQL snapshot.
		pos := len(qargs) + 1
		candidates += fmt.Sprintf(" UNION SELECT id FROM memories WHERE key=$%d AND owner_id IN ($%d, '') AND collection_name=$%d", pos, pos+1, pos+2)
		qargs = append(qargs, query, ownerID, collectionName)
		if len(results) < recallMemoryVectorTopK {
			// In small collections an index publication may race the ANN lookup:
			// even a nonempty page can omit a second row matching the same key
			// prefix or value. Inspect at most limit+1 IDs before touching text.
			// A partial SQL sample would introduce arbitrary ranking, so skip it.
			pos = len(qargs) + 1
			pattern := recallLiteralPattern(query)
			candidates += fmt.Sprintf(` UNION SELECT id FROM (
				WITH sample AS MATERIALIZED (SELECT id FROM memories WHERE collection_name=$%d LIMIT %d)
				SELECT memories.id FROM sample JOIN memories USING(id)
				WHERE (SELECT count(*) FROM sample) <= %d
				AND (lower(key) LIKE lower($%d) ESCAPE '!' OR lower(value) LIKE lower($%d) ESCAPE '!')
			) AS literal_matches`, pos, recallMemoryCandidateLimit+1, recallMemoryCandidateLimit, pos+1, pos+2)
			qargs = append(qargs, collectionName, pattern, pattern)
		}
	}
	conds, qargs, _ := appendMemoryFilters(nil, qargs, len(qargs)+1, collectionName, room, hall, ownerID, includeSuperseded)
	// Keep candidates on the outer side in SQLite: reversing the join can
	// scan an entire dense collection just to hydrate this bounded ID set.
	sqlStr := fmt.Sprintf(`WITH candidates(candidate_id) AS (%s)
		SELECT %s FROM candidates CROSS JOIN memories
		WHERE memories.id=candidates.candidate_id AND %s`, candidates, memoryRowColumns, strings.Join(conds, " AND "))

	// A second independent ranking must use the same SQLite snapshot as
	// hydration, even if a writer replaces or retires a memory mid-query.
	read := db.QueryContext
	var lexical func([]string) []map[string]any
	if !includeSuperseded && (mode == "hybrid" || mode == "hybrid-trace" || mode == "incremental") {
		lookup := hybridCandidates
		if mode == "incremental" {
			scope := bmScope{db, collectionName}
			if reader, err := scope.acquire(ctx); err == nil {
				defer scope.release()
				db = reader.db
				lookup = reader.candidates
			} else {
				traceHybridFailure()
			}
		}
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if mode == "incremental" {
			if err := verifyBMProject(ctx, tx); err != nil {
				traceHybridFailure()
				return nil, err
			}
		}
		read = tx.QueryContext
		lexical = func(terms []string) []map[string]any {
			candidates, err := lookup(ctx, tx, rewrite, terms, collectionName, room, hall, ownerID)
			if err != nil {
				if mode == "hybrid-trace" || mode == "incremental" {
					traceHybridFailure()
				}
				return nil
			}
			return candidates
		}
	}
	rows, err := read(ctx, rewrite(sqlStr), qargs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := scanMemoryRows(rows)
	if err != nil {
		return nil, err
	}

	// A save can commit between vector search and this SQL snapshot. Never
	// transfer an old score to the new text just because the ID was reused.
	current := out[:0]
	for _, row := range out {
		id := row["id"].(string)
		if i, ok := rank[id]; ok && len(results[i].Data) != 0 {
			// Only the memory publisher's metadata identifies the embedding
			// input. Legacy providers can supply arbitrary display payloads.
			var source struct {
				ID         string `json:"memory_id"`
				Key, Value string
			}
			if json.Unmarshal(results[i].Data, &source) == nil && source.ID != "" &&
				(source.ID != id || source.Key != row["key"] || source.Value != row["value"]) {
				delete(rank, id)
				// A sparse page may also contain this ID as a literal match.
				q := strings.ToLower(query)
				literal := len(results) < recallMemoryVectorTopK && (strings.Contains(strings.ToLower(row["key"].(string)), q) ||
					strings.Contains(strings.ToLower(row["value"].(string)), q))
				if includeSuperseded || row["key"] != query && !literal {
					continue
				}
			}
		}
		current = append(current, row)
	}
	out = current

	priority := func(row map[string]any) int {
		if !includeSuperseded && row["key"] == query {
			if row["owner_id"] == ownerID {
				return -2
			}
			return -1
		}
		if r, indexed := rank[row["id"].(string)]; indexed {
			return r
		}
		return len(results)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if pa, pb := priority(a), priority(b); pa != pb {
			return pa < pb
		}
		if a["updated_at"] != b["updated_at"] {
			return a["updated_at"].(string) > b["updated_at"].(string)
		}
		return a["id"].(string) < b["id"].(string)
	})

	out = out[:min(len(out), recallMemoryVectorTopK)]
	if !includeSuperseded && mode != "" && len(out) == recallMemoryVectorTopK {
		refineRecall(ctx, query, out, results, rank, mode, lexical)
	} else if lexical != nil && len(results) != recallMemoryVectorTopK {
		// A full ANN page with too few authorized hits must expand first.
		// Complete only the final sparse page, preserving literal priorities.
		out = completeHybridPage(out, lexical(recallQueryTerms(query)))
	}
	return out, nil
}

var recallLikeEscaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func recallLiteralPattern(query string) string {
	return "%" + recallLikeEscaper.Replace(query) + "%"
}

// recallViaSQLLike preserves literal key/value hits. On a literal miss,
// active recall also considers whole query terms in the same scope. Audit
// recall uses literal SQL matches as seeds for its own history traversal.
func recallViaSQLLike(ctx context.Context, db *sql.DB, rewrite func(string) string, query, collectionName, room, hall, ownerID string, includeSuperseded bool) ToolResult {
	pattern := "%" + query + "%"
	conds := []string{"(key LIKE $1 OR value LIKE $2)"}
	qargs := []any{pattern, pattern}
	if !includeSuperseded {
		pattern = recallLiteralPattern(query)
		conds[0] = "(key LIKE $1 ESCAPE '!' OR value LIKE $2 ESCAPE '!')"
		qargs = []any{pattern, pattern}
	}
	conds, qargs, next := appendMemoryFilters(conds, qargs, len(qargs)+1, collectionName, room, hall, ownerID, includeSuperseded)
	order := "updated_at DESC, id"
	if !includeSuperseded {
		order = fmt.Sprintf("CASE WHEN key=$%d THEN CASE WHEN owner_id='' THEN 1 ELSE 0 END ELSE 2 END, ", next) + order
		qargs = append(qargs, query)
	}
	sqlStr := fmt.Sprintf(`
		SELECT %s
		FROM memories WHERE %s ORDER BY %s LIMIT %d
	`, memoryRowColumns, strings.Join(conds, " AND "), order, recallMemorySQLLimit)

	rows, err := db.QueryContext(ctx, rewrite(sqlStr), qargs...)
	if err != nil {
		return ToolResult{
			Content: []Content{{Type: "text", Text: fmt.Sprintf("Error: %s", err.Error())}},
			IsError: true,
		}
	}
	defer rows.Close()

	results, err := scanMemoryRows(rows)
	if err != nil {
		return toolError(err.Error())
	}
	if len(results) == 0 && !includeSuperseded {
		results, err = recallLexical(ctx, db, rewrite, query, collectionName, room, hall, ownerID)
		if err != nil {
			return toolError(err.Error())
		}
	}
	if len(results) == 0 {
		return jsonResult(map[string]any{
			"results": []any{},
			"message": "No memories found matching query.",
		})
	}
	return jsonResult(map[string]any{"results": results})
}
