package http

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/stek0v/levara/pkg/mcp"
)

func TestA2ATaskEvidenceReadsActualOwnedArtifact(t *testing.T) {
	t.Setenv("LEVARA_LONG_HORIZON_RUNTIME", "1")
	documentHTTPDialects(t, func(t *testing.T, f *documentHTTPFixture) {
		cfg := APIConfig{DB: f.db, RequireAuth: true, JWTSecret: "a2a-evidence-test", WorkspacePath: t.TempDir()}
		f.db.SetMaxOpenConns(1)
		ctx := taskProcessAuthorityContext(context.Background(), cfg)
		deps := NewMCPDeps(cfg)
		taskID, version := taskAuthorityOpen(t, ctx, deps, "a2a-evidence")
		proof := filepath.Join(cfg.WorkspacePath, "projects", "alpha", "main", "proof.md")
		if err := os.MkdirAll(filepath.Dir(proof), 0700); err != nil {
			t.Fatal(err)
		}
		content := []byte("actual proof")
		if err := os.WriteFile(proof, content, 0600); err != nil {
			t.Fatal(err)
		}
		receipt := mcp.ToolTaskReceipt(ctx, deps, map[string]any{
			"task_id": taskID, "base_version": version, "idempotency_key": "proof",
			"receipt_type": "artifact", "status": "pass", "criterion_ids": []any{"artifact"},
			"evidence_uri": "file://" + proof, "artifact_digest": fmt.Sprintf("sha256:%x", sha256.Sum256(content)),
			"workspace_revision": "a2a-test-revision",
		})
		version = int(taskAuthorityPayload(t, &receipt)["version"].(float64))
		before := taskAuthorityLedgerRead(t, f.db, taskID)
		var heartbeats int
		if err := f.db.QueryRow("SELECT COUNT(*) FROM heartbeats").Scan(&heartbeats); err != nil {
			t.Fatal(err)
		}
		app := fiber.New()
		api := app.Group("/api/v1", func(c *fiber.Ctx) error {
			c.Locals("auth_db", &DBRef{DB: f.db})
			return c.Next()
		})
		RegisterA2AEvidenceBearerGuard(api)
		api.Use(JWTMiddleware(cfg.JWTSecret, cfg.RequireAuth), TenantMiddleware(AccessConfig{DB: cfg.DB}))
		if err := RegisterA2ATaskEvidence(app, api, cfg, "http://127.0.0.1:8080"); err != nil {
			t.Fatal(err)
		}

		type reply struct {
			Error  *rpcError
			Result struct {
				Message struct {
					TaskID string
					Parts  []struct{ Data mcp.TaskEvidenceReport }
				}
			}
		}
		call := func(user, target string, apiKey ...string) (int, reply) {
			t.Helper()
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{"messageId":"test","role":"ROLE_USER","parts":[{"data":{"task_id":%q}}]}}}`, target)
			req := httptest.NewRequest(http.MethodPost, a2aEvidenceRPCPath, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("A2A-Version", "1.0")
			if user != "" {
				req.Header.Set("Authorization", "Bearer "+createJWT(user, user+"@example.com", cfg.JWTSecret))
			}
			if len(apiKey) != 0 {
				req.Header.Set("X-API-Key", apiKey[0])
			}
			resp, err := app.Test(req, 5000)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var out reply
			if resp.StatusCode == http.StatusOK {
				if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
					t.Fatal(err)
				}
			}
			return resp.StatusCode, out
		}
		if status, _ := call("", taskID); status != http.StatusUnauthorized {
			t.Fatalf("anonymous status=%d", status)
		}
		f.exec("INSERT INTO api_keys (id, user_id, key_hash) VALUES ('pilot-key', 'owner', $1)", apikeyHash("pilot-secret"))
		if status, _ := call("owner", taskID, "pilot-secret"); status != http.StatusUnauthorized {
			t.Fatalf("API key status=%d", status)
		}
		var lastUsed any
		if err := f.db.QueryRow("SELECT last_used FROM api_keys WHERE id='pilot-key'").Scan(&lastUsed); err != nil || lastUsed != nil {
			t.Fatalf("A2A touched API key usage: value=%v error=%v", lastUsed, err)
		}
		if _, out := call("peer", taskID); out.Error == nil || out.Error.Code != -32001 {
			t.Fatalf("foreign task response=%+v", out)
		}
		sharedTask, _ := taskAuthorityOpen(t, context.Background(), deps, "a2a-shared")
		if _, out := call("owner", sharedTask); out.Error == nil || out.Error.Code != -32001 {
			t.Fatalf("shared task response=%+v", out)
		}
		if _, out := call("owner", taskID); out.Error != nil || len(out.Result.Message.Parts) != 1 ||
			!out.Result.Message.Parts[0].Data.Valid || out.Result.Message.Parts[0].Data.Version != version ||
			out.Result.Message.TaskID != "" {
			t.Fatalf("valid evidence response=%+v", out)
		}
		if err := os.WriteFile(proof, []byte("changed proof"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, out := call("owner", taskID); out.Error != nil || len(out.Result.Message.Parts) != 1 ||
			out.Result.Message.Parts[0].Data.Valid || out.Result.Message.Parts[0].Data.FailedReceiptCount != 1 {
			t.Fatalf("changed evidence response=%+v", out)
		}
		if err := os.WriteFile(proof, content, 0600); err != nil {
			t.Fatal(err)
		}
		f.exec("UPDATE datasets SET owner_id='foreign' WHERE id='alpha'")
		if _, out := call("owner", taskID); out.Error != nil || len(out.Result.Message.Parts) != 1 ||
			out.Result.Message.Parts[0].Data.Valid || out.Result.Message.Parts[0].Data.FailedReceiptCount != 1 {
			t.Fatalf("revoked artifact access response=%+v", out)
		}
		if after := taskAuthorityLedgerRead(t, f.db, taskID); !reflect.DeepEqual(before, after) {
			t.Fatalf("verification changed the task ledger: before=%+v after=%+v", before, after)
		}
		var after int
		if err := f.db.QueryRow("SELECT COUNT(*) FROM heartbeats").Scan(&after); err != nil || after != heartbeats {
			t.Fatalf("verification changed heartbeats: before=%d after=%d err=%v", heartbeats, after, err)
		}
	})
}
