package grpc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/stek0v/levara/internal/metrics"
	"github.com/stek0v/levara/internal/store"
	"github.com/stek0v/levara/pipeline"
	"github.com/stek0v/levara/pkg/access"
	"github.com/stek0v/levara/pkg/aggregator"
	"github.com/stek0v/levara/pkg/bm25"
	"github.com/stek0v/levara/pkg/chunker"
	"github.com/stek0v/levara/pkg/embed"
	"github.com/stek0v/levara/pkg/extract"
	"github.com/stek0v/levara/pkg/fileio"
	"github.com/stek0v/levara/pkg/graph"
	"github.com/stek0v/levara/pkg/graphdb"
	"github.com/stek0v/levara/pkg/ingest"
	"github.com/stek0v/levara/pkg/llmcache"
	"github.com/stek0v/levara/pkg/orchestrator"
	"github.com/stek0v/levara/pkg/rerank"
	"github.com/stek0v/levara/pkg/storage"
	"github.com/stek0v/levara/pkg/temporal"
	pb "github.com/stek0v/levara/proto/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Service implements the LevaraService gRPC server.
type Service struct {
	documentCognifyStart func(context.Context, access.MetadataActor, *pb.DocumentCognifyReq) (string, error)
	documentCognifyWatch func(context.Context, access.MetadataActor, string, func(*pb.DocumentCognifyStatus) error) error

	fileStorage       storage.Storage
	ingestPath        string
	ingestDB          *sql.DB
	ingestRequireAuth bool
	ingestQ           func(string) string
	pb.UnimplementedLevaraServiceServer
	collections  *store.CollectionManager
	cluster      *store.Cluster // legacy: for non-collection operations
	dim          int
	llmCache     *llmcache.Cache
	bm25Indexes  *bm25.IndexRegistry
	bm25Store    *bm25.SnapshotStore
	graphCaches  map[string]*graphdb.CachedWriter
	graphCacheMu sync.Mutex
	// Shared embed client + defaults (T3 / P3.1). When req.EmbedEndpoint is
	// empty the handlers fall back to embedClient so gRPC traffic can reuse
	// the same TCP pool as HTTP/MCP. Per-request endpoints still build their
	// own *embed.Client.
	embedClient   *embed.Client
	embedEndpoint string
	embedModel    string
}

// NewService creates a gRPC service backed by CollectionManager.
func NewService(collections *store.CollectionManager, cluster *store.Cluster, dim int) *Service {
	return NewServiceWithBM25(collections, cluster, dim, nil)
}

// NewServiceWithBM25 shares the server's registry across transports.
// A nil registry gives the service its own collection indexes.
func NewServiceWithBM25(collections *store.CollectionManager, cluster *store.Cluster, dim int, indexes *bm25.IndexRegistry) *Service {
	if indexes == nil {
		indexes = bm25.NewIndexRegistry()
	}
	return &Service{
		collections: collections,
		cluster:     cluster,
		dim:         dim,
		llmCache:    llmcache.New(10000, 0),
		bm25Indexes: indexes,
		graphCaches: make(map[string]*graphdb.CachedWriter),
	}
}

// SetIngestStorage routes console ingestion through the same backend as HTTP.
func (s *Service) SetIngestStorage(path string, backend storage.Storage) {
	s.ingestPath = path
	s.fileStorage = backend
}

func (s *Service) SetIngestMetadata(db *sql.DB, requireAuth bool, rewrite func(string) string) {
	s.ingestDB, s.ingestRequireAuth = db, requireAuth
	s.ingestQ = rewrite
}

// SetEmbedDefaults wires the process-wide *embed.Client (T3 shared pool) plus
// the env-provided endpoint/model fallback. Handlers use this when the request
// omits embed_endpoint. Called once at startup from cmd/server/main.go.
func (s *Service) SetEmbedDefaults(client *embed.Client, endpoint, model string) {
	s.embedClient = client
	s.embedEndpoint = endpoint
	s.embedModel = model
}

// resolveEmbedClient returns the shared embed client when the request omits
// embed_endpoint, otherwise constructs a per-request one. Mirrors the orchestrator
// pattern (pkg/orchestrator/pipeline.go) so gRPC stops fanning out fresh HTTP
// pools on every search.
func (s *Service) resolveEmbedClient(reqEndpoint, reqModel string, batchSize, concurrency int) (*embed.Client, error) {
	if reqEndpoint == "" || s.embedClient.RoutingEnabled() {
		if s.embedClient == nil {
			return nil, status.Errorf(codes.InvalidArgument, "embed_endpoint required (no server default configured)")
		}
		return s.embedClient, nil
	}
	model := reqModel
	if model == "" {
		model = "text-embedding-3-small"
	}
	if batchSize <= 0 {
		batchSize = 16
	}
	if concurrency <= 0 {
		concurrency = 1
	}
	return embed.NewClient(reqEndpoint, model, batchSize, concurrency), nil
}

// collectionEncoder keeps explicit gRPC overrides on the collection's configured
// route. Deployments without a route registry retain per-request providers.
func (s *Service) collectionEncoder(base *embed.Client, collection, endpoint, model string) (*embed.Client, error) {
	client, err := base.ForCollection(s.collections, collection)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
	}
	if client.RoutingEnabled() && ((model != "" && model != client.Model()) ||
		(endpoint != "" && strings.TrimRight(endpoint, "/") != strings.TrimRight(client.Endpoint(), "/"))) {
		return nil, status.Errorf(codes.FailedPrecondition, "embedding override conflicts with the configured collection contract")
	}
	return client, nil
}

// BM25Indexes returns the shared BM25 index registry for HTTP handlers.
// The registry is concurrency-safe: search/autosave readers and
// cognify/workspace writers no longer race on the underlying map (H2).
func (s *Service) BM25Indexes() *bm25.IndexRegistry {
	return s.bm25Indexes
}

// SetBM25Store enables disk persistence for BM25 indexes created by gRPC.
func (s *Service) SetBM25Store(store *bm25.SnapshotStore) {
	s.bm25Store = store
	if store == nil {
		return
	}
	for collection, idx := range s.bm25Indexes.Snapshot() {
		store.Attach(collection, idx)
	}
}

func (s *Service) CreateCollection(_ context.Context, req *pb.CreateCollectionReq) (*pb.StatusResp, error) {
	if req.Name == "" {
		return &pb.StatusResp{Ok: false, Error: "name is required"}, nil
	}
	if err := s.collections.Create(req.Name); err != nil {
		return &pb.StatusResp{Ok: false, Error: err.Error()}, nil
	}
	return &pb.StatusResp{Ok: true}, nil
}

func (s *Service) DropCollection(_ context.Context, req *pb.DropCollectionReq) (*pb.StatusResp, error) {
	if err := s.collections.Drop(req.Name); err != nil {
		return &pb.StatusResp{Ok: false, Error: err.Error()}, nil
	}
	return &pb.StatusResp{Ok: true}, nil
}

func (s *Service) ListCollections(_ context.Context, _ *pb.Empty) (*pb.ListCollectionsResp, error) {
	return &pb.ListCollectionsResp{Collections: s.collections.List()}, nil
}

func (s *Service) HasCollection(_ context.Context, req *pb.HasCollectionReq) (*pb.HasCollectionResp, error) {
	return &pb.HasCollectionResp{Exists: s.collections.Has(req.Name)}, nil
}

func (s *Service) Insert(_ context.Context, req *pb.InsertReq) (*pb.StatusResp, error) {
	resp, _ := s.insert(req)
	return resp, nil
}

func (s *Service) insert(req *pb.InsertReq) (*pb.StatusResp, error) {
	if req.Collection == "" || req.Id == "" || len(req.Vector) == 0 {
		err := fmt.Errorf("%w: collection, id, and vector are required", errV2InvalidArgument)
		return &pb.StatusResp{Ok: false, Error: "collection, id, and vector are required"}, err
	}

	var meta map[string]any
	if req.MetadataJson != "" {
		if err := json.Unmarshal([]byte(req.MetadataJson), &meta); err != nil {
			cause := fmt.Errorf("%w: invalid metadata JSON: %v", errV2InvalidArgument, err)
			return &pb.StatusResp{Ok: false, Error: cause.Error()}, cause
		}
	}

	if err := s.collections.Insert(req.Collection, req.Id, req.Vector, meta); err != nil {
		return &pb.StatusResp{Ok: false, Error: err.Error()}, err
	}
	return &pb.StatusResp{Ok: true}, nil
}

func (s *Service) BatchInsert(_ context.Context, req *pb.BatchInsertReq) (*pb.BatchInsertResp, error) {
	resp, _ := s.batchInsert(req)
	return resp, nil
}

