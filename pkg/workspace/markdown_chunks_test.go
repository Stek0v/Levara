package workspace

import (
	"context"
	"crypto/sha256"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stek0v/levara/pkg/chunker"
)

func markdownFixture(text string) MarkdownFile {
	return MarkdownFile{Path: "guide.md", Text: text, FileDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(text)))}
}

func TestMarkdownChunksFenceAndQuoteCoordinates(t *testing.T) {
	// Mismatched markers, suffix text and shorter runs cannot close a fence.
	raw := "# Настройка C#\r\n\r\n  ~~~~bash\r\n  # пример\r\n  ~~~\r\n  ~~~~tail\r\n" +
		"  ` ` `\r\n  ## todavía código\r\n  ~~~~~  \r\n" +
		"  ## Operación ###\r\n\r\nУсловие.  Следствие.\r\n\t \r\nOtro hecho.\r\n" +
		"\r\n### Коротко\r\nда\r\n\r\n   ````md\r\n```\r\n# unterminated example\r\n"
	file := markdownFixture(raw)
	for _, strategy := range []string{"auto", "merged", "paragraph", "sentence", "sliding"} {
		t.Run(strategy, func(t *testing.T) {
			chunks := chunkMarkdown(file, IndexOptions{ChunkStrategy: strategy, MinChunkChars: 1, MaxChunkChars: 112})
			covered := make([]bool, len(raw))
			beginOp := strings.Index(raw, "  ## Operación")
			beginShort := strings.Index(raw, "### Коротко")
			lastStart := -1
			for i, ch := range chunks {
				s := ch.SourceSpan
				if s == nil || !utf8.ValidString(ch.Text) || raw[s.ByteStart:s.ByteEnd] != ch.Text || s.ByteStart <= lastStart || ch.Index != i {
					t.Fatalf("invalid chunk #%d %#v", i, ch)
				}
				lastStart = s.ByteStart
				if s.LineStart != 1+strings.Count(raw[:s.ByteStart], "\n") || s.LineEnd != 1+strings.Count(raw[:s.ByteEnd-1], "\n") {
					t.Fatalf("wrong lines %#v for %q", s, ch.Text)
				}
				for j := s.ByteStart; j < s.ByteEnd; j++ {
					covered[j] = true
				}
				path := []string{"Настройка C#"}
				if s.ByteStart < beginOp && s.ByteEnd > beginOp || s.ByteStart < beginShort && s.ByteEnd > beginShort {
					t.Fatalf("crosses section: %#v", ch)
				}
				if s.ByteStart >= beginOp {
					path = append(path, "Operación")
				}
				if s.ByteStart >= beginShort {
					path = append(path, "Коротко")
				}
				if !reflect.DeepEqual(ch.HeadingPath, path) {
					t.Fatalf("heading_path=%q want %q for %q", ch.HeadingPath, path, ch.Text)
				}
			}
			for i, r := range raw {
				if !strings.ContainsRune(" \t\r\n", r) && !covered[i] {
					t.Fatalf("indexed chunks skipped byte %d (%q)", i, r)
				}
			}
		})
	}
}

func TestMarkdownSlidingSpansForIdenticalText(t *testing.T) {
	snap := false
	file := markdownFixture("   " + strings.Repeat("ё", 240) + "\r\n")
	chunks := chunkMarkdown(file, IndexOptions{ChunkStrategy: "sliding", MaxChunkChars: 120, OverlapChars: 60, SnapToSentence: &snap})
	if len(chunks) != 3 {
		t.Fatalf("got %d windows, want 3", len(chunks))
	}
	for i, ch := range chunks {
		want := SourceSpan{ByteStart: 3 + 120*i, ByteEnd: 243 + 120*i, LineStart: 1, LineEnd: 1}
		if ch.SourceSpan == nil || *ch.SourceSpan != want || ch.Text != strings.Repeat("ё", 120) {
			t.Fatalf("window %d = %#v, want %#v", i, ch, want)
		}
	}
}

func TestIndexerPersistsOnlyContentBoundSpans(t *testing.T) {
	text := "# Uno\r\n\r\nDurante la prueba.\r\n"
	for _, verified := range []bool{false, true} {
		file := markdownFixture(text)
		if !verified {
			file.FileDigest = "custom-revision-id"
		}
		indexer := &Indexer{Manifest: NewManifest("docs", "main"), Store: newFakeVectorStore(), Embedder: &fakeEmbedder{}}
		res, err := indexer.IndexMarkdown(context.Background(), file, IndexOptions{Generation: "one", MinChunkChars: 1})
		if err != nil || len(res.Chunks) != 1 {
			t.Fatalf("chunks=%#v, err=%v", res.Chunks, err)
		}
		ch := res.Chunks[0]
		meta, found := ch.Metadata["source_span"]
		rec := indexer.Manifest.Chunks[ch.ID]
		if found != verified || (rec.SourceSpan != nil) != verified {
			t.Fatalf("verified=%v, metadata=%#v, record=%#v", verified, meta, rec)
		}
		if verified && (meta != *rec.SourceSpan || file.Text[rec.SourceSpan.ByteStart:rec.SourceSpan.ByteEnd] != ch.Text || rec.FileDigest != file.FileDigest) {
			t.Fatalf("unbound source evidence: %#v / %#v", ch, rec)
		}
	}
}

