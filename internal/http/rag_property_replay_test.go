package http

import (
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
)

// TestRAGPropertyReplay runs the production property review on structurally valid
// proposals. Source numbers replace physical IDs only in the returned trace.
func TestRAGPropertyReplay(t *testing.T) {
	decoder, encoder, provider, model := openRAGReplay(t)
	seen := make(map[string]bool)
	for {
		var row struct {
			ID     string
			Packet struct {
				Question, Status, Answer string
				Sources                  []string
				Claims                   []struct {
					Text     string
					Excerpts [][]json.RawMessage
				}
			}
		}
		if err := decoder.Decode(&row); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		p := row.Packet
		if row.ID == "" || seen[row.ID] || p.Question == "" || p.Answer == "" ||
			(p.Status != "answer" && p.Status != "conflict") || len(p.Claims) == 0 {
			t.Fatalf("invalid proposal %q", row.ID)
		}
		seen[row.ID] = true
		ids := make([]string, len(p.Sources))
		for i := range ids {
			ids[i] = strconv.Itoa(i + 1)
		}
		draft := ragDecision{status: p.Status, answer: p.Answer}
		cited := make(map[int]bool)
		for _, c := range p.Claims {
			if strings.TrimSpace(c.Text) == "" || len(c.Excerpts) == 0 {
				t.Fatalf("empty claim in %q", row.ID)
			}
			claim := ragClaim{Text: c.Text}
			for _, pair := range c.Excerpts {
				var span ragSpan
				if len(pair) != 2 || json.Unmarshal(pair[0], &span.Source) != nil ||
					json.Unmarshal(pair[1], &span.Quote) != nil || span.Source < 1 || span.Source > len(ids) ||
					strings.TrimSpace(span.Quote) == "" || !strings.Contains(p.Sources[span.Source-1], span.Quote) {
					t.Fatalf("invalid excerpt in %q", row.ID)
				}
				cited[span.Source] = true
				claim.Citations = append(claim.Citations, span)
			}
			draft.claims = append(draft.claims, claim)
		}
		if p.Status == "conflict" && len(cited) < 2 {
			t.Fatalf("single-source conflict %q", row.ID)
		}
		d := reviewRAGProperty(t.Context(), provider, model, p.Question, "", p.Sources, ids, draft)
		if err := encoder.Encode(map[string]any{
			"id": row.ID, "accepted": d.status == draft.status && d.reason == "" && d.review != nil,
			"status": d.status, "reason": d.reason, "review": d.review,
		}); err != nil {
			t.Fatal(err)
		}
	}
}