func (s *Service) batchInsert(req *pb.BatchInsertReq) (*pb.BatchInsertResp, []error) {
	if req.Collection == "" || len(req.Records) == 0 {
		return &pb.BatchInsertResp{Failed: int32(len(req.Records)), Errors: []string{"collection and records are required"}}, nil
	}

	if idx := s.bm25Indexes.Get(req.Collection); idx != nil {
		if err := idx.Ready(); err != nil {
			return &pb.BatchInsertResp{Failed: int32(len(req.Records)), Errors: []string{"BM25 index unavailable"}}, []error{err}
		}
	}
	items := make([]store.BatchItem, 0, len(req.Records))
	originalIndexes := make([]int, 0, len(req.Records))
	var errs []error
	for i, r := range req.Records {
		var meta map[string]any
		if r.MetadataJson != "" {
			if err := json.Unmarshal([]byte(r.MetadataJson), &meta); err != nil {
				errs = append(errs, &store.BatchError{Index: i, ID: r.Id, Err: fmt.Errorf("%w: invalid metadata JSON: %v", errV2InvalidArgument, err)})
				continue
			}
		}
		items = append(items, store.BatchItem{
			ID:     r.Id,
			Vector: r.Vector,
			Data:   meta,
		})
		originalIndexes = append(originalIndexes, i)
	}

	for _, itemErr := range s.collections.BatchInsert(req.Collection, items) {
		var failure *store.BatchError
		if errors.As(itemErr, &failure) && failure.Index >= 0 && failure.Index < len(originalIndexes) {
			original := originalIndexes[failure.Index]
			errs = append(errs, &store.BatchError{Index: original, ID: req.Records[original].Id, Err: failure.Err})
		} else {
			errs = append(errs, itemErr)
		}
	}
	sort.SliceStable(errs, func(i, j int) bool {
		var left, right *store.BatchError
		return errors.As(errs[i], &left) && errors.As(errs[j], &right) && left.Index < right.Index
	})
	failed := make(map[int]struct{}, len(errs))
	for _, err := range errs {
		var batchErr *store.BatchError
		if errors.As(err, &batchErr) {
			failed[batchErr.Index] = struct{}{}
		}
	}

	// Auto dual-index: also add to BM25 for hybrid search
	idx := s.getBM25Index(req.Collection)
	for i, r := range req.Records {
		if _, skip := failed[i]; skip {
			continue
		}
		// Extract text from metadata for BM25
		text := ""
		if r.MetadataJson != "" {
			var meta map[string]any
			if json.Unmarshal([]byte(r.MetadataJson), &meta) == nil {
				if t, ok := meta["text"].(string); ok {
					text = t
				} else if t, ok := meta["name"].(string); ok {
					text = t
				}
			}
		}
		if text != "" {
			idx.Add(r.Id, text, r.MetadataJson)
		}
	}

	resp := &pb.BatchInsertResp{
		Inserted: int32(len(req.Records) - len(errs)),
		Failed:   int32(len(errs)),
	}
	for _, e := range errs {
		resp.Errors = append(resp.Errors, e.Error())
	}
	return resp, errs
}

func (s *Service) Delete(_ context.Context, req *pb.DeleteReq) (*pb.DeleteResp, error) {
	resp, _ := s.batchDelete(req)
	return resp, nil
}

func (s *Service) batchDelete(req *pb.DeleteReq) (*pb.DeleteResp, []error) {
	if req.Collection == "" || len(req.Ids) == 0 {
		return &pb.DeleteResp{Failed: int32(len(req.Ids)), Errors: []string{"collection and ids are required"}}, nil
	}

	errs := s.collections.BatchDelete(req.Collection, req.Ids)

	resp := &pb.DeleteResp{
		Deleted: int32(len(req.Ids) - len(errs)),
		Failed:  int32(len(errs)),
	}
	for _, e := range errs {
		resp.Errors = append(resp.Errors, e.Error())
	}
	return resp, errs
}

func (s *Service) Search(_ context.Context, req *pb.SearchReq) (*pb.SearchResp, error) {
	if req.Collection == "" || len(req.Vector) == 0 {
		return nil, status.Error(codes.InvalidArgument, "collection and vector are required")
	}

	topK := int(req.TopK)
	if topK <= 0 {
		topK = 10
	}

	results, err := s.collections.Search(req.Collection, req.Vector, topK)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "collection %q: %v", req.Collection, err)
	}

	pbResults := make([]*pb.SearchResult, 0, len(results))
	for _, r := range results {
		pbResults = append(pbResults, &pb.SearchResult{
			Id:           r.ID,
			Score:        r.Score,
			MetadataJson: string(r.Data),
		})
	}

	return &pb.SearchResp{Results: pbResults}, nil
}

func (s *Service) GetByID(_ context.Context, req *pb.GetByIDReq) (*pb.GetByIDResp, error) {
	if req.Collection == "" || len(req.Ids) == 0 {
		return &pb.GetByIDResp{}, nil
	}

	db, release, err := s.collections.Acquire(req.Collection)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "collection %q not found", req.Collection)
	}

	defer release()
	records := make([]*pb.RecordEntry, 0, len(req.Ids))
	for _, id := range req.Ids {
		_, meta, found := db.Get(id)
		entry := &pb.RecordEntry{Id: id, Found: found}
		if found && meta != nil {
			entry.MetadataJson = string(meta)
		}
		records = append(records, entry)
	}

	return &pb.GetByIDResp{Records: records}, nil
}

func (s *Service) ChunkText(_ context.Context, req *pb.ChunkTextReq) (*pb.ChunkTextResp, error) {
	minChars := int(req.MinChunkChars)
	if minChars <= 0 {
		minChars = chunker.DefaultMinChunkChars
	}
	maxChars := int(req.MaxChunkChars)
	if maxChars <= 0 {
		maxChars = chunker.DefaultMaxChunkChars
	}

	var chunks []chunker.Chunk
	switch req.Strategy {
	case "paragraph":
		chunks = chunker.ChunkByParagraphSimple(req.Text, minChars, req.DocumentId)
	case "sentence":
		chunks = chunker.ChunkBySentence(req.Text, minChars, maxChars, req.DocumentId)
	default: // "merged" or empty
		chunks = chunker.ChunkByParagraphMerged(req.Text, minChars, maxChars, req.DocumentId)
	}

	pbChunks := make([]*pb.TextChunk, len(chunks))
	for i, c := range chunks {
		pbChunks[i] = &pb.TextChunk{
			Id:         c.ID,
			Text:       c.Text,
			Chapter:    int32(c.Chapter),
			ChunkIndex: int32(c.ChunkIndex),
			CutType:    c.CutType,
		}
	}
	return &pb.ChunkTextResp{Chunks: pbChunks}, nil
}

func (s *Service) Info(ctx context.Context, _ *pb.Empty) (*pb.InfoResp, error) {
	var collections []string
	if private, _ := ctx.Value(ctxPrivateInfoKey{}).(bool); !private {
		collections = s.collections.List()
	}
	return &pb.InfoResp{
		Dimension:   int32(s.dim),
		Shards:      int32(s.cluster.NumShards()),
		Status:      "ready",
		Collections: collections,
	}, nil
}

func (s *Service) ProcessTriplets(_ context.Context, req *pb.ProcessTripletsReq) (*pb.ProcessTripletsResp, error) {
	// Build node map
	nodeMap := make(map[string]string, len(req.Nodes)) // id → text
	for _, n := range req.Nodes {
		if _, exists := nodeMap[n.Id]; !exists {
			nodeMap[n.Id] = n.Text
		}
	}

	seenIDs := make(map[string]bool)
	var triplets []*pb.TripletResult
	skipped := 0

	for _, edge := range req.Edges {
		sourceText, sourceOK := nodeMap[edge.SourceId]
		targetText, targetOK := nodeMap[edge.TargetId]
		if !sourceOK || !targetOK {
			skipped++
			continue
		}
		if edge.RelationshipName == "" {
			skipped++
			continue
		}

		// Relationship text: edge_text or fallback to relationship_name
		relText := edge.EdgeText
		if relText == "" {
			relText = edge.RelationshipName
		}

		// Generate dedup key
		dedupInput := edge.SourceId + edge.RelationshipName + edge.TargetId
		dedupInput = strings.ToLower(dedupInput)
		dedupInput = strings.ReplaceAll(dedupInput, " ", "_")
		dedupInput = strings.ReplaceAll(dedupInput, "'", "")
		tripletID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(dedupInput)).String()

		if seenIDs[tripletID] {
			skipped++
			continue
		}
		seenIDs[tripletID] = true

		// Format embeddable text
		embeddableText := strings.TrimSpace(
			fmt.Sprintf("%s -› %s-›%s", sourceText, relText, targetText),
		)

		triplets = append(triplets, &pb.TripletResult{
			Id:         tripletID,
			FromNodeId: edge.SourceId,
			ToNodeId:   edge.TargetId,
			Text:       embeddableText,
		})
	}

	return &pb.ProcessTripletsResp{
		Triplets: triplets,
		Created:  int32(len(triplets)),
		Skipped:  int32(skipped),
	}, nil
}

func (s *Service) HashFiles(_ context.Context, req *pb.HashFilesReq) (*pb.HashFilesResp, error) {
	maxConcurrent := int(req.MaxConcurrent)
	results := fileio.HashFiles(req.FilePaths, maxConcurrent)

	pbResults := make([]*pb.FileHash, len(results))
	for i, r := range results {
		pbResults[i] = &pb.FileHash{
			FilePath: r.FilePath,
			Sha256:   r.SHA256,
			FileSize: r.FileSize,
			MimeType: r.MimeType,
			Error:    r.Error,
		}
	}
	return &pb.HashFilesResp{Results: pbResults}, nil
}

func (s *Service) ListDirectory(_ context.Context, req *pb.ListDirectoryReq) (*pb.ListDirectoryResp, error) {
	files := fileio.ListDirectory(req.RootPath, req.Recursive, req.Extensions)
	return &pb.ListDirectoryResp{
		FilePaths: files,
		Total:     int32(len(files)),
	}, nil
}

func (s *Service) AggregateSearch(_ context.Context, req *pb.AggregateSearchReq) (*pb.AggregateSearchResp, error) {
	edges := make([]aggregator.ScoredEdge, len(req.Edges))
	for i, e := range req.Edges {
		edges[i] = aggregator.ScoredEdge{
			SourceID: e.SourceId, SourceName: e.SourceName, SourceText: e.SourceText,
			SourceDist:       e.SourceDistance,
			TargetID:         e.TargetId,
			TargetName:       e.TargetName,
			TargetText:       e.TargetText,
			TargetDist:       e.TargetDistance,
			RelationshipName: e.RelationshipName,
			EdgeDist:         e.EdgeDistance,
		}
	}

	result := aggregator.Aggregate(edges, int(req.TopK))

	resp := &pb.AggregateSearchResp{
		FormattedContext: result.FormattedContext,
		UniqueNodes:      int32(result.UniqueNodeCount),
	}
	for _, r := range result.RankedEdges {
		resp.RankedEdges = append(resp.RankedEdges, &pb.RankedEdge{
			SourceId: r.SourceID, SourceName: r.SourceName,
			TargetId: r.TargetID, TargetName: r.TargetName,
			RelationshipName: r.RelationshipName,
			Score:            r.Score,
		})
	}
	return resp, nil
}

