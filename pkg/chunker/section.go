package chunker

import (
	"bytes"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	mdtext "github.com/yuin/goldmark/text"
)

// SectionBoundary marks the start of a document section.
type SectionBoundary struct {
	Offset int    // character (rune) offset in the original text
	Name   string // section heading text
}

// Regex patterns for section detection
var (
	// Markdown headers: ## Title, ### Title, etc.
	markdownHeaderRe = regexp.MustCompile(`(?m)^#{1,4}\s+(.+)$`)

	// Russian chapter headers: "Глава N" (already detected in paragraph.go for chapter numbers)
	chapterHeaderRe = regexp.MustCompile(`(?m)^Глава\s+\d+[.:)]*\s*(.*)$`)
)

var sectionParser = parser.NewParser(parser.WithBlockParsers(parser.DefaultBlockParsers()...))

// codeLineStarts indexes physical line starts, including indentation stripped
// by the Markdown parser inside fenced and indented code blocks.
func codeLineStarts(source []byte) map[int]bool {
	lines := map[int]bool{}
	root := sectionParser.Parse(mdtext.NewReader(source))
	_ = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering && (n.Kind() == ast.KindCodeBlock || n.Kind() == ast.KindFencedCodeBlock) {
			segments := n.Lines()
			for i := 0; i < segments.Len(); i++ {
				at := segments.At(i).Start
				lines[bytes.LastIndexByte(source[:at], '\n')+1] = true
			}
		}
		return ast.WalkContinue, nil
	})
	return lines
}

// DetectSections scans text for section boundaries.
// Supports:
//   - Markdown headers (## Section Name)
//   - Title-case lines followed by blank lines
//   - Russian chapter headers (Глава N)
//
// Returns boundaries sorted by offset.
func DetectSections(text string) []SectionBoundary {
	if text == "" {
		return nil
	}

	text, crlf := NormalizeMarkdownNewlines(text)
	code := codeLineStarts([]byte(text))
	var sections []SectionBoundary
	lines := strings.Split(text, "\n")
	byteOff, runeOff := 0, 0
	for i, line := range lines {
		if !code[byteOff] {
			var name string
			switch match := markdownHeaderRe.FindStringSubmatch(line); {
			case match != nil:
				name = strings.TrimSpace(match[1])
			case chapterHeaderRe.MatchString(line):
				name = strings.TrimSpace(line)
			case i+1 < len(lines) && strings.TrimSpace(lines[i+1]) == "" && isTitleCaseLine(strings.TrimSpace(line)):
				name = strings.TrimSpace(line)
			}
			if name != "" {
				sections = append(sections, SectionBoundary{Offset: runeOff + sort.SearchInts(crlf, byteOff), Name: name})
			}
		}
		byteOff += len(line) + 1
		runeOff += utf8.RuneCountInString(line) + 1
	}
	return sections
}

// FindSectionForOffset returns the section name for a given rune offset.
// Returns "" if no section has been detected before this offset.
func FindSectionForOffset(sections []SectionBoundary, offset int) string {
	result := ""
	for _, s := range sections {
		if s.Offset <= offset {
			result = s.Name
		} else {
			break
		}
	}
	return result
}

// isTitleCaseLine checks if a line looks like a section heading:
// starts with uppercase, length 3-80, not a sentence (no ending punctuation),
// contains mostly letters/spaces.
func isTitleCaseLine(line string) bool {
	if len(line) < 3 || len(line) > 80 {
		return false
	}

	runes := []rune(line)

	// Must start with uppercase letter
	if !unicode.IsUpper(runes[0]) {
		return false
	}

	// Must not end with sentence punctuation
	last := runes[len(runes)-1]
	if last == '.' || last == '!' || last == '?' || last == ':' || last == ';' {
		return false
	}

	// Must be mostly letters, spaces, digits, hyphens
	nonAlpha := 0
	for _, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsSpace(r) && !unicode.IsDigit(r) && r != '-' && r != '–' && r != '—' {
			nonAlpha++
		}
	}
	// Allow up to 20% non-alpha characters
	if float64(nonAlpha)/float64(len(runes)) > 0.2 {
		return false
	}

	return true
}
