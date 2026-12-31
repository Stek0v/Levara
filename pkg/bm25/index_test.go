package bm25

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTokenize(t *testing.T) {
	tokens := tokenize("Levara is a Vector Database! Uses HNSW.")
	expected := []string{"levara", "is", "vector", "database", "uses", "hnsw"}
	if len(tokens) != len(expected) {
		t.Fatalf("expected %d tokens, got %d: %v", len(expected), len(tokens), tokens)
	}
	for i, tok := range tokens {
		if tok != expected[i] {
			t.Errorf("token[%d]: expected %q, got %q", i, expected[i], tok)
		}
	}
}

func TestTokenizeRussian(t *testing.T) {
	tokens := tokenize("Телепат Эмбер читает мысли")
	if len(tokens) != 4 {
		t.Fatalf("expected 4 tokens, got %d: %v", len(tokens), tokens)
	}
	if tokens[0] != "телепат" {
		t.Errorf("expected 'телепат', got %q", tokens[0])
	}
}

func TestAddAndSearch(t *testing.T) {
	idx := NewIndex()
	idx.Add("d1", "quantum computers use qubits for superposition", "")
	idx.Add("d2", "natural language processing analyzes text data", "")
	idx.Add("d3", "HNSW algorithm provides fast vector search", "")

	results := idx.Search("quantum qubits", 3)
	if len(results) == 0 {
		t.Fatal("expected results for 'quantum qubits'")
	}
	if results[0].ID != "d1" {
		t.Errorf("expected d1 as top result, got %s", results[0].ID)
	}
}

func TestSearchRussian(t *testing.T) {
	idx := NewIndex()
	idx.Add("r1", "Телепат Эмбер читает мысли других людей", "")
	idx.Add("r2", "Лукас командир ударной группы", "")
	idx.Add("r3", "Ураган изменил всё в городе-улье", "")

	results := idx.Search("телепат мысли", 3)
	if len(results) == 0 {
		t.Fatal("expected results for Russian query")
	}
	if results[0].ID != "r1" {
		t.Errorf("expected r1, got %s", results[0].ID)
	}
}

func TestRussianInflectionsFindSameDocument(t *testing.T) {
	idx := NewIndex()
	idx.Add("grove", "Садовники ухаживают за молодыми берёзами.", "trees")
	idx.Add("other", "Мастерская получила заказ.", "")
	for _, query := range []string{"садовникам", "молодых", "березы", "БЕРЁЗА"} {
		results := idx.SearchRussian(query, 2)
		if len(results) != 1 || results[0].ID != "grove" || results[0].Metadata != "trees" {
			t.Errorf("search(%q) = %v, want grove", query, results)
		}
	}
	if hits := idx.Search("садовникам", 2); len(hits) != 0 {
		t.Fatalf("literal search matched inflections: %v", hits)
	}
}

func TestRussianAnalysisPreservesLiteralTerms(t *testing.T) {
	got := tokenize("Widgets API42_01 Блок7 APIполями Київ 日本語 когда не ни оси")
	for i, word := range got {
		got[i] = lexicalTerm(word)
	}
	want := []string{"widgets", "api42", "01", "блок7", "apiполями", "київ", "日本語", "когда", "не", "ни", "оси"}
	if !slices.Equal(got, want) {
		t.Errorf("tokens = %q, want %q", got, want)
	}
}

