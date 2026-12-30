// Package orchestrator implements a streaming cognify pipeline using Go goroutines.
//
// Instead of Python's sequential batch processing:
//
//	batch 20 items → task1 ALL → wait → task2 ALL → wait → task3 ALL → wait
//
// Go pipeline streams items through stages concurrently:
//
//	item1 → [chunk] → [LLM extract] → [dedup+write] → done
//	item2 →    [chunk] → [LLM extract] →    [dedup+write] → done
//	item3 →       [chunk] →    [LLM extract] →    [dedup+write] → done
//
// This enables pipeline parallelism: while one item is in LLM (5-30s),
// others are being chunked or having their results written to DBs.
package orchestrator

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pkg/bm25"
	"github.com/stek0v/levara/pkg/chunker"
	"github.com/stek0v/levara/pkg/classify"
	"github.com/stek0v/levara/pkg/community"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/graph"
	"github.com/stek0v/levara/pkg/graphdb"
	"github.com/stek0v/levara/pkg/llm"
	"github.com/stek0v/levara/pkg/llmcache"
	"github.com/stek0v/levara/pkg/sqlcompat"
	"github.com/stek0v/levara/pkg/temporal"
)

// Config for the pipeline.
type Config struct {
	// Chunking
	ChunkStrategy string // "merged", "paragraph", "sentence", "row", "auto"
	MinChunkChars int
	MaxChunkChars int
	// LLM
	LLMEndpoint    string
	LLMModel       string
	SystemPrompt   string
	Temperature    float32
	LLMConcurrency int
	// Embedding
	EmbedEndpoint string
	EmbedModel    string
	// EmbedClient reuses the process-wide *embed.Client (T3). When nil,
	// each stage falls back to constructing its own — preserves the
	// pre-T3 behaviour for the one-off orchestrator.Run path (tests,
	// ad-hoc tooling) while production HTTP/MCP callers plumb the shared
	// client through so TCP pool + TLS handshake costs amortise.
	EmbedClient *embed.Client
	// Neo4j
	Neo4jURL      string
	Neo4jUser     string
	Neo4jPassword string
	Neo4jDatabase string
	// Vector
	Collection       string
	Collections      *store.CollectionManager
	GenerateTriplets bool
	// Dataset tracking
	DatasetID string
	// Room: sub-topic label propagated to chunk metadata for filtered search.
	Room string
	// Tags: semantic tags propagated to chunk metadata for filtered search.
	Tags []string
	// PostgreSQL (for graph node/edge upsert)
	DB *sql.DB
	// LLM response cache (optional, nil = no caching)
	LLMCache llmcache.LLMCacher
	// UseStructuredOutput enables JSON Schema mode for LLM extraction (default: true)
	UseStructuredOutput *bool
	// LLMProvider (optional): multi-provider abstraction (OpenAI, Anthropic, etc.)
	// If set, extractEntities uses Provider.ChatCompletion instead of raw HTTP.
	// If nil, falls back to existing raw HTTP logic (backward compatible).
	LLMProvider llm.Provider
	// BM25Indexes (optional): shared BM25 indexes for lexical search.
	// If set, pipeline updates BM25 index when inserting vectors.
	BM25Indexes *bm25.IndexRegistry
	// BM25Store (optional): attaches immediate disk persistence to new BM25 indexes.
	BM25Store *bm25.SnapshotStore
	// SkipGraph when true skips LLM entity extraction (Stage 2),
	// deduplication (Stage 3), temporal extraction (Stage 3b),
	// Neo4j write (Stage 4a), and PostgreSQL graph upsert (Stage 4c).
	// Only chunking (Stage 1) and vector embedding (Stage 4b-chunks) execute.
	// This is the "RAG mode" — fastest ingestion, no LLM calls needed.
	SkipGraph bool
	// StaticGraph supplies syntactic code assertions without model extraction.
	StaticGraph *ExtractedGraph
	// OverlapChars for sliding window chunking. Default: MaxChunkChars/5.
	OverlapChars int
	// SnapToSentence for sliding window: snap boundaries to sentence/word ends. Default: true.
	SnapToSentence *bool
	// ParentChild enables dual-level chunking: large parents + small children.
	ParentChild bool
	// ParentMaxChars for parent chunks in parent-child mode. Default: 2000.
	ParentMaxChars int
	// ChildMaxChars for child chunks in parent-child mode. Default: 256.
	ChildMaxChars int
	// DocumentTitle for contextual chunk headers (prepended before embedding).
	DocumentTitle string
	// DocumentID stable document identifier for metadata.
	DocumentID      string
	ContentRevision int64
	SourceRevision  int64
	RawContentHash  string
	Generation      string
	AttemptID       string
	// GuardTransfer holds live source authorization through a model request.
	GuardTransfer func(context.Context) (func(), error)
	// CheckWrite revalidates source generation and write/hold policy before
	// indexing. Publication still requires a separate successful CAS.
	CheckWrite func(context.Context) error
	// CommunityResolution (γ) for Louvain. >1=finer, <1=coarser. Default 1.0.
	CommunityResolution float64
	// DedupThreshold for semantic entity dedup. Default 0.95.
	DedupThreshold float64
	// LLMBatchSize coalesces N adjacent chunks into one entity-extraction
	// LLM call (M8, 2026-09-03 review). 0 or 1 = legacy per-chunk calls.
	// The batch prompt asks the model to tag each node with its source
	// chunk index; nodes without a resolvable index are attributed to the
	// batch's first chunk.
	LLMBatchSize int
}