func (s *Service) Compact(_ context.Context, _ *pb.Empty) (*pb.CompactResp, error) {
	err := s.collections.Checkpoint()
	resp := &pb.CompactResp{CollectionsCompacted: int32(len(s.collections.List()))}
	if err != nil {
		resp.Error = err.Error()
	}
	return resp, nil
}

// SearchTriplets performs in-memory triplet search scoring on a pre-loaded graph.
// The caller supplies the graph structure + vector distances from DB search;
// Go does the scoring and top-k selection (100-400x faster than Python).
func (s *Service) SearchTriplets(_ context.Context, req *pb.SearchTripletsReq) (*pb.SearchTripletsResp, error) {
	penalty := req.DistancePenalty
	if penalty <= 0 {
		penalty = graph.DefaultDistancePenalty
	}
	topK := int(req.TopK)
	if topK <= 0 {
		topK = 5
	}

	// Build in-memory graph
	g := graph.NewGraph(penalty)

	for _, n := range req.Nodes {
		g.AddNode(n.Id, n.Name, n.Description, n.Type, n.Text)
	}
	for _, e := range req.Edges {
		g.AddEdge(e.Node1Id, e.Node2Id, e.RelationshipType, e.EdgeText, e.EdgeTypeId)
	}

	// Map node distances (from multiple collections)
	for _, coll := range req.NodeDistances {
		entries := make([]graph.DistanceEntry, len(coll.Entries))
		for i, e := range coll.Entries {
			entries[i] = graph.DistanceEntry{ID: e.Id, Distance: e.Distance}
		}
		g.MapNodeDistances(entries)
	}

	// Map edge distances
	if len(req.EdgeDistances) > 0 {
		entries := make([]graph.DistanceEntry, len(req.EdgeDistances))
		for i, e := range req.EdgeDistances {
			entries[i] = graph.DistanceEntry{ID: e.Id, Distance: e.Distance}
		}
		g.MapEdgeDistances(entries)
	}

	// Score and rank
	results := g.SearchTopK(topK)

	// Convert to proto
	triplets := make([]*pb.ScoredTriplet, len(results))
	for i, r := range results {
		triplets[i] = &pb.ScoredTriplet{
			Node1Id:          r.Node1.ID,
			Node1Name:        r.Node1.Name,
			Node1Description: r.Node1.Description,
			Node2Id:          r.Node2.ID,
			Node2Name:        r.Node2.Name,
			Node2Description: r.Node2.Description,
			RelationshipType: r.Edge.RelationshipType,
			EdgeText:         r.Edge.EdgeText,
			Score:            r.Score,
		}
	}

	formatted := graph.FormatTriplets(results)

	return &pb.SearchTripletsResp{
		Triplets:         triplets,
		FormattedContext: formatted,
	}, nil
}

// DeduplicateGraph removes duplicate nodes/edges and generates triplets.
// Mirrors Levara's deduplicate_nodes_and_edges + _create_triplets_from_graph.
func (s *Service) DeduplicateGraph(_ context.Context, req *pb.DeduplicateGraphReq) (*pb.DeduplicateGraphResp, error) {
	nodes := make([]graph.DedupNode, len(req.Nodes))
	for i, n := range req.Nodes {
		nodes[i] = graph.DedupNode{
			ID: n.Id, Name: n.Name, Description: n.Description,
			Type: n.Type, Text: n.Text,
		}
	}

	edges := make([]graph.DedupEdge, len(req.Edges))
	for i, e := range req.Edges {
		edges[i] = graph.DedupEdge{
			SourceID: e.SourceId, TargetID: e.TargetId,
			RelationshipName: e.RelationshipName, EdgeText: e.EdgeText,
		}
	}

	result := graph.Deduplicate(nodes, edges)

	// Convert back to proto
	pbNodes := make([]*pb.DedupNodeMsg, len(result.Nodes))
	for i, n := range result.Nodes {
		pbNodes[i] = &pb.DedupNodeMsg{
			Id: n.ID, Name: n.Name, Description: n.Description,
			Type: n.Type, Text: n.Text,
		}
	}

	pbEdges := make([]*pb.DedupEdgeMsg, len(result.Edges))
	for i, e := range result.Edges {
		pbEdges[i] = &pb.DedupEdgeMsg{
			SourceId: e.SourceID, TargetId: e.TargetID,
			RelationshipName: e.RelationshipName, EdgeText: e.EdgeText,
		}
	}

	pbTriplets := make([]*pb.TripletResult, len(result.Triplets))
	for i, t := range result.Triplets {
		pbTriplets[i] = &pb.TripletResult{
			Id: t.ID, FromNodeId: t.FromNodeID,
			ToNodeId: t.ToNodeID, Text: t.Text,
		}
	}

	return &pb.DeduplicateGraphResp{
		Nodes:        pbNodes,
		Edges:        pbEdges,
		Triplets:     pbTriplets,
		NodesRemoved: int32(len(req.Nodes) - len(result.Nodes)),
		EdgesRemoved: int32(len(req.Edges) - len(result.Edges)),
	}, nil
}

// BatchEmbedAndIndex embeds texts and inserts vectors into collections in one call.
// Replaces Python's index_data_points asyncio.gather pattern with Go goroutines.
func (s *Service) BatchEmbedAndIndex(ctx context.Context, req *pb.BatchEmbedAndIndexReq) (*pb.BatchEmbedAndIndexResp, error) {
	embedClient, err := s.resolveEmbedClient(req.EmbedEndpoint, req.EmbedModel, int(req.BatchSize), int(req.Concurrency))
	if err != nil {
		return nil, err
	}

	var totalEmbedded, totalIndexed, collectionsCreated int32
	var errs []string

	for _, group := range req.Groups {
		if group.Collection == "" || len(group.Items) == 0 {
			continue
		}

		client, err := s.collectionEncoder(embedClient, group.Collection, req.EmbedEndpoint, req.EmbedModel)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		// Create collection if needed
		if !s.collections.Has(group.Collection) {
			if err := s.collections.Create(group.Collection); err != nil {
				errs = append(errs, fmt.Sprintf("create %s: %v", group.Collection, err))
				continue
			}
			collectionsCreated++
		}

		// Extract texts for embedding
		texts := make([]string, len(group.Items))
		for i, item := range group.Items {
			texts[i] = item.Text
		}

		// Embed all texts (batched + concurrent internally)
		vectors, err := client.EmbedTexts(ctx, texts)
		if err != nil {
			errs = append(errs, fmt.Sprintf("embed %s: %v", group.Collection, err))
			continue
		}
		totalEmbedded += int32(len(vectors))

		// Batch insert into collection
		for i, item := range group.Items {
			if i >= len(vectors) {
				break
			}
			meta := item.MetadataJson
			if meta == "" {
				meta = "{}"
			}
			if err := client.InsertVector(s.collections, group.Collection, item.Id, vectors[i], meta); err != nil {
				errs = append(errs, fmt.Sprintf("insert %s/%s: %v", group.Collection, item.Id, err))
				continue
			}
			totalIndexed++
		}
	}

	return &pb.BatchEmbedAndIndexResp{
		TotalEmbedded:      totalEmbedded,
		TotalIndexed:       totalIndexed,
		CollectionsCreated: collectionsCreated,
		Errors:             errs,
	}, nil
}

// BatchWriteGraph writes nodes and edges to Neo4j in batch via UNWIND+MERGE.
// Creates a short-lived Neo4j connection per call (caller provides credentials).
// parseGraphBatchProperties preserves the wire spelling of temporal numbers while
// keeping ordinary properties on the existing float64 JSON decoding contract.
func parseGraphBatchProperties(input string, preserveTemporal bool) (map[string]any, error) {
	if input == "" {
		return map[string]any{}, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return map[string]any{}, nil
	}
	bounds := map[string]json.Number{}
	for _, key := range []string{"valid_from", "valid_until"} {
		value := strings.TrimSpace(string(raw[key]))
		if preserveTemporal && len(value) > 0 && (value[0] == '-' || (value[0] >= '0' && value[0] <= '9')) {
			bounds[key] = json.Number(value)
			delete(raw, key)
		}
	}
	ordinary, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var props map[string]any
	if err := json.Unmarshal(ordinary, &props); err != nil {
		return nil, err
	}
	for key, value := range bounds {
		props[key] = value
	}
	return props, nil
}

func (s *Service) BatchWriteGraph(ctx context.Context, req *pb.BatchWriteGraphReq) (*pb.BatchWriteGraphResp, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if err := validateNeo4jURL(req.Neo4JUrl); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	// Validate the complete batch before connecting to the external database.
	nodes := make([]graphdb.NodeRecord, len(req.Nodes))
	for i, n := range req.Nodes {
		if n == nil {
			return nil, status.Errorf(codes.InvalidArgument, "node %d required", i)
		}
		props, err := parseGraphBatchProperties(n.PropertiesJson, false)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "node %d properties: %v", i, err)
		}
		nodes[i] = graphdb.NodeRecord{ID: n.Id, Label: n.Label, Properties: props}
	}
	edges := make([]graphdb.EdgeRecord, len(req.Edges))
	for i, e := range req.Edges {
		if e == nil {
			return nil, status.Errorf(codes.InvalidArgument, "edge %d required", i)
		}
		props, err := parseGraphBatchProperties(e.PropertiesJson, true)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "edge %d properties: %v", i, err)
		}
		edges[i] = graphdb.EdgeRecord{SourceID: e.SourceId, TargetID: e.TargetId, RelationshipName: e.RelationshipName, Properties: props}
	}
	dbName := req.Neo4JDatabase
	if dbName == "" {
		dbName = "neo4j"
	}
	writer, err := graphdb.NewWriter(ctx, req.Neo4JUrl, req.Neo4JUser, req.Neo4JPassword, dbName)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "neo4j connect: %v", err)
	}
	defer writer.Close(ctx)
	result := writer.BatchWrite(ctx, nodes, edges)
	return &pb.BatchWriteGraphResp{
		NodesWritten: int32(result.NodesWritten),
		EdgesWritten: int32(result.EdgesWritten),
		Errors:       result.Errors,
	}, nil
}