func TestRussianAnalysisReplaysLegacySnapshotAndMutations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.jsonl")
	if err := os.WriteFile(path, []byte(`{"i":"tool","t":"кисточками","m":"paint"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	idx, err := LoadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if hits := idx.SearchRussian("кисточка", 1); len(hits) != 1 || hits[0].Metadata != "paint" {
		t.Fatalf("replayed search = %v, want paint", hits)
	}
	idx.Add("tool", "карандашами", "draw")
	if hits := idx.SearchRussian("кисточек кисточками", 1); len(hits) != 0 {
		t.Fatalf("replaced postings = %v", hits)
	}
	if hits := idx.SearchRussian("карандаши", 1); len(hits) != 1 || hits[0].Metadata != "draw" {
		t.Fatalf("replacement search = %v, want draw", hits)
	}
	idx.Remove("tool")
	if hits := idx.SearchRussian("карандаши", 1); len(hits) != 0 {
		t.Fatalf("removed postings = %v", hits)
	}
	if len(idx.russianForms) != 0 {
		t.Fatalf("removed forms = %v", idx.russianForms)
	}
	idx.Add("tool", "карандашами", "")
	idx.Clear()
	if len(idx.russianForms) != 0 {
		t.Fatalf("cleared forms = %v", idx.russianForms)
	}
}

func TestRussianScoresMatchCanonicallyIndexedText(t *testing.T) {
	idx, reference := NewIndex(), NewIndex()
	normalize := func(text string) string {
		terms := tokenize(text)
		for i, term := range terms {
			terms[i] = lexicalTerm(term)
		}
		return strings.Join(terms, " ")
	}
	// Столовая stems to столов, while the literal word столов stems to стол.
	// Keep them separate even when both occur in the same index.
	for id, text := range []string{"стол столы столами", "ряд столов", "столовая", "берег"} {
		idx.Add(fmt.Sprint(id), text, "")
		reference.Add(fmt.Sprint(id), normalize(text), "")
	}
	for _, query := range []string{"стол", "столах", "столовую", "столами стол"} {
		got := idx.SearchRussian(query, 10)
		want := reference.Search(normalize(query), 10)
		if !slices.Equal(got, want) {
			t.Errorf("search(%q) = %v, want %v", query, got, want)
		}
	}
}

func TestSearchNoMatch(t *testing.T) {
	idx := NewIndex()
	idx.Add("d1", "quantum computers", "")
	results := idx.Search("basketball game", 3)
	if len(results) != 0 {
		t.Errorf("expected 0 results for unrelated query, got %d", len(results))
	}
}

func TestRemove(t *testing.T) {
	idx := NewIndex()
	idx.Add("d1", "quantum qubits superposition", "")
	idx.Add("d2", "quantum entanglement", "")

	idx.Remove("d1")

	results := idx.Search("quantum", 3)
	if len(results) != 1 || results[0].ID != "d2" {
		t.Errorf("after remove d1, expected only d2, got %v", results)
	}
	if idx.Size() != 1 {
		t.Errorf("size after remove: expected 1, got %d", idx.Size())
	}
}

func TestClear(t *testing.T) {
	idx := NewIndex()
	idx.Add("d1", "text", "")
	idx.Clear()
	if idx.Size() != 0 {
		t.Errorf("size after clear: expected 0, got %d", idx.Size())
	}
}

func TestHybridSearch(t *testing.T) {
	vectorResults := []VectorResult{
		{ID: "d1", Score: 0.1, Metadata: "v-d1"},
		{ID: "d2", Score: 0.3, Metadata: "v-d2"},
		{ID: "d3", Score: 0.5, Metadata: "v-d3"},
	}
	bm25Results := []Result{
		{ID: "d2", Score: 5.0, Metadata: "b-d2"},
		{ID: "d4", Score: 3.0, Metadata: "b-d4"},
		{ID: "d1", Score: 1.0, Metadata: "b-d1"},
	}

	results := HybridSearch(vectorResults, bm25Results, 5, 1.0, 1.0)

	if len(results) == 0 {
		t.Fatal("expected hybrid results")
	}

	// d1 and d2 appear in BOTH lists → should score highest
	topIDs := map[string]bool{}
	for _, r := range results[:2] {
		topIDs[r.ID] = true
	}
	if !topIDs["d1"] || !topIDs["d2"] {
		t.Errorf("d1 and d2 should be top-2 (in both lists), got %v", results[:2])
	}

	// All results should have positive fused score
	for _, r := range results {
		if r.FusedScore <= 0 {
			t.Errorf("result %s has non-positive fused score: %f", r.ID, r.FusedScore)
		}
	}
}

func TestHybridWeights(t *testing.T) {
	vectorResults := []VectorResult{
		{ID: "vec-only", Score: 0.1},
	}
	bm25Results := []Result{
		{ID: "bm25-only", Score: 5.0},
	}

	// Heavy vector weight
	r1 := HybridSearch(vectorResults, bm25Results, 2, 10.0, 1.0)
	if r1[0].ID != "vec-only" {
		t.Errorf("with high vector weight, vec-only should be first, got %s", r1[0].ID)
	}

	// Heavy BM25 weight
	r2 := HybridSearch(vectorResults, bm25Results, 2, 1.0, 10.0)
	if r2[0].ID != "bm25-only" {
		t.Errorf("with high bm25 weight, bm25-only should be first, got %s", r2[0].ID)
	}
}

func TestHybridLexicalEvidencePreservesUnionAndInitialRanks(t *testing.T) {
	vector := []VectorResult{{ID: "v", Metadata: "vector metadata"}}
	lexical := []Result{{ID: "l", Score: 3}}
	// A tie moved the vector hit into the prefix. Use its first observed
	// deeper rank and retain the original rank and score for the lexical hit.
	deeper := []Result{{ID: "new", Score: 3}, {ID: "v", Score: 3}, {ID: "l", Score: 2}, {ID: "v", Score: 1}}
	results := HybridSearchWithLexicalEvidence(vector, lexical, deeper, 10, 2, 1)
	if len(results) != 2 {
		t.Fatalf("changed candidate union: %+v", results)
	}
	v, l := results[0], results[1]
	if v.ID != "v" || v.BM25Rank != 2 || v.BM25Score != 3 || v.FusedScore != 2.0/61+1.0/62 || v.Metadata != "vector metadata" {
		t.Errorf("unexpected vector corroboration: %+v", v)
	}
	if l.ID != "l" || l.BM25Rank != 1 || l.BM25Score != 3 || l.FusedScore != 1.0/61 {
		t.Errorf("initial lexical contribution changed: %+v", l)
	}
}

func TestHybridSearch_TieBreaksByBM25(t *testing.T) {
	vectorResults := []VectorResult{
		{ID: "semantic-neighbor", Score: 0.1},
		{ID: "exact-phrase", Score: 0.2},
	}
	bm25Results := []Result{
		{ID: "exact-phrase", Score: 10.0},
		{ID: "semantic-neighbor", Score: 1.0},
	}

	results := HybridSearch(vectorResults, bm25Results, 2, 1.0, 1.0)
	if len(results) != 2 {
		t.Fatalf("results len=%d, want 2", len(results))
	}
	if results[0].ID != "exact-phrase" {
		t.Fatalf("top result=%s, want exact-phrase; results=%+v", results[0].ID, results)
	}
}

func BenchmarkBM25Search(b *testing.B) {
	idx := NewIndex()
	for i := 0; i < 10000; i++ {
		idx.Add(fmt.Sprintf("d%d", i),
			fmt.Sprintf("document %d about quantum computing and machine learning algorithms number %d", i, i%100), "")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx.Search("quantum computing algorithms", 10)
	}
}

func BenchmarkBM25Add(b *testing.B) {
	idx := NewIndex()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx.Add(fmt.Sprintf("d%d", i), "quantum computing machine learning algorithms", "")
	}
}

func TestAverageLengthAfterReplacementDeletionAndClear(t *testing.T) {
	idx := NewIndex()
	idx.Add("a", "alpha beta gamma", "")
	idx.Add("b", "alpha", "")
	if idx.avgDL != 2 {
		t.Fatalf("initial average=%v", idx.avgDL)
	}
	idx.Add("a", "beta", "")
	if idx.avgDL != 1 {
		t.Fatalf("replacement average=%v", idx.avgDL)
	}
	idx.Remove("b")
	idx.Remove("missing")
	if idx.avgDL != 1 || len(idx.Search("alpha", 10)) != 0 {
		t.Fatal("delete left stale lengths/postings")
	}
	idx.Clear()
	idx.Add("c", "gamma delta", "")
	if idx.avgDL != 2 || len(idx.Search("gamma", 10)) != 1 {
		t.Fatal("clear left stale lengths")
	}
}
