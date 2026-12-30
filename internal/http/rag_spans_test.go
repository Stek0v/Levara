package http

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestRAGSpanBoundaries(t *testing.T) {
	text := " Dr.\u2003Ree read 2.4 kg.\nБирка U.S. стандартная! Дальше. 中文。下一句！？"
	spans, packet := ragSourceSpans([]string{text, "One sentence"})
	want := []ragSpan{{1, "Dr.\u2003Ree read 2.4 kg."}, {1, "Бирка U.S. стандартная!"},
		{1, "Дальше."}, {1, "中文。"}, {1, "下一句！？"}, {2, "One sentence"}}
	if !reflect.DeepEqual(spans, want) || strings.Count(packet, "2.4") != 1 {
		t.Fatalf("spans=%v packet=%s", spans, packet)
	}
	long := strings.Repeat("Same sentence. ", 21) + "Final."
	spans, packet = ragSourceSpans([]string{long})
	if len(spans) != 12 || !strings.HasSuffix(spans[11].Quote, "Final.") || strings.Count(packet, "Same sentence.") != 21 {
		t.Fatalf("lost text or unbounded span count: %v", spans)
	}
}

func TestRAGSpanSelectionUsesCanonicalSourceAndRetainsExactQuotes(t *testing.T) {
	draft := `{"decision":{"status":"answer","claims":[{"text":"Linen","spans":[4,2,1]}]}}`
	got := generateSelectedRAG(context.Background(), &recordingLLM{responses: []string{draft}}, "test", "Which material?", "",
		[]string{"Tag was red. Tags identify batches.", "Old note. Material was linen."},
		[]string{"tag", "record"}, []string{"tag", "record"}, "")
	if got.status != "answer" || got.answer != "Linen [2] [1]" || !reflect.DeepEqual(got.ids, []string{"record", "tag"}) {
		t.Fatalf("bad render: %+v", got)
	}
	cites := got.claims[0].Citations
	if len(cites) != 3 || cites[0].Quote != "Material was linen." || cites[0].Source != 2 ||
		cites[1].Quote != "Tags identify batches." || cites[2].Quote != "Tag was red." {
		t.Fatalf("wrong excerpts: %+v", cites)
	}
}

func TestRAGSpanSelectionGuards(t *testing.T) {
	for _, tc := range []struct {
		name, status, spans, required string
		sources, inventory            []string
		want                          string
	}{
		{"distinct-conflict", "conflict", "[2,1]", "conflict", []string{"left", "right"}, []string{"right", "left"}, "conflict"},
		{"fake-conflict", "conflict", "[1]", "conflict", []string{"left", "right"}, []string{"right", "left"}, "invalid"},
		{"wrong-status", "answer", "[1]", "conflict", []string{"left", "right"}, []string{"right", "left"}, "invalid"},
		{"range", "answer", "[3]", "", []string{"left", "right"}, []string{"right", "left"}, "invalid"},
		{"zero", "answer", "[0]", "", []string{"left", "right"}, []string{"right", "left"}, "invalid"},
		{"duplicate-span", "answer", "[2,2]", "", []string{"left", "right"}, []string{"right", "left"}, "invalid"},
		{"wrong-type", "answer", `["1"]`, "", []string{"left", "right"}, []string{"right", "left"}, "invalid"},
		{"missing-inventory", "answer", "[1]", "", []string{"left", "right"}, []string{"right"}, "invalid"},
		{"ambiguous-id", "answer", "[1]", "", []string{"left", "left"}, []string{"left"}, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"decision":{"status":"` + tc.status + `","claims":[{"text":"Result","spans":` + tc.spans + `}]}}`
			got := generateSelectedRAG(context.Background(), &recordingLLM{responses: []string{raw}}, "test", "value?", "",
				[]string{"The same text.", "The same text."}, tc.sources, tc.inventory, tc.required)
			if got.status != tc.want || (got.status == "conflict" && got.answer != "Result [1] [2]") {
				t.Fatalf("got %+v", got)
			}
		})
	}
}