// ParallelWriteDataPoints performs dedup + Neo4j write + embed + vector index
// in parallel goroutines. Replaces 8 sequential Python calls with 2 parallel phases.
func (s *Service) ParallelWriteDataPoints(ctx context.Context, req *pb.ParallelWriteReq) (*pb.ParallelWriteResp, error) {
	totalStart := time.Now()
	resp := &pb.ParallelWriteResp{}

	// --- Phase 0: Dedup ---
	dedupStart := time.Now()
	nodes := make([]graph.DedupNode, len(req.Nodes))
	for i, n := range req.Nodes {
		nodes[i] = graph.DedupNode{ID: n.Id, Name: n.Name, Description: n.Description, Type: n.Type, Text: n.Text}
	}
	edges := make([]graph.DedupEdge, len(req.Edges))
	for i, e := range req.Edges {
		edges[i] = graph.DedupEdge{SourceID: e.SourceId, TargetID: e.TargetId, RelationshipName: e.RelationshipName, EdgeText: e.EdgeText}
	}

	dedupResult := graph.Deduplicate(nodes, edges)
	resp.NodesDeduped = int32(len(req.Nodes) - len(dedupResult.Nodes))
	resp.EdgesDeduped = int32(len(req.Edges) - len(dedupResult.Edges))
	resp.DedupMs = time.Since(dedupStart).Milliseconds()

	// --- Prepare Neo4j writer (if configured) ---
	var neo4jWriter *graphdb.Writer
	if req.Neo4JUrl != "" {
		if err := validateNeo4jURL(req.Neo4JUrl); err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("neo4j: %v", err))
		} else {
			dbName := req.Neo4JDatabase
			if dbName == "" {
				dbName = "neo4j"
			}
			w, err := graphdb.NewWriter(ctx, req.Neo4JUrl, req.Neo4JUser, req.Neo4JPassword, dbName)
			if err != nil {
				resp.Errors = append(resp.Errors, fmt.Sprintf("neo4j connect: %v", err))
			} else {
				neo4jWriter = w
				defer w.Close(ctx)
			}
		}
	}

	// --- Prepare embed client (if configured) ---
	var embedClient *embed.Client
	if req.EmbedEndpoint != "" || s.embedClient != nil {
		ec, err := s.resolveEmbedClient(req.EmbedEndpoint, req.EmbedModel, int(req.EmbedBatchSize), 3)
		if err == nil {
			embedClient = ec
		}
	}

	// --- Phase 1: Neo4j (atomic nodes+edges) || embed+index nodes ---
	//
	// Atomicity: nodes and edges are written in a single graphdb.BatchWrite
	// transaction. A failure on the edges phase rolls back the node MERGEs,
	// so the graph never observes orphan nodes from a partial write. The
	// previous design split this into two sequential transactions which left
	// committed orphan nodes when the edges phase errored.
	//
	// Parallelism: the Neo4j tx and the embed+index pipeline run as
	// independent goroutines — embed+index touches only the local HNSW
	// store, never Neo4j, so it's safe to overlap.
	phase1Start := time.Now()

	type neoResult struct {
		nodesWritten int
		edgesWritten int
		err          error
		ms           int64
	}
	type embedResult struct {
		embedCount   int
		indexCount   int
		collsCreated int
		err          error
	}
	neoCh := make(chan neoResult, 1)
	embedCh := make(chan embedResult, 1)

	// Goroutine 1: Neo4j atomic write
	go func() {
		neoStart := time.Now()
		r := neoResult{}
		defer func() { r.ms = time.Since(neoStart).Milliseconds(); neoCh <- r }()
		if neo4jWriter == nil {
			return
		}
		neoNodes := make([]graphdb.NodeRecord, len(dedupResult.Nodes))
		for i, n := range dedupResult.Nodes {
			props := map[string]any{"name": n.Name, "description": n.Description, "type": n.Type, "text": n.Text}
			neoNodes[i] = graphdb.NodeRecord{ID: n.ID, Label: n.Type, Properties: props}
		}
		var neoEdges []graphdb.EdgeRecord
		if len(dedupResult.Edges) > 0 {
			neoEdges = make([]graphdb.EdgeRecord, len(dedupResult.Edges))
			for i, e := range dedupResult.Edges {
				props := map[string]any{"edge_text": e.EdgeText}
				neoEdges[i] = graphdb.EdgeRecord{
					SourceID: e.SourceID, TargetID: e.TargetID,
					RelationshipName: e.RelationshipName, Properties: props,
				}
			}
		}
		res := neo4jWriter.BatchWrite(ctx, neoNodes, neoEdges)
		r.nodesWritten = res.NodesWritten
		r.edgesWritten = res.EdgesWritten
		if len(res.Errors) > 0 {
			r.err = fmt.Errorf("%s", strings.Join(res.Errors, "; "))
		}
	}()

	// Goroutine 2: Embed + index nodes
	go func() {
		r := embedResult{}
		defer func() { embedCh <- r }()
		if embedClient == nil || len(req.IndexGroups) == 0 {
			return
		}
		for _, grp := range req.IndexGroups {
			if grp.Collection == "" || len(grp.Items) == 0 {
				continue
			}
			client, err := s.collectionEncoder(embedClient, grp.Collection, req.EmbedEndpoint, req.EmbedModel)
			if err != nil {
				r.err = err
				continue
			}
			if !s.collections.Has(grp.Collection) {
				if err := s.collections.Create(grp.Collection); err != nil {
					r.err = err
					continue
				}
				r.collsCreated++
			}
			texts := make([]string, len(grp.Items))
			for i, item := range grp.Items {
				texts[i] = item.Text
			}
			vecs, err := client.EmbedTexts(ctx, texts)
			if err != nil {
				r.err = err
				continue
			}
			r.embedCount += len(vecs)
			for i, item := range grp.Items {
				if i < len(vecs) {
					meta := item.MetadataJson
					if meta == "" {
						meta = "{}"
					}
					if err := client.InsertVector(s.collections, grp.Collection, item.Id, vecs[i], meta); err != nil {
						r.err = err
					} else {
						r.indexCount++
					}
				}
			}
		}
	}()

	neo := <-neoCh
	emb := <-embedCh

	resp.Neo4JNodesWritten = int32(neo.nodesWritten)
	resp.Neo4JEdgesWritten = int32(neo.edgesWritten)
	if neo.err != nil {
		resp.Errors = append(resp.Errors, fmt.Sprintf("neo4j: %v", neo.err))
	}
	resp.VectorsEmbedded = int32(emb.embedCount)
	resp.VectorsIndexed = int32(emb.indexCount)
	resp.CollectionsCreated = int32(emb.collsCreated)
	if emb.err != nil {
		resp.Errors = append(resp.Errors, fmt.Sprintf("embed nodes: %v", emb.err))
	}
	// Neo4jNodesMs/Neo4jEdgesMs are kept on the response for compatibility,
	// but nodes+edges share a single transaction now — report total tx wall
	// time on Neo4jNodesMs and leave Neo4jEdgesMs at 0.
	resp.Neo4JNodesMs = neo.ms
	resp.Neo4JEdgesMs = 0
	if req.GenerateTriplets {
		resp.TripletsGenerated = int32(len(dedupResult.Triplets))
	}

	// Embed+index triplets if requested
	if req.GenerateTriplets && embedClient != nil && len(dedupResult.Triplets) > 0 {
		tripletTexts := make([]string, len(dedupResult.Triplets))
		for i, t := range dedupResult.Triplets {
			tripletTexts[i] = t.Text
		}
		const collection = "Triplet_text"
		client, err := s.collectionEncoder(embedClient, collection, req.EmbedEndpoint, req.EmbedModel)
		if err == nil {
			err = s.collections.Create(collection)
		}
		var vecs [][]float32
		if err == nil {
			vecs, err = client.EmbedTexts(ctx, tripletTexts)
		}
		if err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("embed triplets: %v", err))
		} else {
			resp.VectorsEmbedded += int32(len(vecs))
			for i, t := range dedupResult.Triplets[:min(len(vecs), len(dedupResult.Triplets))] {
				meta := fmt.Sprintf(`{"from_node_id":"%s","to_node_id":"%s"}`, t.FromNodeID, t.ToNodeID)
				if err := client.InsertVector(s.collections, collection, t.ID, vecs[i], meta); err != nil {
					resp.Errors = append(resp.Errors, fmt.Sprintf("insert triplet: %v", err))
				} else {
					resp.VectorsIndexed++
				}
			}
		}
	}

	resp.EmbedIndexMs = time.Since(phase1Start).Milliseconds()
	resp.TotalMs = time.Since(totalStart).Milliseconds()

	return resp, nil
}

