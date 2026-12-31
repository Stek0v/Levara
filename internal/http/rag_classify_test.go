package http

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stek0v/levara/pkg/llm"
)

type captureClassificationLLM struct {
	recordingLLM
	request llm.CompletionRequest
}

func (p *captureClassificationLLM) ChatCompletion(ctx context.Context, req llm.CompletionRequest) (*llm.CompletionResponse, error) {
	p.request = req
	return p.recordingLLM.ChatCompletion(ctx, req)
}

func TestRAGPacketClassification(t *testing.T) {
	for _, tc := range []struct{ raw, status, reason string }{
		{`{"status":"unknown"}`, "unknown", ""},
		{`{"status":"conflict"}`, "conflict", ""},
		{`{"status":"answer"}`, "answer", ""},
		{`{"status":"answer","status":"unknown"}`, "invalid", "invalid_classification"},
		{`{"STATUS":"answer"}`, "invalid", "invalid_classification"},
		{`{"status":"guess"}`, "invalid", "invalid_classification"},
		{`{"status":"answer","note":"guess"}`, "invalid", "invalid_classification"},
		{`{"status":"answer"} {}`, "invalid", "invalid_classification"},
		{"", "unavailable", "classification_unavailable"},
	} {
		llm := &captureClassificationLLM{recordingLLM: recordingLLM{responses: []string{tc.raw}}}
		status, reason := classifyRAGPacket(t.Context(), llm, "local", "Which gate?", "", []string{"[1] East on Tuesday."})
		if status != tc.status || reason != tc.reason || llm.request.MaxTokens != ragClassificationTokens || !strings.Contains(llm.request.Messages[1].Content, "[1] East on Tuesday.") {
			t.Fatalf("%q: got %q/%q, request=%+v", tc.raw, status, reason, llm.request)
		}
	}
	failed := &recordingLLM{err: errors.New("offline")}
	if status, reason := classifyRAGPacket(t.Context(), failed, "local", "gate?", "", nil); status != "unavailable" || reason != "classification_unavailable" {
		t.Fatalf("unavailable provider: %q/%q", status, reason)
	}
}

func TestRAGClassifiedLiteral(t *testing.T) {
	const answer = `{"decision":{"status":"answer","claims":[{"text":"East.","citations":[{"source":1,"quote":"East"}]}]}}`
	texts, ids := []string{"East."}, []string{"a"}
	for _, tc := range []struct{ forced, want string }{{"answer", "answer"}, {"conflict", "invalid"}, {"", "answer"}} {
		provider := &captureClassificationLLM{recordingLLM: recordingLLM{responses: []string{answer}}}
		got := generateClassifiedLiteralRAG(t.Context(), provider, "local", "Which gate?", "", []string{"[1] East."}, texts, ids, ids, tc.forced)
		schema, _ := json.Marshal(provider.request.ResponseFormat)
		if got.status != tc.want || (got.status == "invalid" && (got.reason != "invalid_generation" || len(got.ids) != 0)) {
			t.Fatalf("required=%s got=%+v", tc.forced, got)
		}
		if tc.forced == "" {
			if provider.request.MaxTokens != 2000 || !strings.Contains(string(schema), `"anyOf"`) {
				t.Fatalf("single-pass request drift: %+v", provider.request)
			}
		} else if provider.request.MaxTokens+ragClassificationTokens != 2000 || !strings.Contains(string(schema), `"enum":["`+tc.forced+`"]`) || strings.Contains(string(schema), `"anyOf"`) {
			t.Fatalf("required status=%s request=%+v", tc.forced, provider.request)
		}
	}
}
