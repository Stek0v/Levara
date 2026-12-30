package http

import "testing"

func TestRAGAnswerReaderModesHTTP(t *testing.T) {
	const answer = `{"decision":{"status":"answer","claims":[{"text":"purple","spans":[2]}]}}`
	for _, tc := range []struct {
		name, mode, first, status, reason string
		replies                           []string
	}{
		{"selected", "spans", "", "answer", "", []string{answer}},
		{"classified-selected", "status-spans", "answer", "answer", "", []string{`{"status":"answer"}`, answer}},
		{"classified-refusal", "status", "unknown", "unknown", "insufficient_evidence", []string{`{"status":"unknown"}`}},
		{"classification-failed", "status-spans", "invalid", "invalid", "invalid_classification", []string{`{}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LEVARA_RAG_ANSWER_CONTRACT", tc.mode)
			t.Setenv("LEVARA_RAG_ABSTAIN_THRESHOLD_RAG_COMPLETION", "0")
			t.Setenv("LLM_ENDPOINT", "http://unused.test")
			t.Setenv("LLM_MODEL", "fixture")
			env := newSearchTestEnv(t)
			env.cfg.DB = nil
			model := &recordingLLM{responses: tc.replies}
			env.cfg.LLMProvider = model
			env.insertVector("entities", "card", []float32{1, 0, 0, 0}, map[string]any{"text": "The lid is gold. The label is purple."})
			env.start()
			code, b := env.postSearch(map[string]any{"query_type": "RAG_COMPLETION", "query_text": "Label colour?", "collection": "entities"})
			first, _ := b["reader_status"].(string)
			if code != 200 || first != tc.first || b["answer_status"] != tc.status || b["abstain_reason"] != tc.reason || b["abstained"] != (tc.reason != "") || len(model.promptsSnapshot()) != len(tc.replies) {
				t.Fatalf("wrong decision or model call count: %v", b)
			}
			if tc.status == "answer" {
				claim := b["answer_claims"].([]any)[0].(map[string]any)
				quote := claim["citations"].([]any)[0].(map[string]any)
				if b["answer"] != "purple [1]" || claim["text"] != "purple" || quote["source_id"] != "card" || quote["quote"] != "The label is purple." {
					t.Fatalf("incorrect published citation: %v", b)
				}
			} else if len(b["cited_evidence_ids"].([]any)) != 0 || b["answer_claims"] != nil {
				t.Fatalf("invalid or unknown result cites evidence: %v", b)
			}
		})
	}
}
