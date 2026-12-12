package mcp

import (
	"reflect"
	"testing"
)

func TestToolDescriptorsLightMatchesMemoryProfile(t *testing.T) {
	t.Setenv("LEVARA_LONG_HORIZON_RUNTIME", "1")
	for _, enabled := range []string{"0", "1"} {
		t.Setenv("LEVARA_MEMORY_COMMIT", enabled)
		tools := ToolDescriptorsLight()
		if !reflect.DeepEqual(tools, ToolDescriptorsForMode("memory")) {
			t.Fatal("light descriptors must match memory, including input and output schemas")
		}
		seen := map[string]bool{}
		for _, tool := range tools {
			seen[tool.Name] = true
		}
		if !seen["save_memory"] || !seen["search"] || !seen["recall_memory"] || seen["runtime_stats"] || seen["task_open"] || seen["cognify"] ||
			seen["memory_commit_apply"] != (enabled == "1") || seen["memory_commit_preview"] != (enabled == "1") {
			t.Fatalf("unexpected light tools with LEVARA_MEMORY_COMMIT=%s: %v", enabled, seen)
		}
	}
}
