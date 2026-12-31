package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/stek0v/levara/pkg/chunker"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	mdtext "github.com/yuin/goldmark/text"
)

type markdownChunk struct {
	Index       int
	Text        string
	Section     string
	HeadingPath []string
	SourceSpan  *SourceSpan
}

type markdownSection struct {
	start int // byte offset of the heading or start of document
	path  []string
}

var markdownParser = parser.NewParser(parser.WithBlockParsers(parser.DefaultBlockParsers()...))

// Only document-level heading blocks establish the outline. Examples in code,
// HTML, lists and block quotes remain searchable under their enclosing heading.
func markdownLayout(text string) (sections []markdownSection, lineStarts []int) {
	for start := 0; start < len(text); {
		lineStarts = append(lineStarts, start)
		newline := strings.IndexByte(text[start:], '\n')
		if newline < 0 {
			break
		}
		start += newline + 1
	}
	source := []byte(text)
	root := markdownParser.Parse(mdtext.NewReader(source))
	sections = []markdownSection{{path: []string{}}}
	var titles [6]string
	for node := root.FirstChild(); node != nil; node = node.NextSibling() {
		h, ok := node.(*ast.Heading)
		if !ok || h.Lines().Len() == 0 {
			continue
		}
		lines := h.Lines()
		var parts []string
		for i := 0; i < lines.Len(); i++ {
			segment := lines.At(i)
			parts = append(parts, strings.TrimSpace(string(segment.Value(source))))
		}
		clear(titles[h.Level-1:])
		titles[h.Level-1] = strings.Join(parts, " ")
		path := make([]string, 0, h.Level)
		for _, title := range titles[:h.Level] {
			if title != "" {
				path = append(path, title)
			}
		}
		// The parser starts each segment at heading text, after any ATX
		// marker. Include the full original heading line in its section.
		line := sort.SearchInts(lineStarts, lines.At(0).Start+1) - 1
		sections = append(sections, markdownSection{lineStarts[line], path})
	}
	return sections, lineStarts
}

func chunkMarkdown(file MarkdownFile, opts IndexOptions) []markdownChunk {
	if opts.MinChunkChars <= 0 {
		opts.MinChunkChars = chunker.DefaultMinChunkChars
	}
	if opts.MaxChunkChars <= 0 {
		opts.MaxChunkChars = chunker.DefaultMaxChunkChars
	}
	text, crlf := chunker.NormalizeMarkdownNewlines(file.Text)
	sections, lines := markdownLayout(text)
	sum := sha256.Sum256([]byte(file.Text))
	// The package also accepts caller-defined digest identifiers. Only issue
	// byte citations for a digest that identifies the actual indexed input.
	verified := strings.TrimPrefix(file.FileDigest, "sha256:") == hex.EncodeToString(sum[:])
	var chunks []markdownChunk
	for i, section := range sections {
		end := len(text)
		if i+1 < len(sections) {
			end = sections[i+1].start
		}
		sectionWindows(text[section.start:end], opts, func(start, end int) {
			start += section.start
			end += section.start
			byteStart := start + sort.SearchInts(crlf, start)
			byteEnd := end + sort.SearchInts(crlf, end)
			ch := markdownChunk{Index: len(chunks), Text: file.Text[byteStart:byteEnd], HeadingPath: section.path}
			if len(ch.HeadingPath) != 0 {
				ch.Section = ch.HeadingPath[len(ch.HeadingPath)-1]
			}
			if verified {
				ch.SourceSpan = &SourceSpan{
					ByteStart: byteStart, ByteEnd: byteEnd,
					LineStart: sort.SearchInts(lines, start+1),
					LineEnd:   sort.SearchInts(lines, end),
				}
			}
			chunks = append(chunks, ch)
		})
	}
	return chunks
}

var paragraphBreak = regexp.MustCompile("\n\n")
var sentenceBreak = regexp.MustCompile(`[.!?]\s+`)

