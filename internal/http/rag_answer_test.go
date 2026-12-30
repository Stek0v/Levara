package http

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
)

func TestRAGAnswerContractCitations(t *testing.T) {
	texts := []string{"Harbor North uses berth six.", "Harbor North uses berth nine."}
	ids := []string{"permit-a", "permit-b"}
	first := `{"text":"Berth six.","citations":[{"source":1,"quote":"berth six"}]}`
	second := `{"text":"Berth nine.","citations":[{"source":2,"quote":"berth nine"}]}`
	positive := `{"status":"answer","claims":[` + first + `]}`
	conflict := `{"status":"conflict","claims":[` + first + "," + second + `]}`
	for _, tc := range []struct {
		name, raw, status, answer string
		wantIDs                   []string
	}{
		{"one-selected", positive, "answer", "Berth six. [1]", ids[:1]},
		{"two-sides", conflict, "conflict", "Berth six. [1] Berth nine. [2]", ids},
		{"one-side-conflict", `{"status":"conflict","claims":[` + first + `]}`, "invalid", "", nil},
		{"unknown-with-claim", `{"status":"unknown","claims":[` + first + `]}`, "invalid", "", nil},
		{"wrong-source", `{"status":"answer","claims":[{"text":"six","citations":[{"source":2,"quote":"berth six"}]}]}`, "invalid", "", nil},
		{"out-of-range", `{"status":"answer","claims":[{"text":"six","citations":[{"source":3,"quote":"berth six"}]}]}`, "invalid", "", nil},
		{"uncited-claim", `{"status":"answer","claims":[{"text":"six","citations":[]}]}`, "invalid", "", nil},
		{"extraneous-id", `{"status":"answer","claims":[{"text":"six [8]","citations":[{"source":1,"quote":"berth six"}]}]}`, "invalid", "", nil},
		{"missing-claims", `{"status":"unknown"}`, "invalid", "", nil},
		{"extra-object", positive + positive, "invalid", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := checkedRAGAnswer(`{"decision":`+tc.raw+`}`, texts, ids, ids)
			if got.status != tc.status || got.answer != tc.answer || !slices.Equal(got.ids, tc.wantIDs) {
				t.Fatalf("decision=%+v", got)
			}
		})
	}
	if r := checkedRAGAnswer(`{"decision":`+positive+`}`, texts, []string{"same", "same"}, []string{"same"}); r.status != "invalid" {
		t.Fatalf("ambiguous canonical ID accepted: %+v", r)
	}
}

func TestRAGAnswerContractPublishedOrdinal(t *testing.T) {
	for _, tc := range []struct {
		ids  []string
		want string
	}{
		{[]string{"A", "A", "B"}, "Blue. [2]"},
		{[]string{"", "B"}, "Blue. [1]"},
	} {
		var chunks []fiber.Map
		var texts []string
		for _, id := range tc.ids {
			chunks = append(chunks, fiber.Map{"id": id})
			texts = append(texts, "Blue.")
		}
		raw := fmt.Sprintf(`{"decision":{"status":"answer","claims":[{"text":"Blue.","citations":[{"source":%d,"quote":"Blue."}]}]}}`, len(tc.ids))
		got := checkedRAGAnswer(raw, texts, tc.ids, extractEvidenceChunkIDs(chunks, 10))
		if got.status != "answer" || got.answer != tc.want || !slices.Equal(got.ids, []string{"B"}) {
			t.Fatalf("ids=%v decision=%+v", tc.ids, got)
		}
	}
}

func TestRAGAnswerContractHTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		name, raw, status, reason string
		failure                   error
	}{
		{"nonempty-irrelevant", `{"status":"unknown","claims":[]}`, "unknown", "insufficient_evidence", nil},
		{"bad-output", "an unstructured answer", "invalid", "invalid_generation", nil},
		{"provider-offline", "", "unavailable", "generation_unavailable", errors.New("offline")},
		{"answer", `{"status":"answer","claims":[{"text":"Loam.","citations":[{"source":1,"quote":"Loam"}]}]}`, "answer", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LEVARA_RAG_ANSWER_CONTRACT", "1")
			t.Setenv("LEVARA_RAG_ABSTAIN_THRESHOLD_RAG_COMPLETION", "0")
			t.Setenv("LLM_ENDPOINT", "http://unused.test")
			t.Setenv("LLM_MODEL", "fixture")
			env := newSearchTestEnv(t)
			env.cfg.DB = nil
			model := &recordingLLM{responses: []string{`{"decision":` + tc.raw + `}`}, err: tc.failure}
			env.cfg.LLMProvider = model
			env.insertVector("entities", "source-row", []float32{1, 0, 0, 0}, map[string]any{"text": "Loam is a soil mixture."})
			env.start()
			status, body := env.postSearch(map[string]any{"query_type": "RAG_COMPLETION", "query_text": "Which material?", "collection": "entities"})
			inventory, _ := body["evidence_ids"].([]any)
			cited, ok := body["cited_evidence_ids"].([]any)
			if status != 200 || body["answer_status"] != tc.status || body["abstain_reason"] != tc.reason || body["abstained"] != (tc.reason != "") || !ok || len(inventory) != 1 || inventory[0] != "source-row" || len(model.promptsSnapshot()) != 1 {
				t.Fatalf("response=%v status=%d", body, status)
			}
			if tc.status == "answer" {
				if body["answer"] != "Loam. [1]" || len(cited) != 1 || cited[0] != "source-row" {
					t.Fatalf("bad answer or citation: %v", body)
				}
			} else if len(cited) != 0 {
				t.Fatalf("refusal or failure leaked citations: %v", body)
			}
		})
	}
}

func TestRAGAnswerLegacyMissingSignal(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		missing bool
	}{
		{ragMissingSignal, true}, {"Quoted token " + ragMissingSignal + " [1]", false}, {"Ordinary answer. [1]", false},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv("LEVARA_RAG_ANSWER_CONTRACT", "")
			t.Setenv("LEVARA_RAG_ABSTAIN_THRESHOLD_RAG_COMPLETION", "0")
			t.Setenv("LLM_ENDPOINT", "http://unused.test")
			t.Setenv("LLM_MODEL", "fixture")
			env := newSearchTestEnv(t)
			env.cfg.DB = nil
			model := &recordingLLM{responses: []string{tc.raw}}
			env.cfg.LLMProvider = model
			env.insertVector("entities", "leaf", []float32{1, 0, 0, 0}, map[string]any{"text": "Marigolds were planted today."})
			env.start()
			status, body := env.postSearch(map[string]any{"query_type": "RAG_COMPLETION", "query_text": "Which material?", "collection": "entities"})
			want, reason := tc.raw, ""
			if tc.missing {
				want, reason = defaultAbstainMessage, "insufficient_evidence"
			}
			prompts := model.promptsSnapshot()
			if status != 200 || body["answer"] != want || body["abstained"] != tc.missing || body["abstain_reason"] != reason || len(prompts) != 1 || !strings.Contains(prompts[0], ragMissingSignal) {
				t.Fatalf("response=%v", body)
			}
		})
	}
}
