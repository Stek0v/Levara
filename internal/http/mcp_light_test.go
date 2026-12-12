package http

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/stek0v/levara/pkg/mcp"
)

const (
	lightInit  = `{"jsonrpc":"2.0","id":1,"method":"initialize"}`
	lightList  = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	lightStats = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"runtime_stats","arguments":{}}}`
)

type lightReply struct {
	session string
	Error   *mcp.RPCError
	Result  struct {
		Toolset struct {
			Name  string
			Count int `json:"tool_count"`
		}
		Tools json.RawMessage
		mcp.ToolResult
	}
}

func lightRequest(t *testing.T, app *fiber.App, method, path, body string, headers map[string]string, want int) lightReply {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for key, val := range headers {
		req.Header.Set(key, val)
	}
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("%s %s status=%d, want %d", method, path, resp.StatusCode, want)
	}
	var reply lightReply
	if want == fiber.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if reply.Error != nil {
			t.Fatalf("unexpected RPC error: %v", reply.Error)
		}
		reply.session = resp.Header.Get("Mcp-Session-Id")
	}
	return reply
}

func TestMCPLightRequiresOptIn(t *testing.T) {
	for _, option := range []string{"", "false", "invalid"} {
		t.Setenv("LEVARA_MCP_LIGHT", option)
		app := fiber.New()
		RegisterMCPAPI(app, APIConfig{})
		for _, method := range []string{"POST", "GET", "DELETE"} {
			lightRequest(t, app, method, "/mcp-light", lightInit, nil, 404)
		}
		lightRequest(t, app, "POST", "/mcp", lightInit, nil, 200)
	}
}

func TestMCPLightProfileAndAudit(t *testing.T) {
	t.Setenv("LEVARA_MCP_LIGHT", "true")
	t.Setenv("LEVARA_PROFILE", "personal")
	t.Setenv("LEVARA_LONG_HORIZON_RUNTIME", "1")
	for _, tc := range []struct{ mode, regular, memoryCommit string }{
		{"", "core", "0"}, {"full", "full", "1"}, {"ops", "ops", "0"},
	} {
		t.Run(tc.regular, func(t *testing.T) {
			t.Setenv("LEVARA_MCP_TOOLSET", tc.mode)
			t.Setenv("LEVARA_MEMORY_COMMIT", tc.memoryCommit)
			sink := &captureSink{}
			app := fiber.New()
			RegisterMCPAPI(app, APIConfig{MCPAudit: sink})
			var headers map[string]string
			for _, endpoint := range []struct{ path, mode string }{{"/mcp", tc.regular}, {"/mcp-light", "memory"}} {
				init := lightRequest(t, app, "POST", endpoint.path, lightInit, nil, 200)
				want := withToolGroups(mcp.ToolDescriptorsForMode(endpoint.mode))
				if init.session == "" || init.Result.Toolset.Name != endpoint.mode || init.Result.Toolset.Count != len(want) {
					t.Fatalf("%s initialize: %s (%d tools), want %s (%d tools) and a session", endpoint.path, init.Result.Toolset.Name, init.Result.Toolset.Count, endpoint.mode, len(want))
				}
				// Deliberately keep using the session created on /mcp.
				if headers == nil {
					headers = map[string]string{"Mcp-Session-Id": init.session}
				}
				list := lightRequest(t, app, "POST", endpoint.path, lightList, headers, 200)
				wire, err := json.Marshal(want)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(list.Result.Tools, wire) {
					t.Fatalf("%s descriptors or schemas differ from %s", endpoint.path, endpoint.mode)
				}
				res := lightRequest(t, app, "POST", endpoint.path, lightStats, headers, 200).Result
				allowed := endpoint.mode == "full" || endpoint.mode == "ops"
				if res.IsError == allowed || len(res.Content) != 1 || (!allowed && res.Content[0].Text != "method not found in active MCP toolset") {
					t.Fatalf("runtime_stats on %s returned %+v", endpoint.path, res.ToolResult)
				}
			}
			const instructions = `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"levara_instructions","arguments":{}}}`
			result := lightRequest(t, app, "POST", "/mcp-light", instructions, headers, 200).Result
			if result.IsError || len(result.Content) == 0 || result.Content[0].Text == "" {
				t.Fatal("memory tool unavailable")
			}
			if len(sink.entries) != 3 || sink.entries[0].Toolset != tc.regular || sink.entries[1].Toolset != "memory" || sink.entries[2].Toolset != "memory" {
				t.Fatal("audit toolsets must match each endpoint, including rejected calls")
			}
			lightRequest(t, app, "POST", "/mcp-light/2026-07-28", lightInit, nil, 404)
		})
	}
}

func TestMCPLightSessionOwnership(t *testing.T) {
	t.Setenv("LEVARA_MCP_LIGHT", "true")
	t.Setenv("LEVARA_TENANT_ENFORCED", "")
	const secret = "session-owner-test"
	db, cleanup := newAuthTestDB(t)
	defer cleanup()
	seedAuthUser(t, db, "owner")
	seedAuthUser(t, db, "peer")
	cfg := APIConfig{RequireAuth: true, DB: db, JWTSecret: secret}
	app, other := fiber.New(), fiber.New()
	RegisterMCPAPI(app, cfg)
	RegisterMCPAPI(other, cfg)
	lightRequest(t, app, "POST", "/mcp-light", lightInit, nil, 401)
	lightRequest(t, app, "POST", "/mcp-light", lightList, nil, 404)
	lightRequest(t, app, "POST", "/mcp-light", lightStats, nil, 404)
	lightRequest(t, app, "GET", "/mcp-light", "", nil, 400)
	for _, pair := range [][2]string{{"/mcp", "/mcp-light"}, {"/mcp-light", "/mcp"}} {
		owner := map[string]string{"Authorization": "Bearer " + createJWT("owner", "owner@example.test", secret)}
		init := lightRequest(t, app, "POST", pair[0], lightInit, owner, 200)
		owner["Mcp-Session-Id"] = init.session
		peer := map[string]string{"Authorization": "Bearer " + createJWT("peer", "peer@example.test", secret), "Mcp-Session-Id": init.session}
		lightRequest(t, app, "POST", pair[1], lightList, peer, 404)
		lightRequest(t, app, "GET", pair[1], "", peer, 404)
		lightRequest(t, app, "DELETE", pair[1], "", peer, 404)
		lightRequest(t, other, "DELETE", pair[1], "", owner, 404)
		lightRequest(t, app, "DELETE", pair[1], "", owner, 204)
		lightRequest(t, app, "DELETE", pair[0], "", owner, 404)
	}
	const key = "test-reader"
	if _, err := db.Exec("INSERT INTO api_keys (id,key_hash,user_id,permissions) VALUES ('key',?,'owner','read')", sha256Hash(key)); err != nil {
		t.Fatal(err)
	}
	const save = `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"save_memory","arguments":{"key":"x","value":"y"}}}`
	res := lightRequest(t, app, "POST", "/mcp-light", save, map[string]string{"X-API-Key": key}, 200).Result
	if !res.IsError || len(res.Content) != 1 || res.Content[0].Text != "API key permissions denied" {
		t.Fatalf("save_memory with read-only key: %+v", res.ToolResult)
	}
}