// SearchByText embeds query text and searches in-process — no Python roundtrip.
// Replaces: Python embed_data([query]) → gRPC Search → deserialize
// With: single gRPC call → Go embed HTTP → in-process HNSW search
func (s *Service) SearchByText(ctx context.Context, req *pb.SearchByTextReq) (*pb.SearchResp, error) {
	if req.Collection == "" || req.QueryText == "" {
		return nil, status.Errorf(codes.InvalidArgument, "collection and query_text required")
	}

	topK := int(req.TopK)
	if topK <= 0 {
		topK = 10
	}

	embedClient, err := s.resolveEmbedClient(req.EmbedEndpoint, req.EmbedModel, 16, 1)
	if err != nil {
		return nil, err
	}

	var rerankClient *rerank.Client
	if req.RerankEndpoint != "" {
		timeoutMs := int(req.RerankTimeoutMs)
		if timeoutMs <= 0 {
			timeoutMs = 5000
		}
		rerankClient = rerank.NewClient(req.RerankEndpoint, req.RerankModel, 0, timeoutMs)
	}
	embedClient, err = s.collectionEncoder(embedClient, req.Collection, req.EmbedEndpoint, req.EmbedModel)
	if err != nil {
		return nil, err
	}
	sp := pipeline.NewSearchPipeline(embedClient, s.collections, rerankClient)

	var results []pipeline.ScoredResult
	if rerankClient != nil && rerankClient.Enabled() {
		// Phase 2.5 path: overfetch → ACL pre-filter → shared
		// pipeline.ApplyRerankToScored. Mirrors internal/http/api_search.go
		// chunksSearch so forbidden chunks never reach the third-party
		// reranker, even when the JWT scope hides them from the response.
		budgetMs := int(req.RerankBudgetMs)
		if budgetMs <= 0 {
			budgetMs = 1500
		}
		overfetch := topK * 3
		if overfetch < 10 {
			overfetch = 10
		}
		candidates, fetchErr := sp.SearchByText(ctx, req.Collection, req.QueryText, overfetch)
		if fetchErr != nil {
			err = fetchErr
		} else {
			filtered := pipeline.FilterScoredByAllowedDatasets(candidates, req.AllowedDatasetIds)
			_, results = pipeline.ApplyRerankToScored(ctx, pipeline.ApplyRerankConfig{
				BudgetMs:          budgetMs,
				ScoreGapThreshold: req.RerankScoreGapThreshold,
			}, rerankClient, req.QueryText, filtered, topK)
		}
	} else {
		results, err = sp.SearchByText(ctx, req.Collection, req.QueryText, topK)
		if err == nil {
			results = pipeline.FilterScoredByAllowedDatasets(results, req.AllowedDatasetIds)
			if len(results) > topK {
				results = results[:topK]
			}
		}
		if req.RerankEndpoint == "" {
			metrics.RerankInvocations.WithLabelValues("disabled").Inc()
		}
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "search: %v", err)
	}

	pbResults := make([]*pb.SearchResult, len(results))
	for i, r := range results {
		pbResults[i] = &pb.SearchResult{
			Id:           r.ID,
			Score:        r.Score,
			MetadataJson: string(r.Metadata),
		}
	}

	return &pb.SearchResp{Results: pbResults}, nil
}

// BatchSearchByText embeds multiple queries and searches — all in one gRPC call.
func (s *Service) BatchSearchByText(ctx context.Context, req *pb.BatchSearchByTextReq) (*pb.BatchSearchByTextResp, error) {
	if req.Collection == "" || len(req.Queries) == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "collection and queries required")
	}

	topK := int(req.TopK)
	if topK <= 0 {
		topK = 10
	}

	embedClient, err := s.resolveEmbedClient(req.EmbedEndpoint, req.EmbedModel, 16, 3)
	if err != nil {
		return nil, err
	}
	embedClient, err = s.collectionEncoder(embedClient, req.Collection, req.EmbedEndpoint, req.EmbedModel)
	if err != nil {
		return nil, err
	}
	sp := pipeline.NewSearchPipeline(embedClient, s.collections, nil)

	batchResults, err := sp.BatchSearchByText(ctx, req.Collection, req.Queries, topK)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "batch search: %v", err)
	}

	groups := make([]*pb.SearchResultGroup, len(req.Queries))
	for i, query := range req.Queries {
		results := make([]*pb.SearchResult, 0)
		if i < len(batchResults) {
			for _, r := range batchResults[i] {
				results = append(results, &pb.SearchResult{
					Id:           r.ID,
					Score:        r.Score,
					MetadataJson: string(r.Metadata),
				})
			}
		}
		groups[i] = &pb.SearchResultGroup{
			Query:   query,
			Results: results,
		}
	}

	return &pb.BatchSearchByTextResp{Results: groups}, nil
}

// validateNeo4jURL enforces an allowlist for client-supplied Neo4j URLs to
// prevent SSRF. Allowlist source: NEO4J_URL_ALLOWLIST (comma-separated) or,
// when unset, the single server-configured NEO4J_URL. Empty allowlist means
// no client-supplied URL is accepted.
func validateNeo4jURL(url string) error {
	if url == "" {
		return fmt.Errorf("neo4j_url required")
	}
	allow := os.Getenv("NEO4J_URL_ALLOWLIST")
	if allow == "" {
		allow = os.Getenv("NEO4J_URL")
	}
	if allow == "" {
		return fmt.Errorf("client-supplied neo4j_url not permitted; set NEO4J_URL_ALLOWLIST")
	}
	for _, candidate := range strings.Split(allow, ",") {
		if strings.TrimSpace(candidate) == url {
			return nil
		}
	}
	return fmt.Errorf("neo4j_url %q not in allowlist", url)
}

// graphCacheKey hashes credentials into the cache key so a writer minted
// with one user/pass pair cannot be reused for a different identity.
func graphCacheKey(url, user, pass, db string) string {
	h := sha256.Sum256([]byte(url + "\x00" + user + "\x00" + pass + "\x00" + db))
	return hex.EncodeToString(h[:])
}

func (s *Service) getGraphCache(ctx context.Context, url, user, pass, db string) (*graphdb.CachedWriter, error) {
	if err := validateNeo4jURL(url); err != nil {
		return nil, err
	}
	key := graphCacheKey(url, user, pass, db)
	s.graphCacheMu.Lock()
	defer s.graphCacheMu.Unlock()

	if cw, ok := s.graphCaches[key]; ok {
		return cw, nil
	}

	writer, err := graphdb.NewWriter(ctx, url, user, pass, db)
	if err != nil {
		return nil, err
	}
	cw := graphdb.NewCachedWriter(writer, 1000, 5*time.Minute)
	s.graphCaches[key] = cw
	return cw, nil
}

// GraphRead executes Neo4j read queries for search-time graph projection.
// Replaces 4 separate Python→Neo4j queries with one Go gRPC call.
func (s *Service) GraphRead(ctx context.Context, req *pb.GraphReadReq) (*pb.GraphReadResp, error) {
	if req.Neo4JUrl == "" {
		return nil, status.Errorf(codes.InvalidArgument, "neo4j_url required")
	}
	dbName := req.Neo4JDatabase
	if dbName == "" {
		dbName = "neo4j"
	}

	start := time.Now()

	cw, err := s.getGraphCache(ctx, req.Neo4JUrl, req.Neo4JUser, req.Neo4JPassword, dbName)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "neo4j: %v", err)
	}

	var result graphdb.GraphReadResult

	switch req.Mode {
	case pb.GraphReadReq_FULL_GRAPH:
		result, err = cw.ReadFullGraph(ctx)
	case pb.GraphReadReq_ID_FILTERED:
		result, err = cw.ReadIDFiltered(ctx, req.NodeIds)
	case pb.GraphReadReq_NEIGHBOURS:
		if len(req.NodeIds) == 0 {
			return nil, status.Errorf(codes.InvalidArgument, "node_ids required for NEIGHBOURS mode")
		}
		result, err = cw.ReadNeighbours(ctx, req.NodeIds[0])
	case pb.GraphReadReq_SUBGRAPH:
		result, err = cw.ReadSubgraph(ctx, req.NodeLabel, req.NodeNames)
	default:
		result, err = cw.ReadFullGraph(ctx)
	}

	if err != nil {
		return nil, status.Errorf(codes.Internal, "graph read: %v", err)
	}

	// Convert to proto
	pbNodes := make([]*pb.GraphReadNode, len(result.Nodes))
	for i, n := range result.Nodes {
		propsJSON, _ := json.Marshal(n.Properties)
		pbNodes[i] = &pb.GraphReadNode{
			Id: n.ID, Label: n.Label, PropertiesJson: string(propsJSON),
		}
	}

	pbEdges := make([]*pb.GraphReadEdge, len(result.Edges))
	for i, e := range result.Edges {
		propsJSON, _ := json.Marshal(e.Properties)
		pbEdges[i] = &pb.GraphReadEdge{
			SourceId: e.SourceID, TargetId: e.TargetID,
			RelationshipType: e.RelationshipType, PropertiesJson: string(propsJSON),
		}
	}

	return &pb.GraphReadResp{
		Nodes:   pbNodes,
		Edges:   pbEdges,
		QueryMs: time.Since(start).Milliseconds(),
	}, nil
}