func TestMarkdownOutlineFencedContainersAndSetext(t *testing.T) {
	file := markdownFixture("Proyecto\r\n========\r\n\r\n- ```md\r\n  # Within list fence\r\n  ```\r\n\r\n" +
		"> ~~~md\r\n> # Within quote fence\r\n> ~~~\r\n\r\n    # Indented example\r\n\r\n" +
		"    ```\r\n\r\nPrimer\r\ncapítulo\r\n---------\r\nDetalle.\r\n\r\n#### Данные\r\nx\r\n## Next\r\ny")
	chunks := chunkMarkdown(file, IndexOptions{ChunkStrategy: "merged", MinChunkChars: 1, MaxChunkChars: 1000})
	want := [][]string{{"Proyecto"}, {"Proyecto", "Primer capítulo"}, {"Proyecto", "Primer capítulo", "Данные"}, {"Proyecto", "Next"}}
	if len(chunks) != len(want) {
		t.Fatalf("chunks %#v, want four sections", chunks)
	}
	for i, path := range want {
		if !reflect.DeepEqual(chunks[i].HeadingPath, path) {
			t.Fatalf("chunk %d path %q, want %q", i, chunks[i].HeadingPath, path)
		}
	}
}

func TestMarkdownExplicitStrategyCompatibility(t *testing.T) {
	text := strings.Repeat("Un fait court. ", 12) + "\n\nfact\n\n" + strings.Repeat("Слово ", 80) + "!"
	for _, strategy := range []string{"sliding", "paragraph", "sentence"} {
		t.Run(strategy, func(t *testing.T) {
			file := markdownFixture(strings.ReplaceAll(text, "\n", "\r\n"))
			opts := IndexOptions{ChunkStrategy: strategy, MaxChunkChars: 100, MinChunkChars: 32, OverlapChars: 20}
			var want []chunker.Chunk
			switch strategy {
			case "sliding":
				want = chunker.ChunkBySlidingOpts(text, 100, 20, true, "test")
			case "paragraph":
				want = chunker.ChunkByParagraphSimple(text, 32, "test")
			case "sentence":
				want = chunker.ChunkBySentence(text, 32, 100, "test")
			}
			got := chunkMarkdown(file, opts)
			if len(got) != len(want) {
				t.Fatalf("%s got %d windows, want %d", strategy, len(got), len(want))
			}
			for i, ch := range got {
				body := strings.ReplaceAll(ch.Text, "\r\n", "\n")
				if strategy == "sentence" {
					// Legacy text joins sentences with one space. Position-
					// aware evidence preserves whitespace from the document.
					body = sentenceBreak.ReplaceAllStringFunc(body, func(match string) string { return match[:1] + " " })
				}
				if body != want[i].Text {
					t.Fatalf("%d: %q, want %q", i, body, want[i].Text)
				}
			}
		})
	}
}

func TestMarkdownStandaloneCRAndMixedLineEndings(t *testing.T) {
	file := markdownFixture("# Uno\rtexto\r\n## Два\rда\n# Tres\rfin.")
	chunks := chunkMarkdown(file, IndexOptions{ChunkStrategy: "merged", MinChunkChars: 1})
	want := []string{"# Uno\rtexto", "## Два\rда", "# Tres\rfin."}
	if len(chunks) != len(want) {
		t.Fatal(chunks)
	}
	for i, ch := range chunks {
		s := ch.SourceSpan
		if s == nil || ch.Text != want[i] || file.Text[s.ByteStart:s.ByteEnd] != ch.Text || s.LineStart != 2*i+1 || s.LineEnd != 2*i+2 {
			t.Fatalf("%#v / %#v, want %q", ch, s, want[i])
		}
	}
}

func TestMarkdownMergedKeepsConfiguredMinimum(t *testing.T) {
	file := markdownFixture("# A\n\nsmall\n\n## B\n\nthis paragraph exceeds the minimum")
	got := chunkMarkdown(file, IndexOptions{ChunkStrategy: "auto", MinChunkChars: 12, MaxChunkChars: 80})
	if len(got) != 1 || got[0].Section != "B" {
		t.Fatalf("unexpected chunks: %#v", got)
	}
}
