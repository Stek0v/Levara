package http

import "testing"

func TestRAGAnswerPropertyCheckHTTP(t *testing.T) {
	const draft = `{"decision":{"status":"answer","claims":[{"text":"12 kg","citations":[{"source":1,"quote":"load rating is 12 kg"}]}]}}`
	for _, tc := range []struct {
		name, question, review, status, reason string
		accepted                               bool
	}{
		{"matches-rating", "What is the load rating?", `{"packet_status":"answer","complete":true,"citations":["direct"]}`, "answer", "", true},
		{"insufficient-for-weight", "How much does the shelf itself weigh?", `{"packet_status":"missing","complete":false,"citations":["wrong_property"]}`, "unknown", "insufficient_evidence", false},
		{"different-property-in-same-record", "What is the shelf length?", `{"packet_status":"answer","complete":false,"citations":["wrong_property"]}`, "invalid", "unsupported_claim", false},
		{"wrong-number-of-checks", "What is the load rating?", `{"packet_status":"answer","complete":true,"citations":[]}`, "invalid", "invalid_verification", false},
		{"empty-provider-result", "What is the load rating?", "", "unavailable", "verification_unavailable", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LEVARA_RAG_ANSWER_CONTRACT", "property")
			t.Setenv("LEVARA_RAG_ABSTAIN_THRESHOLD_RAG_COMPLETION", "0")
			t.Setenv("LLM_ENDPOINT", "http://unused.test")
			t.Setenv("LLM_MODEL", "fixture")
			env := newSearchTestEnv(t)
			env.cfg.DB = nil
			model := &recordingLLM{responses: []string{draft, tc.review}}
			env.cfg.LLMProvider = model
			env.insertVector("entities", "ticket", []float32{1, 0, 0, 0}, map[string]any{"text": "The shelf load rating is 12 kg. Its length is 90 cm."})
			env.start()
			code, body := env.postSearch(map[string]any{"query_type": "RAG_COMPLETION", "query_text": tc.question, "collection": "entities"})
			ids := body["cited_evidence_ids"].([]any)
			if code != 200 || body["answer_status"] != tc.status || body["abstain_reason"] != tc.reason || body["abstained"] != !tc.accepted ||
				(len(ids) > 0) != tc.accepted || len(model.promptsSnapshot()) != 2 {
				t.Fatalf("response=%v", body)
			}
			if tc.accepted && (body["answer"] != "12 kg [1]" || ids[0] != "ticket") {
				t.Fatalf("unbound answer: %v", body)
			}
			if tc.reason == "unsupported_claim" || tc.accepted || tc.status == "unknown" {
				trace := body["property_review"].(map[string]any)
				quote := trace["quotes"].([]any)[0].(map[string]any)
				if quote["quote"] != "load rating is 12 kg" || quote["source_id"] != "ticket" {
					t.Fatalf("unbound review: %v", trace)
				}
			} else if body["property_review"] != nil {
				t.Fatalf("unexpected review: %v", body)
			}
		})
	}
}

func TestRAGAnswerPropertyChecksAllPremisesAndConflict(t *testing.T) {
	for _, tc := range []struct {
		draft, review, want string
		count               int
	}{
		{"answer", `{"packet_status":"answer","complete":true,"citations":["bridge","direct"]}`, "answer", 2},
		{"answer", `{"packet_status":"answer","complete":false,"citations":["bridge","direct"]}`, "invalid", 2},
		{"answer", `{"packet_status":"answer","complete":true,"citations":["wrong_scope","direct"]}`, "invalid", 2},
		{"answer", `{"packet_status":"answer","complete":true,"citations":["irrelevant","direct"]}`, "invalid", 2},
		{"answer", `{"packet_status":"conflict","complete":true,"citations":["direct","direct"]}`, "invalid", 2},
		{"conflict", `{"packet_status":"conflict","complete":true,"citations":["direct","direct"]}`, "conflict", 2},
		{"conflict", `{"packet_status":"missing","complete":true,"citations":["direct","direct"]}`, "invalid", 2},
		{"unknown", `{"packet_status":"answer","complete":false,"citations":[]}`, "invalid", 0},
		{"unknown", `{"packet_status":"missing","complete":false,"citations":[]}`, "unknown", 0},
		{"unknown", `{"packet_status":"missing","citations":[]}`, "invalid", 0},
	} {
		if got := applyRAGPropertyReview(tc.review, ragDecision{status: tc.draft}, tc.count); got.status != tc.want {
			t.Errorf("%s %s: got %+v", tc.draft, tc.review, got)
		}
	}
}