// GraphCompletionSearch performs the full search pipeline in one Go call:
// 1. Embed query → 2. Vector search (multi-collection) → 3. Neo4j graph read
// → 4. Triplet scoring → 5. Format context for LLM
//
// Replaces Python's TripletSearchContextProvider which does 5+ separate async calls.
func (s *Service) GraphCompletionSearch(ctx context.Context, req *pb.GraphCompletionSearchReq) (*pb.GraphCompletionSearchResp, error) {
	totalStart := time.Now()
	resp := &pb.GraphCompletionSearchResp{}

	if req.QueryText == "" {
		return nil, status.Errorf(codes.InvalidArgument, "query_text required")
	}

	vectorTopK := int(req.VectorTopK)
	if vectorTopK <= 0 {
		vectorTopK = 100
	}
	tripletTopK := int(req.TripletTopK)
	if tripletTopK <= 0 {
		tripletTopK = 5
	}
	penalty := req.DistancePenalty
	if penalty <= 0 {
		penalty = graph.DefaultDistancePenalty
	}

	embedClient, err := s.resolveEmbedClient(req.EmbedEndpoint, req.EmbedModel, 16, 1)
	if err != nil {
		return nil, err
	}

	// Embed once per distinct collection space. An absent collection has no hits.
	embedStart := time.Now()
	allCollections := append([]string(nil), req.NodeCollections...)
	if req.EdgeCollection != "" {
		allCollections = append(allCollections, req.EdgeCollection)
	}
	queryVectors := make(map[string][]float32)
	versions := make(map[string]string)
	for _, coll := range allCollections {
		if !s.collections.Has(coll) {
			continue
		}
		client, err := s.collectionEncoder(embedClient, coll, req.EmbedEndpoint, req.EmbedModel)
		if err != nil {
			return nil, err
		}
		version := client.ContractVersion()
		versions[coll] = version
		if _, ok := queryVectors[version]; !ok {
			vec, err := client.AsQuery().EmbedSingle(ctx, req.QueryText)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "embed: %v", err)
			}
			queryVectors[version] = vec
		}
	}
	resp.EmbedMs = time.Since(embedStart).Milliseconds()

	// --- Step 2: Vector search across collections (parallel) ---
	vsStart := time.Now()

	type vsResult struct {
		collection string
		results    []struct {
			id    string
			score float32
		}
		isEdge bool
		err    error
	}

	vsCh := make(chan vsResult, len(allCollections))
	for _, coll := range allCollections {
		coll := coll
		isEdge := coll == req.EdgeCollection
		go func() {
			r := vsResult{collection: coll, isEdge: isEdge}
			if version, present := versions[coll]; present {
				searchResults, err := s.collections.SearchWithVersion(coll, queryVectors[version], vectorTopK, version)
				if err != nil {
					r.err = err
				} else {
					for _, sr := range searchResults {
						r.results = append(r.results, struct {
							id    string
							score float32
						}{sr.ID, sr.Score})
					}
				}
			}
			vsCh <- r
		}()
	}

	// Collect vector search results
	var nodeDistEntries []graph.DistanceEntry
	var edgeDistEntries []graph.DistanceEntry
	relevantIDs := make(map[string]bool)
	totalVectorResults := 0

	for i := 0; i < len(allCollections); i++ {
		r := <-vsCh
		if r.err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "vector search %s: %v", r.collection, r.err)
		}
		totalVectorResults += len(r.results)
		for _, sr := range r.results {
			if r.isEdge {
				edgeDistEntries = append(edgeDistEntries, graph.DistanceEntry{ID: sr.id, Distance: sr.score})
			} else {
				nodeDistEntries = append(nodeDistEntries, graph.DistanceEntry{ID: sr.id, Distance: sr.score})
				relevantIDs[sr.id] = true
			}
		}
	}

	resp.VectorSearchMs = time.Since(vsStart).Milliseconds()
	resp.VectorResults = int32(totalVectorResults)

	// --- Step 3: Neo4j graph read (ID-filtered for relevant nodes) ---
	graphStart := time.Now()
	var graphNodes []graph.Node
	var graphEdges []graph.Edge // reuse from pkg/graph for scoring

	if req.Neo4JUrl != "" && len(relevantIDs) > 0 && validateNeo4jURL(req.Neo4JUrl) == nil {
		dbName := req.Neo4JDatabase
		if dbName == "" {
			dbName = "neo4j"
		}
		writer, err := graphdb.NewWriter(ctx, req.Neo4JUrl, req.Neo4JUser, req.Neo4JPassword, dbName)
		if err == nil {
			defer writer.Close(ctx)
			ids := make([]string, 0, len(relevantIDs))
			for id := range relevantIDs {
				ids = append(ids, id)
			}
			readResult, err := writer.ReadIDFiltered(ctx, ids)
			if err == nil {
				for _, n := range readResult.Nodes {
					name, _ := n.Properties["name"].(string)
					desc, _ := n.Properties["description"].(string)
					typ, _ := n.Properties["type"].(string)
					text, _ := n.Properties["text"].(string)
					graphNodes = append(graphNodes, graph.Node{
						ID: n.ID, Name: name, Description: desc, Type: typ, Text: text,
						Distance: penalty,
					})
				}
				for _, e := range readResult.Edges {
					relName, _ := e.Properties["relationship_name"].(string)
					if relName == "" {
						relName = e.RelationshipType
					}
					edgeText, _ := e.Properties["edge_text"].(string)
					graphEdges = append(graphEdges, graph.Edge{
						Node1ID: e.SourceID, Node2ID: e.TargetID,
						RelationshipType: relName, EdgeText: edgeText,
						EdgeTypeID: e.RelationshipType, Distance: penalty,
					})
				}
			}
		}
	}

	resp.GraphReadMs = time.Since(graphStart).Milliseconds()
	resp.GraphNodes = int32(len(graphNodes))
	resp.GraphEdges = int32(len(graphEdges))

	// --- Step 4: Build in-memory graph + score triplets ---
	scoringStart := time.Now()

	g := graph.NewGraph(penalty)
	for _, n := range graphNodes {
		g.AddNode(n.ID, n.Name, n.Description, n.Type, n.Text)
	}
	for _, e := range graphEdges {
		g.AddEdge(e.Node1ID, e.Node2ID, e.RelationshipType, e.EdgeText, e.EdgeTypeID)
	}

	g.MapNodeDistances(nodeDistEntries)
	g.MapEdgeDistances(edgeDistEntries)

	scoredResults := g.SearchTopK(tripletTopK)
	resp.ScoringMs = time.Since(scoringStart).Milliseconds()

	// --- Step 5: Format results ---
	triplets := make([]*pb.ScoredTriplet, len(scoredResults))
	for i, r := range scoredResults {
		triplets[i] = &pb.ScoredTriplet{
			Node1Id:          r.Node1.ID,
			Node1Name:        r.Node1.Name,
			Node1Description: r.Node1.Description,
			Node2Id:          r.Node2.ID,
			Node2Name:        r.Node2.Name,
			Node2Description: r.Node2.Description,
			RelationshipType: r.Edge.RelationshipType,
			EdgeText:         r.Edge.EdgeText,
			Score:            r.Score,
		}
	}

	resp.Triplets = triplets
	resp.FormattedContext = graph.FormatTriplets(scoredResults)
	resp.TotalMs = time.Since(totalStart).Milliseconds()

	return resp, nil
}

// LLMCacheGet checks the cache for a previously stored LLM response.
func (s *Service) LLMCacheGet(_ context.Context, req *pb.LLMCacheGetReq) (*pb.LLMCacheGetResp, error) {
	key := llmcache.Key(req.Model, req.Prompt, req.SystemPrompt, req.Temperature)
	resp, hit := s.llmCache.Get(key)
	return &pb.LLMCacheGetResp{
		Hit:      hit,
		Response: resp,
		CacheKey: key,
	}, nil
}

// LLMCachePut stores an LLM response in the cache.
func (s *Service) LLMCachePut(_ context.Context, req *pb.LLMCachePutReq) (*pb.StatusResp, error) {
	key := llmcache.Key(req.Model, req.Prompt, req.SystemPrompt, req.Temperature)
	s.llmCache.Put(key, req.Response, req.Model)
	return &pb.StatusResp{Ok: true}, nil
}

// LLMCacheStats returns cache hit/miss statistics.
func (s *Service) LLMCacheStats(_ context.Context, _ *pb.Empty) (*pb.LLMCacheStatsResp, error) {
	stats := s.llmCache.Stats()
	return &pb.LLMCacheStatsResp{
		Size:    int32(stats.Size),
		MaxSize: int32(stats.MaxSize),
		Hits:    stats.Hits,
		Misses:  stats.Misses,
		HitRate: float32(stats.HitRate),
	}, nil
}

func (s *Service) getBM25Index(collection string) *bm25.Index {
	return s.bm25Indexes.GetOrCreate(collection, func(coll string, idx *bm25.Index) {
		if s.bm25Store != nil {
			s.bm25Store.Attach(coll, idx)
		}
	})
}

// BM25Index adds documents to a BM25 inverted index.
func (s *Service) BM25Index(_ context.Context, req *pb.BM25IndexReq) (*pb.StatusResp, error) {
	if req.Collection == "" {
		return nil, status.Errorf(codes.InvalidArgument, "collection required")
	}
	idx := s.getBM25Index(req.Collection)
	if err := idx.Ready(); err != nil {
		return nil, status.Error(codes.Internal, "BM25 index unavailable")
	}
	for _, item := range req.Items {
		idx.Add(item.Id, item.Text, item.MetadataJson)
	}
	return &pb.StatusResp{Ok: true}, nil
}

// BM25Search performs keyword/lexical search using BM25 scoring.
func (s *Service) BM25Search(_ context.Context, req *pb.BM25SearchReq) (*pb.BM25SearchResp, error) {
	if req.Collection == "" || req.Query == "" {
		return nil, status.Errorf(codes.InvalidArgument, "collection and query required")
	}
	topK := int(req.TopK)
	if topK <= 0 {
		topK = 10
	}

	idx := s.bm25Indexes.Get(req.Collection)
	if idx == nil {
		return &pb.BM25SearchResp{}, nil // empty collection
	}

	if err := idx.Ready(); err != nil {
		return nil, status.Error(codes.Internal, "BM25 index unavailable")
	}
	results := idx.SearchCurrent(req.Collection, req.Query, topK, false, s.collections)
	pbResults := make([]*pb.BM25Result, len(results))
	for i, r := range results {
		pbResults[i] = &pb.BM25Result{Id: r.ID, Score: r.Score, MetadataJson: r.Metadata}
	}
	return &pb.BM25SearchResp{Results: pbResults}, nil
}