// Preserve the existing paragraph minimum and sentence grouping rules. Only
// use their normalized sizes for selection; the emitted evidence is a single
// original source range, including the spaces between sentences.
func paragraphOrSentenceWindows(text string, opts IndexOptions, emit func(start, end int)) {
	sentence := opts.ChunkStrategy == "sentence"
	delimiter := paragraphBreak
	if sentence {
		delimiter = sentenceBreak
	}
	var groupStart, groupEnd, size int
	flush := func() {
		if size >= opts.MinChunkChars {
			emit(groupStart, groupEnd)
		}
		size = 0
	}
	unit := func(start, end int) {
		part := strings.TrimLeftFunc(text[start:end], unicode.IsSpace)
		start = end - len(part)
		part = strings.TrimRightFunc(part, unicode.IsSpace)
		if part == "" {
			return
		}
		end = start + len(part)
		if !sentence {
			if utf8.RuneCountInString(part) >= opts.MinChunkChars {
				emit(start, end)
			}
			return
		}
		// ChunkBySentence historically budgets bytes of trimmed sentences
		// joined by a single space, and leaves oversized sentences intact.
		if size+len(part) >= opts.MaxChunkChars {
			flush()
		}
		if size == 0 {
			groupStart = start
		} else {
			size++
		}
		groupEnd = end
		size += len(part)
	}
	start := 0
	for _, m := range delimiter.FindAllStringIndex(text, -1) {
		end := m[0]
		if sentence {
			end++ // retain the punctuation
		}
		unit(start, end)
		start = m[1]
	}
	unit(start, len(text))
	flush()
}

// Merged sections respect the character budgets of the index request. All
// strategies emit byte offsets into the newline-normalized parser view.
func sectionWindows(text string, opts IndexOptions, emit func(start, end int)) {
	if opts.ChunkStrategy == "paragraph" || opts.ChunkStrategy == "sentence" {
		paragraphOrSentenceWindows(text, opts, emit)
		return
	}
	trimmed := strings.TrimLeftFunc(text, unicode.IsSpace)
	prefix := len(text) - len(trimmed)
	text = strings.TrimRightFunc(trimmed, unicode.IsSpace)
	if text == "" {
		return
	}
	if size := utf8.RuneCountInString(text); size <= opts.MaxChunkChars {
		if opts.ChunkStrategy == "sliding" || size >= opts.MinChunkChars {
			emit(prefix, prefix+len(text))
		}
		return
	}
	runes := []rune(text)
	offsets := make([]int, 0, len(runes)+1)
	for at := range text {
		offsets = append(offsets, prefix+at)
	}
	offsets = append(offsets, prefix+len(text))
	start, end := 0, len(runes)
	if opts.ChunkStrategy == "sliding" {
		overlap := opts.OverlapChars
		if overlap <= 0 {
			overlap = opts.MaxChunkChars / 5
		}
		snap := opts.SnapToSentence == nil || *opts.SnapToSentence
		chunker.WalkSlidingWindows(runes, opts.MaxChunkChars, overlap, snap, func(from, to int) {
			emit(offsets[from], offsets[to])
		})
		return
	}

	// Record paragraph endpoints without searching for emitted text.
	var breaks []int
	for i := start; i < end; {
		if !unicode.IsSpace(runes[i]) {
			i++
			continue
		}
		at, newlines := i, 0
		for i < end && unicode.IsSpace(runes[i]) {
			if runes[i] == '\n' {
				newlines++
			}
			i++
		}
		if newlines >= 2 {
			breaks = append(breaks, at)
		}
	}
	breaks = append(breaks, end)
	for start < end {
		limit := start + min(opts.MaxChunkChars, end-start)
		count := sort.SearchInts(breaks, limit+1)
		stop := limit
		if count > 0 {
			stop = breaks[count-1]
		} else if limit < end {
			// A single paragraph exceeds its rune budget.
			// Prefer to keep whole words where possible.
			for i := limit; i > start; i-- {
				if unicode.IsSpace(runes[i]) {
					stop = i
					break
				}
			}
		}
		if stop-start >= opts.MinChunkChars {
			emit(offsets[start], offsets[stop])
		}
		start = stop
		for start < end && unicode.IsSpace(runes[start]) {
			start++
		}
		breaks = breaks[sort.SearchInts(breaks, start+1):]
	}
}