// Progress reports pipeline status.
type Progress struct {
	Stage             string
	ItemsTotal        int
	ItemsProcessed    int
	ChunksCreated     int
	EntitiesExtracted int
	EdgesExtracted    int
	NodesWritten      int
	EdgesWritten      int
	Message           string
	ElapsedMs         int64
}

// ExtractedGraph is the LLM extraction result for one chunk.
type ExtractedGraph struct {
	Nodes []graph.DedupNode
	Edges []graph.DedupEdge
}

// TextItem carries text content along with its source filename for classification.
type TextItem struct {
	Text     string
	Filename string // optional: used by "auto" chunk strategy for extension-based classification
}

// RunWithItems executes the pipeline with filename metadata for auto-classification.
// When ChunkStrategy is "auto", each item is classified by filename extension and
// content heuristics, then chunked with the appropriate strategy.
// For non-auto strategies, delegates directly to Run.
func RunWithItems(ctx context.Context, items []TextItem, cfg Config, progressCh chan<- Progress) error {
	if cfg.ChunkStrategy != "auto" {
		texts := make([]string, len(items))
		for i, it := range items {
			texts[i] = it.Text
		}
		return Run(ctx, texts, cfg, progressCh)
	}

	// Auto mode with filenames: pre-chunk each item using classification,
	// then pass pre-chunked texts to Run with permissive limits so they pass through as-is.
	var preChunked []string
	for i, item := range items {
		docID := fmt.Sprintf("doc-%d", i)
		cr := classify.Classify(item.Filename, []byte(item.Text))
		var chunks []chunker.Chunk
		switch cr.RecommendedChunker {
		case "code":
			chunks = chunker.ChunkByFunction(item.Text, cr.MaxChunkChars, docID)
		case "row":
			chunks = chunker.ChunkByRow(item.Text, 20, docID)
		case "sentence":
			chunks = chunker.ChunkBySentence(item.Text, cr.MinChunkChars, cr.MaxChunkChars, docID)
		default:
			chunks = chunker.ChunkByParagraphMerged(item.Text, cr.MinChunkChars, cr.MaxChunkChars, docID)
		}
		for _, c := range chunks {
			preChunked = append(preChunked, c.Text)
		}
	}

	// Run with merged strategy + permissive limits so pre-chunked texts pass through.
	cfg.ChunkStrategy = "merged"
	cfg.MinChunkChars = 1
	cfg.MaxChunkChars = 999999
	return Run(ctx, preChunked, cfg, progressCh)
}

