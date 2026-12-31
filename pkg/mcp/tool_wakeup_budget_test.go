package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestWakeUpFitsCompleteScopedPinInTightBudget(t *testing.T) {
	d := setupWakeUpTestDB(t)
	coll := "memeval_0012345678_ctx"
	note := strings.Repeat("x", 122)
	seedMemory(t, d.db, "a", "pin_5", note, "project", "alice", coll, "infra", "fact", 1, 10)
	seedMemory(t, d.db, "b", "pin_4", note, "project", "alice", coll, "infra", "fact", 1, 9)
	seedMemory(t, d.db, "c", "other-owner", note, "project", "bob", coll, "infra", "fact", 1, 20)
	seedMemory(t, d.db, "d", "other-project", note, "project", "alice", "other", "infra", "fact", 1, 20)
	ctx := context.WithValue(context.Background(), UserIDKey, "alice")

	for _, tt := range []struct{ budget, count int }{{120, 1}, {48, 0}, {1000, 2}} {
		got := ToolWakeUp(ctx, d, map[string]any{"collection": coll, "max_tokens": float64(tt.budget)})
		wire := []byte(got.Content[0].Text)
		var bundle struct {
			TokensUsed int              `json:"tokens_used"`
			Pinned     []map[string]any `json:"pinned"`
		}
		if err := json.Unmarshal(wire, &bundle); err != nil || got.IsError {
			t.Fatalf("wake_up: %v %s", err, wire)
		}
		if len(wire) > tt.budget*4 || bundle.TokensUsed != len(wire)/4 || len(bundle.Pinned) != tt.count {
			t.Fatalf("budget %d, bytes %d, tokens %d, pins %d", tt.budget, len(wire), bundle.TokensUsed, len(bundle.Pinned))
		}
		if tt.count > 0 {
			row := bundle.Pinned[0]
			if row["key"] != "pin_5" || row["value"] != note || row["priority"] != float64(10) || row["verification_status"] != "unverified" {
				t.Fatalf("first pin: %v", row)
			}
		}
		if tt.count == 2 && bundle.Pinned[1]["key"] != "pin_4" {
			t.Fatalf("scope or order: %v", bundle.Pinned)
		}
	}
}
