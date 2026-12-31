package bm25

import "sort"

// RRFK is the rank offset used in reciprocal rank fusion.
const RRFK = 60

// HybridResult is a fused result from vector + BM25 search.
type HybridResult struct {
	ID          string
	VectorScore float32 // lower = more similar (distance)
	BM25Score   float64 // higher = more relevant
	FusedScore  float64 // RRF combined score (higher = better)
	VectorRank  int
	BM25Rank    int
	Metadata    string
}

// HybridSearch fuses vector search results with BM25 results using
// Reciprocal Rank Fusion (RRF): score(d) = Σ 1/(k + rank(d))
// where k=60 (standard RRF constant).
//
// vectorResults: from Levara Search RPC (sorted by distance ASC)
// bm25Results: from BM25 index (sorted by score DESC)
// topK: number of final results
// vectorWeight: relative weight for vector results (default 1.0)
// bm25Weight: relative weight for BM25 results (default 1.0)
func HybridSearch(
	vectorResults []VectorResult,
	bm25Results []Result,
	topK int,
	vectorWeight, bm25Weight float64,
) []HybridResult {
	return HybridSearchWithLexicalEvidence(vectorResults, bm25Results, nil, topK, vectorWeight, bm25Weight)
}

// HybridSearchWithLexicalEvidence preserves the initial candidate union and
// uses the full supplemental lexical ranking only to score vector-only hits.
func HybridSearchWithLexicalEvidence(
	vectorResults []VectorResult,
	bm25Results, supplemental []Result,
	topK int,
	vectorWeight, bm25Weight float64,
) []HybridResult {
	if topK <= 0 {
		topK = 10
	}
	if vectorWeight <= 0 {
		vectorWeight = 1.0
	}
	if bm25Weight <= 0 {
		bm25Weight = 1.0
	}

	// Build fused score map
	type fusedEntry struct {
		vectorScore float32
		bm25Score   float64
		vectorRank  int
		bm25Rank    int
		fusedScore  float64
		metadata    string
	}

	fused := make(map[string]*fusedEntry)

	// Add vector results (rank by position, lower distance = better rank)
	for rank, vr := range vectorResults {
		e, ok := fused[vr.ID]
		if !ok {
			e = &fusedEntry{metadata: vr.Metadata}
			fused[vr.ID] = e
		}
		e.vectorScore = vr.Score
		e.vectorRank = rank + 1
		e.fusedScore += vectorWeight / (RRFK + float64(rank+1))
	}

	addLexical := func(e *fusedEntry, br Result, rank int) {
		e.bm25Score = br.Score
		e.bm25Rank = rank
		e.fusedScore += bm25Weight / (RRFK + float64(rank))
	}
	// Add BM25 results (already sorted by score DESC)
	for rank, br := range bm25Results {
		e, ok := fused[br.ID]
		if !ok {
			e = &fusedEntry{metadata: br.Metadata}
			fused[br.ID] = e
		}
		addLexical(e, br, rank+1)
	}
	for rank, br := range supplemental {
		// Read actual positions even when a tie reorders the shallow prefix.
		// Existing lexical ranks keep their original contribution.
		if e := fused[br.ID]; e != nil && e.vectorRank != 0 && e.bm25Rank == 0 {
			addLexical(e, br, rank+1)
		}
	}

	// Convert to slice and sort by fused score DESC
	results := make([]HybridResult, 0, len(fused))
	for id, e := range fused {
		results = append(results, HybridResult{
			ID:          id,
			VectorScore: e.vectorScore,
			BM25Score:   e.bm25Score,
			FusedScore:  e.fusedScore,
			VectorRank:  e.vectorRank,
			BM25Rank:    e.bm25Rank,
			Metadata:    e.metadata,
		})
	}

	sort.Slice(results, func(i, j int) bool {
		a, b := results[i], results[j]
		if a.FusedScore != b.FusedScore {
			return a.FusedScore > b.FusedScore
		}
		if a.BM25Score != b.BM25Score {
			return a.BM25Score > b.BM25Score
		}
		if a.BM25Rank != b.BM25Rank {
			if a.BM25Rank == 0 {
				return false
			}
			if b.BM25Rank == 0 {
				return true
			}
			return a.BM25Rank < b.BM25Rank
		}
		if a.VectorRank != b.VectorRank {
			if a.VectorRank == 0 {
				return false
			}
			if b.VectorRank == 0 {
				return true
			}
			return a.VectorRank < b.VectorRank
		}
		return a.ID < b.ID
	})

	if len(results) > topK {
		results = results[:topK]
	}

	return results
}

// VectorResult matches what Levara Search returns.
type VectorResult struct {
	ID       string
	Score    float32 // distance (lower = more similar)
	Metadata string
}