// Run executes the full cognify pipeline and sends progress updates.
func Run(ctx context.Context, texts []string, cfg Config, progressCh chan<- Progress) error {
	start := time.Now()
	defer close(progressCh)
	if err := ctx.Err(); err != nil {
		return err
	}
	if cfg.StaticGraph != nil && cfg.EmbedEndpoint != "" && cfg.Collections == nil {
		return fmt.Errorf("static graph embedding requires configured collections")
	}
	if cfg.CheckWrite != nil {
		if err := cfg.CheckWrite(ctx); err != nil {
			return err
		}
	}
	if cfg.GuardTransfer != nil && cfg.EmbedEndpoint != "" {
		if cfg.EmbedClient == nil {
			cfg.EmbedClient = embed.NewClient(cfg.EmbedEndpoint, cfg.EmbedModel, 16, 3)
		}
		cfg.EmbedClient = cfg.EmbedClient.WithGuard(cfg.GuardTransfer)
	}

	if cfg.LLMConcurrency <= 0 {
		cfg.LLMConcurrency = 5
	}
	if cfg.MinChunkChars <= 0 {
		cfg.MinChunkChars = 80
	}
	if cfg.MaxChunkChars <= 0 {
		cfg.MaxChunkChars = 600
	}
	if cfg.ChunkStrategy == "" {
		cfg.ChunkStrategy = "merged"
	}

	// --- Stage 1: Chunk all texts (Go, fast) ---
	progressCh <- Progress{Stage: "chunking", ItemsTotal: len(texts), ElapsedMs: ms(start)}

	type indexedChunk struct {
		id       string
		text     string // original text (stored in metadata)
		embedTxt string // text for embedding (with contextual headers)
		idx      int    // source document index
		parentID string // for parent-child mode: parent chunk ID
		section  string // detected section header
	}

	snapSentence := cfg.SnapToSentence == nil || *cfg.SnapToSentence // default true

	// When the caller doesn't set DocumentID, derive a per-run prefix so
	// chunk IDs from independent /cognify calls can't collide on the
	// deterministic uuid5("doc-{i}-{chunkIndex}") path. Without this, two
	// batches of N texts both produce docIDs "doc-0".."doc-N-1" and the
	// HNSW upsert silently dedupes the second batch.
	runPrefix := ""
	if cfg.DocumentID == "" {
		runPrefix = uuid.New().String()
	}

	var allChunks []indexedChunk
	var allParentChunks []indexedChunk // parent chunks for parent-child mode
	for i, text := range texts {
		docID := cfg.DocumentID
		if docID != "" && cfg.DatasetID != "" {
			// A document may belong to multiple datasets with different readers.
			// Scope internal chunk/parent IDs while retaining its original metadata ID.
			docID = documentScopedID(cfg, docID)
		}
		if docID == "" {
			docID = fmt.Sprintf("%s-doc-%d", runPrefix, i)
		}

		// Detect sections in source text
		sections := chunker.DetectSections(text)

		var chunks []chunker.Chunk

		if cfg.ParentChild {
			// Parent-child mode: parents + children
			parentMax := cfg.ParentMaxChars
			if parentMax <= 0 {
				parentMax = 2000
			}
			childMax := cfg.ChildMaxChars
			if childMax <= 0 {
				childMax = 256
			}
			parents, children := chunker.ChunkParentChild(text, parentMax, childMax, docID)

			// Assign sections and document metadata to parents
			for pi := range parents {
				parents[pi].DocumentID = docID
				parents[pi].DocumentTitle = cfg.DocumentTitle
				parents[pi].Section = chunker.FindSectionForOffset(sections, parents[pi].ChunkIndex*cfg.MaxChunkChars)
			}

			// Store parents separately for embedding into main collection
			for _, p := range parents {
				allParentChunks = append(allParentChunks, indexedChunk{
					id: p.ID, text: p.Text,
					embedTxt: buildEmbedText(p.Text, cfg.DocumentTitle, p.Section),
					idx:      i, section: p.Section,
				})
			}

			// Children → allChunks (will be embedded into _child collection)
			for _, c := range children {
				parentSection := ""
				for _, p := range parents {
					if p.ID == c.ParentID {
						parentSection = p.Section
						break
					}
				}
				allChunks = append(allChunks, indexedChunk{
					id: c.ID, text: c.Text,
					embedTxt: buildEmbedText(c.Text, cfg.DocumentTitle, parentSection),
					idx:      i, parentID: c.ParentID, section: parentSection,
				})
			}
		} else {
			// Regular chunking
			switch cfg.ChunkStrategy {
			case "auto":
				cr := classify.Classify("", []byte(text))
				switch cr.RecommendedChunker {
				case "code":
					chunks = chunker.ChunkByFunction(text, cr.MaxChunkChars, docID)
				case "row":
					chunks = chunker.ChunkByRow(text, 20, docID)
				case "sentence":
					chunks = chunker.ChunkBySentence(text, cr.MinChunkChars, cr.MaxChunkChars, docID)
				default:
					chunks = chunker.ChunkByParagraphMerged(text, cr.MinChunkChars, cr.MaxChunkChars, docID)
				}
			case "sliding":
				overlap := cfg.OverlapChars
				if overlap <= 0 {
					overlap = cfg.MaxChunkChars / 5
				}
				chunks = chunker.ChunkBySlidingOpts(text, cfg.MaxChunkChars, overlap, snapSentence, docID)
			case "code":
				chunks = chunker.ChunkByFunction(text, cfg.MaxChunkChars, docID)
			case "sentence":
				chunks = chunker.ChunkBySentence(text, cfg.MinChunkChars, cfg.MaxChunkChars, docID)
			case "row":
				chunks = chunker.ChunkByRow(text, 20, docID)
			default:
				chunks = chunker.ChunkByParagraphMerged(text, cfg.MinChunkChars, cfg.MaxChunkChars, docID)
			}

			// Assign sections and build embed text
			for _, c := range chunks {
				sec := chunker.FindSectionForOffset(sections, c.ChunkIndex*cfg.MaxChunkChars)
				allChunks = append(allChunks, indexedChunk{
					id: c.ID, text: c.Text,
					embedTxt: buildEmbedText(c.Text, cfg.DocumentTitle, sec),
					idx:      i, section: sec,
				})
			}
		}
	}

	totalChunks := len(allChunks) + len(allParentChunks)
	progressCh <- Progress{
		Stage: "chunking", ItemsTotal: len(texts), ItemsProcessed: len(texts),
		ChunksCreated: totalChunks, Message: fmt.Sprintf("%d chunks from %d texts", totalChunks, len(texts)),
		ElapsedMs: ms(start),
	}

	// --- Stages 2-3: Graph extraction (skipped in RAG mode) ---
	var dedupResult graph.DeduplicateResult

	if cfg.StaticGraph != nil {
		cfg.SkipGraph = false
		dedupResult = graph.Deduplicate(cfg.StaticGraph.Nodes, cfg.StaticGraph.Edges)
		ids := make(map[string]bool, len(dedupResult.Nodes))
		for _, node := range dedupResult.Nodes {
			ids[node.ID] = true
		}
		for _, edge := range dedupResult.Edges {
			if !ids[edge.SourceID] || !ids[edge.TargetID] {
				return fmt.Errorf("static graph endpoint missing")
			}
		}
	} else if cfg.SkipGraph {
		progressCh <- Progress{
			Stage: "embedding", ChunksCreated: len(allChunks),
			Message:   "RAG mode: skipping entity extraction, proceeding to embedding",
			ElapsedMs: ms(start),
		}
	} else {
		// --- Stage 2: LLM extraction (concurrent, through channels) ---
		progressCh <- Progress{Stage: "extracting", ChunksCreated: len(allChunks), ElapsedMs: ms(start)}

		var (
			allNodes         []graph.DedupNode
			allEdges         []graph.DedupEdge
			nodesMu          sync.Mutex
			extracted        atomic.Int32
			entCount         atomic.Int32
			edgeCount        atomic.Int32
			extractionErrors atomic.Int32
		)

		httpClient := &http.Client{Timeout: 600 * time.Second}

		sem := make(chan struct{}, cfg.LLMConcurrency)
		var wg sync.WaitGroup

		batchSize := cfg.LLMBatchSize
		if batchSize < 1 {
			batchSize = 1
		}
		for batchStart := 0; batchStart < len(allChunks); batchStart += batchSize {
			batchEnd := batchStart + batchSize
			if batchEnd > len(allChunks) {
				batchEnd = len(allChunks)
			}
			batch := allChunks[batchStart:batchEnd]
			wg.Add(1)

			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				var batchNodes []graph.DedupNode
				var batchEdges []graph.DedupEdge
				var extractErr error

				if batchSize > 1 && len(batch) > 1 {
					// Batched call: one LLM request for N chunks (M8).
					ids := make([]string, len(batch))
					texts := make([]string, len(batch))
					for i, ch := range batch {
						ids[i] = ch.id
						texts[i] = ch.text
					}
					byChunk, byChunkEdges, fallbackID, berr := extractEntitiesBatched(ctx, httpClient, cfg, ids, texts)
					if berr == nil {
						for _, ch := range batch {
							batchNodes = append(batchNodes, byChunk[ch.id]...)
							batchEdges = append(batchEdges, byChunkEdges[fallbackID]...)
						}
					} else {
						log.Printf("[pipeline] batched LLM extract failed (%v), falling back per-chunk", berr)
						for _, ch := range batch {
							n, e, err := extractEntities(ctx, httpClient, cfg, ch.text)
							if err != nil {
								extractErr = err
								continue
							}
							batchNodes = append(batchNodes, n...)
							batchEdges = append(batchEdges, e...)
						}
					}
				} else {
					chunk := batch[0]
					batchNodes, batchEdges, extractErr = extractEntities(ctx, httpClient, cfg, chunk.text)
					if extractErr != nil {
						log.Printf("[pipeline] LLM extract chunk %s: %v", chunk.id, extractErr)
					}
				}
				if extractErr != nil {
					extractionErrors.Add(1)
					log.Printf("[pipeline] LLM extract failed: %v", extractErr)
					extracted.Add(int32(len(batch)))
					return
				}
				// Provenance: batched nodes carry per-chunk attribution via
				// chunkIDFromNode; single-chunk path attributes directly.
				if batchSize == 1 || len(batch) == 1 {
					chunk := batch[0]
					docID := fmt.Sprintf("doc-%d", chunk.idx)
					for i := range batchNodes {
						batchNodes[i].SourceChunkID = chunk.id
						batchNodes[i].SourceDocID = docID
					}
				} else {
					for i := range batchNodes {
						if batchNodes[i].SourceDocID == "" {
							batchNodes[i].SourceDocID = fmt.Sprintf("doc-%d", batch[0].idx)
						}
					}
				}

				nodesMu.Lock()
				allNodes = append(allNodes, batchNodes...)
				allEdges = append(allEdges, batchEdges...)
				nodesMu.Unlock()

				entCount.Add(int32(len(batchNodes)))
				edgeCount.Add(int32(len(batchEdges)))
				cur := extracted.Add(int32(len(batch)))

				// Send progress every 5 chunks
				if cur%5 == 0 || int(cur) == len(allChunks) {
					progressCh <- Progress{
						Stage: "extracting", ChunksCreated: len(allChunks),
						ItemsProcessed: int(cur), EntitiesExtracted: int(entCount.Load()),
						EdgesExtracted: int(edgeCount.Load()), ElapsedMs: ms(start),
					}
				}
			}()
		}

		wg.Wait()
		if cfg.DocumentID != "" && extractionErrors.Load() > 0 {
			return fmt.Errorf("document extraction incomplete: %d failed batches", extractionErrors.Load())
		}

		progressCh <- Progress{
			Stage: "extracting", ChunksCreated: len(allChunks),
			ItemsProcessed: len(allChunks), EntitiesExtracted: int(entCount.Load()),
			EdgesExtracted: int(edgeCount.Load()),
			Message:        fmt.Sprintf("extracted %d entities, %d edges", entCount.Load(), edgeCount.Load()),
			ElapsedMs:      ms(start),
		}

		// --- Stage 3: Dedup ---
		progressCh <- Progress{Stage: "deduplicating", ElapsedMs: ms(start)}

		dedupResult = graph.Deduplicate(allNodes, allEdges)

		// --- Stage 3a: Semantic dedup (merge similar entities by name embedding) ---
		if cfg.EmbedEndpoint != "" && len(dedupResult.Nodes) > 1 {
			embedClient := cfg.EmbedClient
			if embedClient == nil {
				embedClient = embed.NewClient(cfg.EmbedEndpoint, cfg.EmbedModel, 16, 3)
			}
			names := make([]string, len(dedupResult.Nodes))
			for i, n := range dedupResult.Nodes {
				names[i] = n.Name
				if n.Description != "" {
					names[i] += ": " + n.Description
				}
			}
			nameVecs, err := embedClient.EmbedTexts(ctx, names)
			if err == nil && len(nameVecs) == len(dedupResult.Nodes) {
				dedupThresh := cfg.DedupThreshold
				if dedupThresh <= 0 || dedupThresh > 1 {
					dedupThresh = 0.95
				}
				semResult := graph.SemanticDedup(nameVecs, float32(dedupThresh))
				if len(semResult.Removed) > 0 {
					// Build ID remap: removed node ID → kept node ID
					idRemap := make(map[string]string)
					for _, pair := range semResult.Pairs {
						removedID := dedupResult.Nodes[pair.RemovedIdx].ID
						keptID := dedupResult.Nodes[pair.KeptIdx].ID
						idRemap[removedID] = keptID
					}
					// Filter nodes to kept only
					var keptNodes []graph.DedupNode
					for _, idx := range semResult.Kept {
						keptNodes = append(keptNodes, dedupResult.Nodes[idx])
					}
					// Remap edges
					for i := range dedupResult.Edges {
						if newID, ok := idRemap[dedupResult.Edges[i].SourceID]; ok {
							dedupResult.Edges[i].SourceID = newID
						}
						if newID, ok := idRemap[dedupResult.Edges[i].TargetID]; ok {
							dedupResult.Edges[i].TargetID = newID
						}
					}
					dedupResult.Nodes = keptNodes
					log.Printf("[pipeline] semantic dedup: merged %d entities (threshold 0.95, kept %d)",
						len(semResult.Removed), len(semResult.Kept))
					// Metric tracked via log; Prometheus in calling code
				}
			}
		}

		progressCh <- Progress{
			Stage:             "deduplicating",
			EntitiesExtracted: len(dedupResult.Nodes),
			EdgesExtracted:    len(dedupResult.Edges),
			Message: fmt.Sprintf("deduped: %d nodes, %d edges, %d triplets",
				len(dedupResult.Nodes), len(dedupResult.Edges), len(dedupResult.Triplets)),
			ElapsedMs: ms(start),
		}

		// --- Stage 3b: Temporal extraction (optional, fast, no LLM) ---
		// For each chunk, extract timestamps and link them to entities found in that chunk.
		temporalNodesAdded := 0
		temporalEdgesAdded := 0
		{
			// Build a map: chunk index → entity IDs extracted from that chunk.
			// Since extraction is concurrent and we don't track per-chunk results,
			// we do temporal extraction on the full text of each original document
			// and link to ALL deduped entities (conservative approach).
			now := time.Now()
			existingNodeIDs := make([]string, len(dedupResult.Nodes))
			for i, n := range dedupResult.Nodes {
				existingNodeIDs[i] = n.ID
			}

			temporalNodesSeen := make(map[string]bool)
			for _, chunk := range allChunks {
				events := temporal.ExtractTimestamps(chunk.text, now)
				if len(events) == 0 {
					continue
				}

				// Find entity IDs that were extracted from this chunk's parent document.
				// Since we can't track per-chunk entity mapping (concurrent extraction),
				// use all entities for now. This creates more edges but ensures coverage.
				tNodes, tEdges := temporal.LinkEventsToEntities(events, existingNodeIDs)

				for _, tn := range tNodes {
					if temporalNodesSeen[tn.ID] {
						continue
					}
					temporalNodesSeen[tn.ID] = true
					dedupResult.Nodes = append(dedupResult.Nodes, graph.DedupNode{
						ID:          tn.ID,
						Name:        tn.Name,
						Type:        tn.Type,
						Description: tn.Description,
						Properties:  map[string]string{"date": tn.DateISO},
					})
					temporalNodesAdded++
				}
				for _, te := range tEdges {
					dedupResult.Edges = append(dedupResult.Edges, graph.DedupEdge{
						SourceID:         te.SourceID,
						TargetID:         te.TargetID,
						RelationshipName: te.RelationshipName,
						EdgeText:         te.EdgeText,
					})
					temporalEdgesAdded++
				}
			}

			if temporalNodesAdded > 0 {
				log.Printf("[pipeline] temporal: %d temporal nodes, %d HAPPENED_AT edges", temporalNodesAdded, temporalEdgesAdded)
			}
		}
	} // end if !cfg.SkipGraph

	// Force-disable triplets in RAG mode (no entities to form triplets from)
	if cfg.SkipGraph {
		cfg.GenerateTriplets = false
	}

	// --- Stage 4: Write to DBs (parallel: Neo4j + vector) ---
	if cfg.CheckWrite != nil {
		if err := cfg.CheckWrite(ctx); err != nil {
			return err
		}
	}
	dedupResult = scopeDocumentGraph(cfg, dedupResult)
	progressCh <- Progress{Stage: "writing", EntitiesExtracted: len(dedupResult.Nodes), EdgesExtracted: len(dedupResult.Edges), ElapsedMs: ms(start)}

	var writeWg sync.WaitGroup
	var nodesWritten, edgesWritten atomic.Int32
	// writeErrors counts Stage-4 write failures. FULL cognify previously
	// swallowed them, reporting COMPLETED after split-brain writes
	// (finding H3, 2026-09-03 review).
	var writeErrors atomic.Int32

	// Neo4j write (goroutine) — skipped in RAG mode
	if cfg.Neo4jURL != "" && !cfg.SkipGraph {
		writeWg.Add(1)
		go func() {
			defer writeWg.Done()
			writer, err := graphdb.NewWriter(ctx, cfg.Neo4jURL, cfg.Neo4jUser, cfg.Neo4jPassword, cfg.Neo4jDatabase)
			if err != nil {
				log.Printf("[pipeline] neo4j connect: %v", err)
				writeErrors.Add(1)
				return
			}
			defer writer.Close(ctx)

			neoNodes := make([]graphdb.NodeRecord, len(dedupResult.Nodes))
			for i, n := range dedupResult.Nodes {
				props := map[string]any{
					"name": n.Name, "description": n.Description, "type": n.Type,
					"dataset_id": cfg.DatasetID, "confidence": n.Confidence,
					"source_chunk": n.SourceChunkID, "source_doc": n.SourceDocID,
					"extracted_at": n.ExtractedAt,
					"document_id":  cfg.DocumentID, "content_revision": cfg.ContentRevision, "generation": cfg.Generation, "collection": cfg.Collection,
				}
				// Add date property for TemporalEvent nodes
				if n.Type == "TemporalEvent" && n.Properties != nil {
					if dateStr, ok := n.Properties["date"]; ok && dateStr != "" {
						props["date"] = dateStr
					}
				}
				neoNodes[i] = graphdb.NodeRecord{
					ID: n.ID, Label: n.Type,
					Properties: props,
				}
			}
			neoEdges := make([]graphdb.EdgeRecord, len(dedupResult.Edges))
			for i, e := range dedupResult.Edges {
				neoEdges[i] = graphdb.EdgeRecord{
					SourceID: e.SourceID, TargetID: e.TargetID,
					RelationshipName: e.RelationshipName,
					Properties:       map[string]any{"edge_text": e.EdgeText, "dataset_id": cfg.DatasetID, "document_id": cfg.DocumentID, "content_revision": cfg.ContentRevision, "generation": cfg.Generation, "collection": cfg.Collection},
				}
			}

			res := writer.BatchWrite(ctx, neoNodes, neoEdges)
			nodesWritten.Add(int32(res.NodesWritten))
			edgesWritten.Add(int32(res.EdgesWritten))
			if len(res.Errors) > 0 {
				log.Printf("[pipeline] neo4j write errors: %v", res.Errors)
				writeErrors.Add(int32(len(res.Errors)))
			}
			log.Printf("[pipeline] neo4j write: %d nodes, %d edges written", res.NodesWritten, res.EdgesWritten)
		}()
	}

	// Vector embed + index (goroutine)
	if cfg.EmbedEndpoint == "" {
		log.Printf("[pipeline] WARNING: EmbedEndpoint not configured — vector indexing SKIPPED")
	}
	if cfg.Collections == nil {
		log.Printf("[pipeline] WARNING: Collections not configured — vector indexing SKIPPED")
	}
	if cfg.EmbedEndpoint != "" && cfg.Collections != nil {
		writeWg.Add(1)
		go func() {
			defer writeWg.Done()
			embedClient := cfg.EmbedClient
			if embedClient == nil {
				embedClient = embed.NewClient(cfg.EmbedEndpoint, cfg.EmbedModel, 16, 3)
			}

			coll := cfg.Collection
			if coll == "" {
				coll = "PipelineEntity_name"
			}
			if !cfg.Collections.Has(coll) {
				if err := cfg.Collections.Create(coll); err != nil {
					log.Printf("[pipeline] collection create %q: %v", coll, err)
					if cfg.StaticGraph != nil {
						writeErrors.Add(1)
						return
					}
				}
			}

			// --- Embed raw text chunks (for full-text search) ---
			tagsJSON := "[]"
			if len(cfg.Tags) > 0 {
				if b, err := json.Marshal(cfg.Tags); err == nil {
					tagsJSON = string(b)
				}
			}

			// Helper to build chunk metadata JSON
			buildChunkMeta := func(ch indexedChunk) string {
				meta := fmt.Sprintf(`{"text":%s,"dataset_id":%s,"room":%s,"tags":%s`,
					mustJSON(ch.text), mustJSON(cfg.DatasetID),
					mustJSON(cfg.Room), tagsJSON)
				if cfg.DocumentID != "" {
					meta += `,"document_id":` + mustJSON(cfg.DocumentID)
					meta += fmt.Sprintf(`,"content_revision":%d`, cfg.ContentRevision)
					meta += `,"generation":` + mustJSON(cfg.Generation) + `,"collection":` + mustJSON(cfg.Collection)
				}
				if cfg.DocumentTitle != "" {
					meta += `,"document_title":` + mustJSON(cfg.DocumentTitle)
				}
				if ch.section != "" {
					meta += `,"section":` + mustJSON(ch.section)
				}
				if ch.parentID != "" {
					meta += `,"parent_id":` + mustJSON(ch.parentID)
				}
				meta += "}"
				return meta
			}

			// Determine target collection for chunks
			chunkColl := coll
			if cfg.ParentChild {
				// In parent-child mode: children go to _child collection
				chunkColl = coll + "_child"
				if !cfg.Collections.Has(chunkColl) {
					if err := cfg.Collections.Create(chunkColl); err != nil {
						log.Printf("[pipeline] collection create %q: %v", chunkColl, err)
					}
				}
			}

			mainEncoder, err := embedClient.ForCollection(cfg.Collections, coll)
			if err != nil {
				log.Printf("[pipeline] collection encoder %q: %v", coll, err)
				writeErrors.Add(1)
				return
			}
			chunkEncoder := mainEncoder
			if chunkColl != coll {
				chunkEncoder, err = embedClient.ForCollection(cfg.Collections, chunkColl)
				if err != nil {
					log.Printf("[pipeline] child collection encoder %q: %v", chunkColl, err)
					writeErrors.Add(1)
					return
				}
			}
			chunkInserted := 0
			// Collect embed texts (with contextual headers) and original texts
			embedTexts := make([]string, 0, len(allChunks))
			chunkIDs := make([]string, 0, len(allChunks))
			chunkMetas := make([]indexedChunk, 0, len(allChunks))
			for _, ch := range allChunks {
				if len(ch.text) > 30 { // skip tiny fragments
					et := ch.embedTxt
					if et == "" {
						et = ch.text
					}
					embedTexts = append(embedTexts, et)
					chunkIDs = append(chunkIDs, ch.id)
					chunkMetas = append(chunkMetas, ch)
				}
			}
			if len(embedTexts) > 0 {
				chunkVecs, err := chunkEncoder.EmbedTexts(ctx, embedTexts)
				if err != nil {
					log.Printf("[pipeline] chunk embed FAILED (%d chunks): %v", len(embedTexts), err)
					writeErrors.Add(1)
				} else {
					for i, vec := range chunkVecs {
						if i < len(chunkIDs) {
							meta := buildChunkMeta(chunkMetas[i])
							if err := chunkEncoder.InsertVector(cfg.Collections, chunkColl, chunkIDs[i], vec, meta); err != nil {
								log.Printf("[pipeline] chunk insert error: %v", err)
								writeErrors.Add(1)
							} else {
								chunkInserted++
								if cfg.BM25Indexes != nil {
									idx := cfg.BM25Indexes.GetOrCreate(chunkColl, func(coll string, created *bm25.Index) {
										if cfg.BM25Store != nil {
											cfg.BM25Store.Attach(coll, created)
										}
									})
									idx.Add(chunkIDs[i], chunkMetas[i].text, meta)
								}
							}
						}
					}
					log.Printf("[pipeline] chunk write: %d/%d raw chunks embedded into %q", chunkInserted, len(embedTexts), chunkColl)
				}
			}

			// Embed parent chunks for parent-child mode (into main collection)
			if cfg.ParentChild && len(allParentChunks) > 0 {
				parentEmbedTexts := make([]string, 0, len(allParentChunks))
				parentIDs := make([]string, 0, len(allParentChunks))
				parentMetas := make([]indexedChunk, 0, len(allParentChunks))
				for _, ch := range allParentChunks {
					if len(ch.text) > 30 {
						et := ch.embedTxt
						if et == "" {
							et = ch.text
						}
						parentEmbedTexts = append(parentEmbedTexts, et)
						parentIDs = append(parentIDs, ch.id)
						parentMetas = append(parentMetas, ch)
					}
				}
				if len(parentEmbedTexts) > 0 {
					pVecs, err := mainEncoder.EmbedTexts(ctx, parentEmbedTexts)
					if err != nil {
						log.Printf("[pipeline] parent embed FAILED: %v", err)
						writeErrors.Add(1)
					} else {
						parentInserted := 0
						for i, vec := range pVecs {
							if i < len(parentIDs) {
								meta := buildChunkMeta(parentMetas[i])
								if err := mainEncoder.InsertVector(cfg.Collections, coll, parentIDs[i], vec, meta); err != nil {
									log.Printf("[pipeline] parent insert error: %v", err)
									writeErrors.Add(1)
								} else {
									parentInserted++
								}
							}
						}
						log.Printf("[pipeline] parent write: %d/%d parent chunks embedded into %q", parentInserted, len(parentEmbedTexts), coll)
					}
				}
			}

			// Embed node names/descriptions (skipped in RAG mode — no entities)
			if !cfg.SkipGraph {
				texts := make([]string, len(dedupResult.Nodes))
				for i, n := range dedupResult.Nodes {
					t := n.Name
					if n.Description != "" {
						t += ": " + n.Description
					}
					texts[i] = t
				}

				inserted := 0
				if len(texts) > 0 {
					vecs, err := mainEncoder.EmbedTexts(ctx, texts)
					if err != nil {
						log.Printf("[pipeline] embed FAILED (%d texts): %v", len(texts), err)
						writeErrors.Add(1)
						// Don't return — continue to triplets which may use different texts
					} else {
						for i, n := range dedupResult.Nodes {
							if i < len(vecs) {
								meta := documentMetadata(cfg, map[string]any{"name": n.Name, "type": n.Type, "description": n.Description})
								if err := mainEncoder.InsertVector(cfg.Collections, coll, n.ID, vecs[i], meta); err != nil {
									log.Printf("[pipeline] vector insert %q error: %v", n.Name, err)
									writeErrors.Add(1)
								} else {
									inserted++
									// Update BM25 index for lexical search
									if cfg.BM25Indexes != nil {
										if idx := cfg.BM25Indexes.Get(coll); idx != nil {
											idx.Add(n.ID, texts[i], meta)
										}
									}
								}
							}
						}
						log.Printf("[pipeline] vector write: %d/%d entities embedded into %q", inserted, len(texts), coll)
					}
				}

				// Embed triplets if requested
				if cfg.GenerateTriplets && len(dedupResult.Triplets) > 0 {
					tripletColl := "Triplet_text"
					if !cfg.Collections.Has(tripletColl) {
						if err := cfg.Collections.Create(tripletColl); err != nil {
							log.Printf("[pipeline] collection create %q: %v", tripletColl, err)
						}
					}
					tripletTexts := make([]string, len(dedupResult.Triplets))
					for i, t := range dedupResult.Triplets {
						tripletTexts[i] = t.Text
					}
					tripletEncoder, err := embedClient.ForCollection(cfg.Collections, tripletColl)
					if err != nil {
						log.Printf("[pipeline] triplet collection encoder: %v", err)
						writeErrors.Add(1)
						return
					}
					if tvecs, err := tripletEncoder.EmbedTexts(ctx, tripletTexts); err != nil {
						log.Printf("[pipeline] triplet embed FAILED: %v", err)
						writeErrors.Add(1)
					} else {
						tripletInserted := 0
						for i, t := range dedupResult.Triplets {
							if i < len(tvecs) {
								meta := documentMetadata(cfg, map[string]any{"from": t.FromNodeID, "to": t.ToNodeID, "text": t.Text})
								if err := tripletEncoder.InsertVector(cfg.Collections, tripletColl, t.ID, tvecs[i], meta); err != nil {
									log.Printf("[pipeline] triplet insert error: %v", err)
									writeErrors.Add(1)
								} else {
									tripletInserted++
								}
							}
						}
						log.Printf("[pipeline] triplet write: %d/%d triplets into %q", tripletInserted, len(tripletTexts), tripletColl)
					}
				}
			} // end if !cfg.SkipGraph (entity + triplet embedding)
		}()
	}

	// PostgreSQL graph upsert (goroutine, parallel with Neo4j + vector) — skipped in RAG mode
	if cfg.DB != nil && !cfg.SkipGraph {
		writeWg.Add(1)
		go func() {
			defer writeWg.Done()
			nw, ew, err := UpsertGraphToPostgres(ctx, cfg.DB, cfg.DatasetID, dedupResult.Nodes, dedupResult.Edges)
			if err != nil {
				log.Printf("[pipeline] pg upsert: %v", err)
				writeErrors.Add(1)
			} else {
				log.Printf("[pipeline] pg upsert: %d nodes, %d edges", nw, ew)
			}
		}()
	}

	writeWg.Wait()

	// --- Stage 5: Community Detection + Hierarchical Summarization ---
	// Global community rebuilding has no per-source ACL. Dataset ingestion
	// leaves it to the explicitly authorized global maintenance operation.
	communitiesDetected := 0
	if cfg.StaticGraph == nil && cfg.DatasetID == "" && cfg.DocumentID == "" && !cfg.SkipGraph && cfg.DB != nil && len(dedupResult.Nodes) >= 3 {
		progressCh <- Progress{Stage: "communities", Message: "detecting communities", ElapsedMs: ms(start)}

		commCfg := community.DefaultConfig()
		if cfg.CommunityResolution > 0 {
			commCfg.Resolution = cfg.CommunityResolution
		}
		sumCfg := community.SummarizeConfig{
			LLMProvider: cfg.LLMProvider, LLMModel: cfg.LLMModel,
			EmbedClient: cfg.EmbedClient, Collections: cfg.Collections,
			DB: cfg.DB, LLMCache: cfg.LLMCache, Concurrency: 3, MinMembers: 3, MaxContext: 50,
		}
		if sumCfg.EmbedClient == nil && cfg.EmbedEndpoint != "" {
			sumCfg.EmbedClient = embed.NewClient(cfg.EmbedEndpoint, cfg.EmbedModel, 16, 3)
		}
		dendro, communityErr := community.RebuildPublished(ctx, commCfg, sumCfg, sqlcompat.CurrentProvider() == sqlcompat.SQLite)
		if communityErr != nil {
			log.Printf("[pipeline] community publication: %v", communityErr)
			writeErrors.Add(1)
		} else if dendro != nil {
			for _, level := range dendro.Levels {
				communitiesDetected += len(level)
			}
		}
	}

	// --- Done ---
	if err := ctx.Err(); err != nil {
		return err
	}
	if n := writeErrors.Load(); n > 0 {
		progressCh <- Progress{
			Stage: "complete", ItemsTotal: len(texts), ItemsProcessed: len(texts),
			ChunksCreated:     len(allChunks),
			EntitiesExtracted: len(dedupResult.Nodes), EdgesExtracted: len(dedupResult.Edges),
			NodesWritten: int(nodesWritten.Load()), EdgesWritten: int(edgesWritten.Load()),
			Message:   fmt.Sprintf("pipeline finished with %d write error(s)", n),
			ElapsedMs: ms(start),
		}
		return fmt.Errorf("%d stage-4 write(s) failed; run reported COMPLETED in error previously — check Neo4j/vector/PG health", n)
	}

	progressCh <- Progress{
		Stage: "complete", ItemsTotal: len(texts), ItemsProcessed: len(texts),
		ChunksCreated:     len(allChunks),
		EntitiesExtracted: len(dedupResult.Nodes), EdgesExtracted: len(dedupResult.Edges),
		NodesWritten: int(nodesWritten.Load()), EdgesWritten: int(edgesWritten.Load()),
		Message:   "pipeline complete",
		ElapsedMs: ms(start),
	}

	return nil
}
