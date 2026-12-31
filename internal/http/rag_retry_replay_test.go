package http

import (
	"encoding/json"
	"io"
	"net/url"
	"os"
	"testing"

	"github.com/stek0v/levara/pkg/llm"
)

func openRAGReplay(t *testing.T) (*json.Decoder, *json.Encoder, llm.Provider, string) {
	t.Helper()
	input := os.Getenv("REPLAY_INPUT")
	if input == "" {
		t.Skip("set REPLAY_INPUT to replay frozen packets")
	}
	endpoint, err := url.Parse(os.Getenv("REPLAY_ENDPOINT"))
	if err != nil || endpoint.Scheme != "http" || endpoint.Hostname() != "127.0.0.1" ||
		endpoint.Port() == "" || endpoint.Path != "/v1" || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.Fragment != "" {
		t.Fatal("REPLAY_ENDPOINT must be http://127.0.0.1:port/v1")
	}
	model := os.Getenv("REPLAY_MODEL")
	if model == "" {
		t.Fatal("REPLAY_MODEL is required")
	}
	in, err := os.Open(input)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close() })
	out, err := os.OpenFile(os.Getenv("REPLAY_OUTPUT"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := out.Close(); err != nil {
			t.Error(err)
		}
	})
	decoder, encoder := json.NewDecoder(in), json.NewEncoder(out)
	decoder.DisallowUnknownFields()
	return decoder, encoder, llm.NewOpenAIProvider(endpoint.String(), ""), model
}

// TestRAGRetryReplay runs only the additional reader call. The input consists of
// frozen sentinel cases, each with the texts and IDs in native inventory order.
func TestRAGRetryReplay(t *testing.T) {
	decoder, encoder, provider, model := openRAGReplay(t)
	seen := make(map[string]bool)
	for {
		var row struct {
			ID, Question string
			Texts, IDs   []string
		}
		if err := decoder.Decode(&row); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if row.ID == "" || seen[row.ID] || row.Question == "" || len(row.IDs) == 0 || len(row.IDs) != len(row.Texts) {
			t.Fatalf("invalid replay packet %q", row.ID)
		}
		seen[row.ID] = true
		d := recoverRAG(t.Context(), provider, model, row.Question, "", row.Texts, row.IDs, row.IDs)
		overrides := map[string]any{}
		if d.status == "answer" || d.status == "conflict" {
			overrides = map[string]any{
				"answer": d.answer, "abstained": false, "abstain_reason": d.reason,
				"answer_status": d.status, "reader_status": "unknown", "cited_evidence_ids": d.ids,
				"answer_claims": ragClaimDetails(d.claims, row.IDs),
			}
		}
		if err := encoder.Encode(map[string]any{
			"id": row.ID, "overrides": overrides, "retry_status": d.status, "retry_reason": d.reason,
		}); err != nil {
			t.Fatal(err)
		}
	}
}