// HybridSearch combines vector similarity + BM25 lexical search via Reciprocal Rank Fusion.
func (s *Service) HybridSearch(ctx context.Context, req *pb.HybridSearchReq) (*pb.HybridSearchResp, error) {
	if req.Collection == "" || req.QueryText == "" {
		return nil, status.Errorf(codes.InvalidArgument, "collection and query_text required")
	}

	topK := int(req.TopK)
	if topK <= 0 {
		topK = 10
	}

	embedClient, err := s.resolveEmbedClient(req.EmbedEndpoint, req.EmbedModel, 16, 1)
	if err != nil {
		return nil, err
	}

	embedClient, err = s.collectionEncoder(embedClient, req.Collection, req.EmbedEndpoint, req.EmbedModel)
	if err != nil {
		return nil, err
	}
	// Run vector search + BM25 search in parallel
	type vsOut struct {
		results []bm25.VectorResult
		err     error
	}
	type bm25Out struct {
		results []bm25.Result
		err     error
	}

	vsCh := make(chan vsOut, 1)
	bmCh := make(chan bm25Out, 1)

	// Vector search goroutine
	go func() {
		sp := pipeline.NewSearchPipeline(embedClient, s.collections, nil)
		searchResults, err := sp.SearchByText(ctx, req.Collection, req.QueryText, topK*2)
		if err != nil {
			vsCh <- vsOut{err: err}
			return
		}
		vr := make([]bm25.VectorResult, len(searchResults))
		for i, sr := range searchResults {
			vr[i] = bm25.VectorResult{ID: sr.ID, Score: sr.Score, Metadata: string(sr.Metadata)}
		}
		vsCh <- vsOut{results: vr}
	}()

	// BM25 search goroutine
	go func() {
		idx := s.bm25Indexes.Get(req.Collection)
		if idx == nil {
			bmCh <- bm25Out{}
			return
		}
		if err := idx.Ready(); err != nil {
			bmCh <- bm25Out{err: err}
			return
		}
		bmCh <- bm25Out{results: idx.SearchCurrent(req.Collection, req.QueryText, topK*2, false, s.collections)}
	}()

	vsResult := <-vsCh
	bmResult := <-bmCh

	if vsResult.err != nil {
		return nil, status.Errorf(codes.Internal, "vector search: %v", vsResult.err)
	}

	if bmResult.err != nil {
		return nil, status.Error(codes.Internal, "BM25 index unavailable")
	}

	vw := float64(req.VectorWeight)
	bw := float64(req.Bm25Weight)

	fuseTop := topK
	if req.RerankEndpoint != "" {
		fuseTop = topK * 2
	}
	hybridResults := bm25.HybridSearch(vsResult.results, bmResult.results, fuseTop, vw, bw)

	// Phase 2.5: optional rerank pass over fused candidates. Mirrors
	// hybridApplyRerank in internal/http/api_search.go.
	if req.RerankEndpoint != "" && len(hybridResults) > 0 {
		timeoutMs := int(req.RerankTimeoutMs)
		if timeoutMs <= 0 {
			timeoutMs = 5000
		}
		budgetMs := int(req.RerankBudgetMs)
		if budgetMs <= 0 {
			budgetMs = 1500
		}
		rc := rerank.NewClient(req.RerankEndpoint, req.RerankModel, 0, timeoutMs)
		docs := make([]string, 0, len(hybridResults))
		idxMap := make([]int, 0, len(hybridResults))
		for i, r := range hybridResults {
			if t := pipeline.ExtractText(json.RawMessage(r.Metadata)); t != "" {
				docs = append(docs, t)
				idxMap = append(idxMap, i)
			}
		}
		if len(docs) == 0 {
			metrics.RerankInvocations.WithLabelValues("no_text").Inc()
		} else {
			rctx, cancel := context.WithTimeout(ctx, time.Duration(budgetMs)*time.Millisecond)
			ranked, rerr := rc.Rerank(rctx, req.QueryText, docs)
			cancel()
			switch {
			case rerr == nil:
				metrics.RerankInvocations.WithLabelValues("ok").Inc()
				newOrder := make([]bm25.HybridResult, 0, len(hybridResults))
				placed := make(map[int]bool, len(hybridResults))
				for _, r := range ranked {
					if r.Index < 0 || r.Index >= len(idxMap) {
						continue
					}
					orig := idxMap[r.Index]
					if placed[orig] {
						continue
					}
					placed[orig] = true
					newOrder = append(newOrder, hybridResults[orig])
				}
				for i, h := range hybridResults {
					if !placed[i] {
						newOrder = append(newOrder, h)
					}
				}
				hybridResults = newOrder
			case errors.Is(rctx.Err(), context.DeadlineExceeded):
				metrics.RerankInvocations.WithLabelValues("budget").Inc()
			default:
				metrics.RerankInvocations.WithLabelValues("error").Inc()
			}
		}
		if len(hybridResults) > topK {
			hybridResults = hybridResults[:topK]
		}
	} else if req.RerankEndpoint == "" {
		metrics.RerankInvocations.WithLabelValues("disabled").Inc()
	}

	pbResults := make([]*pb.HybridResult, len(hybridResults))
	for i, r := range hybridResults {
		pbResults[i] = &pb.HybridResult{
			Id:           r.ID,
			VectorScore:  r.VectorScore,
			Bm25Score:    r.BM25Score,
			FusedScore:   r.FusedScore,
			VectorRank:   int32(r.VectorRank),
			Bm25Rank:     int32(r.BM25Rank),
			MetadataJson: r.Metadata,
		}
	}

	return &pb.HybridSearchResp{Results: pbResults}, nil
}

// PipelineCognify runs the full cognify pipeline with streaming progress updates.
// Stages: chunk → LLM extract → dedup → write (parallel Neo4j + vector).
func (s *Service) PipelineCognify(req *pb.PipelineCognifyReq, stream pb.LevaraService_PipelineCognifyServer) error {
	if len(req.Texts) == 0 {
		return status.Errorf(codes.InvalidArgument, "texts required")
	}

	cfg := orchestrator.Config{
		ChunkStrategy:    req.ChunkStrategy,
		MinChunkChars:    int(req.MinChunkChars),
		MaxChunkChars:    int(req.MaxChunkChars),
		LLMEndpoint:      req.LlmEndpoint,
		LLMModel:         req.LlmModel,
		SystemPrompt:     req.ExtractionSystemPrompt,
		Temperature:      req.LlmTemperature,
		LLMConcurrency:   int(req.LlmConcurrency),
		EmbedEndpoint:    req.EmbedEndpoint,
		EmbedModel:       req.EmbedModel,
		EmbedClient:      s.embedClient,
		Neo4jURL:         req.Neo4JUrl,
		Neo4jUser:        req.Neo4JUser,
		Neo4jPassword:    req.Neo4JPassword,
		Neo4jDatabase:    req.Neo4JDatabase,
		Collection:       req.Collection,
		Collections:      s.collections,
		GenerateTriplets: req.GenerateTriplets,
	}

	if s.embedClient.RoutingEnabled() {
		collection := req.Collection
		if collection == "" {
			collection = "PipelineEntity_name"
		}
		client, err := s.collectionEncoder(s.embedClient, collection, req.EmbedEndpoint, req.EmbedModel)
		if err != nil {
			return err
		}
		cfg.EmbedEndpoint, cfg.EmbedModel = client.Endpoint(), client.Model()
	}
	progressCh := make(chan orchestrator.Progress, 100)

	// Run pipeline in goroutine, stream progress
	errCh := make(chan error, 1)
	go func() {
		errCh <- orchestrator.Run(stream.Context(), req.Texts, cfg, progressCh)
	}()

	// Stream progress to client
	for p := range progressCh {
		if err := stream.Send(&pb.PipelineCognifyProgress{
			Stage:             p.Stage,
			ItemsTotal:        int32(p.ItemsTotal),
			ItemsProcessed:    int32(p.ItemsProcessed),
			ChunksCreated:     int32(p.ChunksCreated),
			EntitiesExtracted: int32(p.EntitiesExtracted),
			EdgesExtracted:    int32(p.EdgesExtracted),
			NodesWritten:      int32(p.NodesWritten),
			EdgesWritten:      int32(p.EdgesWritten),
			Message:           p.Message,
			ElapsedMs:         p.ElapsedMs,
		}); err != nil {
			return err
		}
	}

	return <-errCh
}

// SemanticDedup removes near-duplicate vectors by cosine similarity.
func (s *Service) SemanticDedup(_ context.Context, req *pb.SemanticDedupReq) (*pb.SemanticDedupResp, error) {
	threshold := req.Threshold
	if threshold <= 0 {
		threshold = 0.95
	}

	vectors := make([][]float32, len(req.Vectors))
	ids := make([]string, len(req.Vectors))
	for i, v := range req.Vectors {
		vectors[i] = v.Vector
		ids[i] = v.Id
	}

	// Use LSH for large inputs (100+), brute-force for small
	var result graph.SemanticDedupResult
	if len(vectors) >= 100 {
		result = graph.SemanticDedupLSH(vectors, threshold, 12, 10)
	} else {
		result = graph.SemanticDedup(vectors, threshold)
	}

	keptIDs := make([]string, len(result.Kept))
	for i, idx := range result.Kept {
		keptIDs[i] = ids[idx]
	}
	removedIDs := make([]string, len(result.Removed))
	for i, idx := range result.Removed {
		removedIDs[i] = ids[idx]
	}

	return &pb.SemanticDedupResp{
		KeptIds:         keptIDs,
		RemovedIds:      removedIDs,
		DuplicatesFound: int32(len(result.Removed)),
	}, nil
}

