package mcp

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/stek0v/levara/pkg/bm25"
)

const (
	recallLexicalTerms      = 12
	recallLexicalCandidates = 128
)

// recallLexical handles a literal miss. SQL picks a bounded shortlist by
// term coverage within the authorized scope. BM25 then scores whole tokens
// on that shortlist so a rare name is worth more than a common query term.
func recallLexical(ctx context.Context, db *sql.DB, rewrite func(string) string, query, collection, room, hall, owner string) ([]map[string]any, error) {
	terms := recallQueryTerms(query)
	if len(terms) == 0 {
		return nil, nil
	}
	var coverage []string
	filters, args, _ := appendMemoryFilters(nil, nil, 1, collection, room, hall, owner, false)
	for _, term := range terms {
		forms := []string{term}
		// SQLite's built-in lower() only folds ASCII. Include the two
		// common non-ASCII case variants in candidate selection as well.
		if len(term) != utf8.RuneCountInString(term) {
			first, n := utf8.DecodeRuneInString(term)
			forms = append(forms, string(unicode.ToUpper(first))+term[n:], strings.ToUpper(term))
		}
		var predicates []string
		for i, form := range forms {
			if slices.Contains(forms[:i], form) {
				continue
			}
			args = append(args, "%"+form+"%")
			predicates = append(predicates, fmt.Sprintf("body LIKE $%d", len(args)))
		}
		coverage = append(coverage, "CASE WHEN "+strings.Join(predicates, " OR ")+" THEN 1 ELSE 0 END")
	}
	// MATERIALIZED makes both engines fold each scoped document once, even
	// when a question has many terms and several Unicode case forms.
	stmt := fmt.Sprintf(`WITH scoped AS MATERIALIZED (
		SELECT id, updated_at, lower(key || ' ' || value) AS body FROM memories WHERE %s
	), candidates AS (
		SELECT id, %s AS matches FROM scoped
		ORDER BY matches DESC, updated_at DESC, id LIMIT %d
	) SELECT %s FROM memories WHERE id IN (SELECT id FROM candidates WHERE matches > 0)
	ORDER BY updated_at DESC, id`, strings.Join(filters, " AND "), strings.Join(coverage, " + "), recallLexicalCandidates, memoryRowColumns)
	rows, err := db.QueryContext(ctx, rewrite(stmt), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates, err := scanMemoryRows(rows)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	return rankRecallCandidates(candidates, terms, false), nil
}

// Personal SQLite only. Scan bounded, authorized text once. Repeating LIKE
// for every term and case variant in SQLite/Wasm dominated query latency.
func hybridCandidates(ctx context.Context, tx *sql.Tx, rewrite func(string) string, terms []string, collection, room, hall, owner string) ([]map[string]any, error) {
	if len(terms) == 0 {
		return nil, nil
	}
	filters, args, _ := appendMemoryFilters(nil, []any{collection}, 2, collection, room, hall, owner, false)
	stmt := `WITH sample AS MATERIALIZED (
		SELECT id AS candidate FROM memories WHERE collection_name=$1 LIMIT 1025
	) SELECT id, key, value, updated_at FROM sample CROSS JOIN memories
	WHERE sample.candidate=memories.id AND (SELECT count(*) FROM sample)<=1024
	AND length(CAST(key AS BLOB))+length(CAST(value AS BLOB))<=8192 AND ` + strings.Join(filters, " AND ")
	rows, err := tx.QueryContext(ctx, rewrite(stmt), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type match struct {
		id, updated string
		count       int
	}
	var matches []match
	for rows.Next() {
		var m match
		var key, value string
		if err := rows.Scan(&m.id, &key, &value, &m.updated); err != nil {
			return nil, err
		}
		body := strings.ToLower(key + " " + value)
		for _, term := range terms {
			if strings.Contains(body, term) {
				m.count++
			}
		}
		if m.count > 0 {
			matches = append(matches, m)
		}
	}
	if err := rows.Err(); err != nil || len(matches) == 0 {
		return nil, err
	}
	slices.SortFunc(matches, func(a, b match) int {
		return cmp.Or(cmp.Compare(b.count, a.count), cmp.Compare(b.updated, a.updated), cmp.Compare(a.id, b.id))
	})
	// IDs come from this same read snapshot. Fetch full metadata only for
	// the shortlist, never for the entire collection.
	args = nil
	var params []string
	for _, m := range matches[:min(len(matches), 32)] {
		args = append(args, m.id)
		params = append(params, "?")
	}
	rows, err = tx.QueryContext(ctx, "SELECT "+memoryRowColumns+" FROM memories WHERE id IN ("+strings.Join(params, ",")+") ORDER BY updated_at DESC, id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates, err := scanMemoryRows(rows)
	if err != nil {
		return nil, err
	}
	return rankRecallCandidates(candidates, terms, true), nil
}

func rankRecallCandidates(candidates []map[string]any, terms []string, hybrid bool) []map[string]any {
	index := bm25.NewIndex()
	index.SetMaxDocs(recallLexicalCandidates)
	position := make(map[string]int, len(candidates))
	for i, row := range candidates {
		id := row["id"].(string)
		index.Add(id, row["key"].(string)+" "+row["value"].(string), "")
		position[id] = i
	}
	search := index.Search
	if hybrid {
		search = index.SearchRussian
	}
	ranked := search(strings.Join(terms, " "), len(candidates))
	slices.SortFunc(ranked, func(a, b bm25.Result) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		return cmp.Compare(position[a.ID], position[b.ID])
	})
	ranked = ranked[:min(len(ranked), recallMemorySQLLimit)]
	results := make([]map[string]any, 0, len(ranked))
	for _, hit := range ranked {
		results = append(results, candidates[position[hit.ID]])
	}
	return results
}

func recallRefinement() string {
	// Only the project registry opts workers in. Incremental also works offline.
	mode := os.Getenv("LEVARA_PERSONAL_REFINE")
	if mode != "" && os.Getenv("LEVARA_PERSONAL_SOCKET") != "" {
		switch mode {
		case "1", "trace", "hybrid", "hybrid-trace", "incremental", "adaptive":
			return mode
		}
	}
	return ""
}

func traceHybridFailure() {
	fmt.Fprintln(os.Stderr, "personal_hybrid error")
}

func completeHybridPage(rows, candidates []map[string]any) []map[string]any {
	for _, row := range candidates {
		if !slices.ContainsFunc(rows, func(r map[string]any) bool { return r["id"] == row["id"] }) {
			rows = append(rows, row)
			if len(rows) == recallMemoryVectorTopK {
				break
			}
		}
	}
	return rows
}

// refineRecall only sees a full page of current, authorized SQL rows. A
// confident leader or a clear top-five boundary keeps the original E5 order.
func refineRecall(ctx context.Context, query string, rows []map[string]any, hits []SearchResult, rank map[string]int, mode string, lexical func([]string) []map[string]any) {
	matched, added, promoted := -1, 0, 0
	if mode == "trace" || mode == "hybrid-trace" {
		// Benchmark only. Never log queries, identifiers, scores or text.
		defer func() {
			fmt.Fprintf(os.Stderr, "personal_refine matches=%d\n", matched)
			if mode == "hybrid-trace" {
				fmt.Fprintf(os.Stderr, "personal_hybrid added=%d promoted=%d\n", added, promoted)
			}
		}()
	}
	if rows[0]["key"] == query || ctx.Err() != nil {
		return
	}
	terms := recallQueryTerms(query)
	if len(terms) < 2 {
		return
	}
	scores := make(map[string]float64, len(rows))
	budget := 64 << 10
	previous := math.Inf(1)
	for _, row := range rows {
		id := row["id"].(string)
		i, ok := rank[id]
		budget -= len(row["key"].(string)) + len(row["value"].(string))
		if !ok || budget < 0 {
			return
		}
		s := float64(hits[i].Score)
		// Expanding a filtered page can append higher-scoring hits.
		// Preserve the original prefix when margins are not meaningful.
		if math.IsNaN(s) || math.IsInf(s, 0) || s > previous {
			return
		}
		previous = s
		scores[id] = s
	}
	score := func(row map[string]any) float64 { return scores[row["id"].(string)] }
	if score(rows[0])-score(rows[1]) >= 0.03 || score(rows[4])-score(rows[5]) >= 0.01 {
		return
	}
	page := rows
	var extraIDs []string
	if lexical != nil {
		// Missing dense scores start just behind the last E5 candidate.
		// Only the lexical bonus can bring them into the final page.
		for _, row := range lexical(terms) {
			id := row["id"].(string)
			size := len(row["key"].(string)) + len(row["value"].(string))
			if _, seen := scores[id]; seen || size > budget {
				continue
			}
			budget -= size
			scores[id] = previous - 0.001
			rows = append(rows, row)
			if mode == "hybrid-trace" {
				extraIDs = append(extraIDs, id)
			}
			added++
			if added == recallMemoryVectorTopK {
				break
			}
		}
	}
	index := bm25.NewIndex()
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		index.Add(row["id"].(string), row["key"].(string)+" "+row["value"].(string), "")
	}
	matches := index.SearchRussian(strings.Join(terms, " "), len(rows))
	matched = len(matches)
	if len(matches) == 0 || matches[0].Score <= 0 || ctx.Err() != nil {
		return
	}
	// A lexical match cannot bridge more than 0.03 cosine distance.
	for _, hit := range matches {
		scores[hit.ID] += 0.03 * hit.Score / matches[0].Score
	}
	slices.SortStableFunc(rows, func(a, b map[string]any) int {
		return cmp.Compare(score(b), score(a))
	})
	copy(page, rows)
	if mode == "hybrid-trace" {
		for i, row := range page[:5] {
			if slices.Contains(extraIDs, row["id"].(string)) {
				promoted |= 1 << i
			}
		}
	}
}

func recallQueryTerms(query string) []string {
	var terms []string
	for term := range strings.FieldsFuncSeq(strings.ToLower(query[:min(len(query), 4096)]), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len(term) < 2 || len(term) > 128 || slices.Contains(terms, term) {
			continue
		}
		switch term {
		case "am", "an", "and", "are", "as", "at", "be", "by", "did", "do", "does", "for", "from",
			"had", "has", "have", "how", "in", "is", "it", "me", "my", "of", "on", "or", "that", "the", "their",
			"there", "they", "to", "was", "were", "what", "when", "where", "which", "who", "with", "would", "you", "your",
			"бы", "был", "была", "были", "было", "где", "для", "его", "из", "как", "какой", "когда", "кто", "мы", "на", "по", "что", "это":
			continue
		}
		terms = append(terms, term)
		if len(terms) == recallLexicalTerms {
			break
		}
	}
	return terms
}
