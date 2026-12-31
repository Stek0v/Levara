package chunker

import "strings"

// NormalizeMarkdownNewlines returns a parser view and the offsets of normalized CRLFs.
// Each pair adds one byte to original offsets strictly after its newline.
func NormalizeMarkdownNewlines(text string) (string, []int) {
	if !strings.ContainsRune(text, '\r') {
		return text, nil
	}
	var out strings.Builder
	out.Grow(len(text))
	var crlf []int
	for {
		line, rest, ok := strings.Cut(text, "\r")
		out.WriteString(line)
		if !ok {
			break
		}
		if strings.HasPrefix(rest, "\n") {
			crlf = append(crlf, out.Len())
			rest = rest[1:]
		}
		out.WriteByte('\n')
		text = rest
	}
	return out.String(), crlf
}