// MultiQuerySearch decomposes a complex query, runs parallel searches, merges results.
func (s *Service) MultiQuerySearch(ctx context.Context, req *pb.MultiQuerySearchReq) (*pb.MultiQuerySearchResp, error) {
	if req.QueryText == "" || req.Collection == "" {
		return nil, status.Errorf(codes.InvalidArgument, "query_text and collection required")
	}

	topK := int(req.TopK)
	if topK <= 0 {
		topK = 10
	}

	// Decompose query
	subQueries := graph.DecomposeQuery(req.QueryText)

	// Parallel search for each sub-query
	embedClient, err := s.resolveEmbedClient(req.EmbedEndpoint, req.EmbedModel, 16, len(subQueries))
	if err != nil {
		return nil, err
	}
	embedClient, err = s.collectionEncoder(embedClient, req.Collection, req.EmbedEndpoint, req.EmbedModel)
	if err != nil {
		return nil, err
	}
	sp := pipeline.NewSearchPipeline(embedClient, s.collections, nil)

	type searchOut struct {
		idx     int
		results []graph.SearchResultEntry
	}
	ch := make(chan searchOut, len(subQueries))

	for i, sq := range subQueries {
		i, sq := i, sq
		go func() {
			res, err := sp.SearchByText(ctx, req.Collection, sq, topK*2) // wider search for merge
			if err != nil {
				ch <- searchOut{idx: i}
				return
			}
			entries := make([]graph.SearchResultEntry, len(res))
			for j, r := range res {
				entries[j] = graph.SearchResultEntry{ID: r.ID, Score: r.Score, Metadata: string(r.Metadata)}
			}
			ch <- searchOut{idx: i, results: entries}
		}()
	}

	subResults := make([][]graph.SearchResultEntry, len(subQueries))
	for range subQueries {
		out := <-ch
		subResults[out.idx] = out.results
	}

	// Merge results
	merged := graph.MergeResults(subResults, topK)

	pbResults := make([]*pb.MultiQueryResult, len(merged))
	for i, r := range merged {
		pbResults[i] = &pb.MultiQueryResult{
			Id: r.ID, BestScore: r.BestScore, Appearances: int32(r.Appearances),
			FusedScore: r.FusedScore, MetadataJson: r.Metadata,
		}
	}

	return &pb.MultiQuerySearchResp{
		SubQueries:  subQueries,
		Results:     pbResults,
		TotalUnique: int32(len(merged)),
	}, nil
}

// IngestData performs fast data ingestion: hash + save + classify in one Go call.
// Replaces Python's 3x MD5 + 2x disk write with single-pass SHA256 + 1 write.
func (s *Service) IngestData(ctx context.Context, req *pb.IngestDataReq) (*pb.IngestDataResp, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "ingest request required")
	}
	if req.PostgresDsn != "" {
		return nil, status.Error(codes.InvalidArgument, "database overrides are disabled; configure server metadata storage")
	}
	if len(req.Items) == 0 || len(req.Items) > 100 {
		return nil, status.Error(codes.InvalidArgument, "1 to 100 items required")
	}
	actor, verified := ctx.Value(ctxMetadataActorKey{}).(access.MetadataActor)
	if !verified {
		if s.ingestRequireAuth {
			return nil, status.Error(codes.Unauthenticated, "verified identity required")
		}
		actor = access.MetadataActor{Actor: access.Actor{UserID: UserIDFromContext(ctx)}, TrustedLocal: true}
	}
	if s.ingestRequireAuth && s.ingestDB == nil {
		return nil, status.Error(codes.Unavailable, "metadata storage unavailable")
	}
	datasetName, datasetID := req.DatasetName, req.DatasetId
	if strings.TrimSpace(datasetName) == "" {
		datasetName = ""
	}
	ownerID := actor.UserID
	items := make([]ingest.Item, len(req.Items))
	for i, it := range req.Items {
		if it == nil {
			return nil, status.Error(codes.InvalidArgument, "empty item")
		}
		if (it.Text == "") == (len(it.FileData) == 0) {
			return nil, status.Error(codes.InvalidArgument, "each item requires exactly one of text or file_data")
		}
		if strings.TrimSpace(it.DatasetName) != "" {
			if datasetName == "" {
				datasetName = it.DatasetName
			} else if it.DatasetName != datasetName {
				return nil, status.Error(codes.InvalidArgument, "all items must target the request dataset")
			}
		}
		items[i] = ingest.Item{ID: it.Id, OwnerID: ownerID, Text: it.Text, FileData: it.FileData, Filename: it.Filename, DatasetName: datasetName}
	}
	if datasetID == "" && datasetName == "" {
		datasetName = "default"
	}
	if s.ingestDB != nil && datasetID == "" {
		query := "SELECT id FROM datasets WHERE name=$1"
		if s.ingestQ != nil {
			query = s.ingestQ(query)
		}
		err := s.ingestDB.QueryRowContext(ctx, query, datasetName).Scan(&datasetID)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, ingestRPCError(err)
			}
			datasetID = uuid.NewString()
		}
	}

	storagePath := req.StoragePath
	if s.ingestPath != "" {
		storagePath = s.ingestPath
	}
	if storagePath == "" {
		storagePath = "data/ingested"
	}

	for i := range items {
		items[i].DatasetName = datasetName
	}

	var results []ingest.Result
	var rowsWritten int
	var err error
	if s.ingestDB != nil {
		w, configErr := ingest.NewMetadataWriterForStorage(s.ingestDB, s.fileStorage)
		if configErr != nil {
			return nil, status.Error(codes.Unavailable, "storage destination unavailable")
		}
		results, rowsWritten, err = w.IngestAuthorized(ctx, items, nil, storagePath, s.fileStorage, actor, datasetID, datasetName)
	} else {
		results, err = ingest.IngestStored(ctx, items, storagePath, s.fileStorage)
	}
	if err != nil {
		return nil, ingestRPCError(err)
	}

	pbResults := make([]*pb.IngestResult, len(results))
	for i, r := range results {
		filePath := r.FilePath
		if !actor.TrustedLocal {
			filePath = ""
		}
		pbResults[i] = &pb.IngestResult{
			Id:            r.ID,
			ContentHash:   r.ContentHash,
			FilePath:      filePath,
			MimeType:      r.MimeType,
			Extension:     r.Extension,
			FileSize:      r.FileSize,
			Name:          r.Name,
			AlreadyExists: r.AlreadyExists,
		}
	}

	resp := &pb.IngestDataResp{
		Results: pbResults,
		TotalMs: time.Since(start).Milliseconds(),
	}

	if s.ingestDB != nil {
		resp.DbRowsWritten, resp.DatasetId = int32(rowsWritten), datasetID
	}

	resp.TotalMs = time.Since(start).Milliseconds()
	return resp, nil
}

func ingestRPCError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, "ingestion canceled")
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "ingestion deadline exceeded")
	case errors.Is(err, access.ErrDocumentInvalid):
		return status.Error(codes.InvalidArgument, "invalid ingestion request")
	case errors.Is(err, access.ErrDocumentForbidden):
		return status.Error(codes.PermissionDenied, "ingestion denied")
	case errors.Is(err, access.ErrDocumentNotFound):
		return status.Error(codes.NotFound, "ingestion target not found")
	case errors.Is(err, access.ErrDocumentVersionConflict), errors.Is(err, access.ErrDocumentSharedMetadata):
		return status.Error(codes.FailedPrecondition, "ingestion target changed")
	default:
		return status.Error(codes.Unavailable, "ingestion unavailable")
	}
}

// ExtractText extracts text from PDF/DOCX/TXT files in pure Go.
// Replaces Python's pypdf + unstructured loaders.
func (s *Service) ExtractText(_ context.Context, req *pb.ExtractTextReq) (*pb.ExtractTextResp, error) {
	if len(req.FileData) == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "file_data required")
	}

	result, err := extract.Extract(req.FileData, req.Filename, req.MimeType)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "extract: %v", err)
	}

	resp := &pb.ExtractTextResp{
		Text:      result.Text,
		Format:    result.Format,
		Pages:     int32(result.Pages),
		ExtractMs: result.ExtractMs,
		Warnings:  result.Warnings,
	}
	if req.IncludeMarkdown {
		resp.Markdown = result.Markdown
	}
	return resp, nil
}

// TemporalSearch extracts timestamps from text and filters by date range.
// Covers Levara's TEMPORAL search type.
func (s *Service) TemporalSearch(_ context.Context, req *pb.TemporalSearchReq) (*pb.TemporalSearchResp, error) {
	if req.Text == "" {
		return nil, status.Errorf(codes.InvalidArgument, "text required")
	}

	events := temporal.ExtractTimestamps(req.Text, time.Now())
	totalExtracted := len(events)

	// Apply date range filter
	if req.DateFrom != "" || req.DateTo != "" {
		from := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
		to := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
		if req.DateFrom != "" {
			if t, err := time.Parse("2006-01-02", req.DateFrom); err == nil {
				from = t
			}
		}
		if req.DateTo != "" {
			if t, err := time.Parse("2006-01-02", req.DateTo); err == nil {
				to = t
			}
		}
		events = temporal.FilterByRange(events, from, to)
	}

	pbEvents := make([]*pb.TemporalEvent, len(events))
	for i, e := range events {
		pbEvents[i] = &pb.TemporalEvent{
			Text:         e.Text,
			Date:         e.Date.Format("2006-01-02"),
			DateOriginal: e.DateStr,
			Confidence:   e.Confidence,
			NodeId:       e.NodeID,
		}
	}

	return &pb.TemporalSearchResp{
		Events:         pbEvents,
		TotalExtracted: int32(totalExtracted),
		InRange:        int32(len(events)),
	}, nil
}
