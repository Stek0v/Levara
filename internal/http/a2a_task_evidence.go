package http

import (
	"context"
	"database/sql"
	"errors"
	"mime"
	"net"
	stdhttp "net/http"
	"net/url"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/adaptor"
	"github.com/google/uuid"

	accesspkg "github.com/stek0v/levara/pkg/access"
	"github.com/stek0v/levara/pkg/mcp"
)

const a2aEvidenceRPCPath = "/api/v1/a2a"

// RegisterA2AEvidenceBearerGuard rejects other credentials before the shared
// API auth middleware can use them, including updating API key usage.
func RegisterA2AEvidenceBearerGuard(api fiber.Router) {
	api.Post("/a2a", func(c *fiber.Ctx) error {
		scheme, token, _ := strings.Cut(strings.TrimSpace(c.Get("Authorization")), " ")
		token = strings.TrimSpace(token)
		if !strings.EqualFold(scheme, "Bearer") || token == "" || token == "null" || token == "undefined" ||
			strings.ContainsAny(token, " \t\r\n") || c.Get("X-API-Key") != "" {
			c.Set("Cache-Control", "no-store")
			c.Set("WWW-Authenticate", "Bearer")
			return c.SendStatus(fiber.StatusUnauthorized)
		}
		c.Request().Header.Set("Authorization", "Bearer "+token)
		return c.Next()
	})
}

// RegisterA2ATaskEvidence enables one read-only skill at an explicitly
// configured public origin. The RPC uses the existing API auth and rate limits.
func RegisterA2ATaskEvidence(root, api fiber.Router, cfg APIConfig, publicOrigin string) error {
	if strings.TrimSpace(publicOrigin) == "" {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(publicOrigin))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return errors.New("LEVARA_A2A_PUBLIC_URL must be an absolute origin")
	}
	host := u.Hostname()
	if u.Scheme != "https" && !(u.Scheme == "http" && (strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback())) {
		return errors.New("LEVARA_A2A_PUBLIC_URL requires HTTPS or loopback HTTP")
	}
	if cfg.DB == nil || !mcp.ToolAllowedForMode("full", "task_validate") {
		return errors.New("a SQL database and LEVARA_LONG_HORIZON_RUNTIME=1 are required")
	}
	u.Path = a2aEvidenceRPCPath
	card := &a2a.AgentCard{
		Name:                "Levara",
		Description:         "Read-only verification of evidence for an existing Levara task.",
		Version:             "1.0.0",
		SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(u.String(), a2a.TransportProtocolJSONRPC)},
		DefaultInputModes:   []string{"application/json"},
		DefaultOutputModes:  []string{"application/json"},
		SecuritySchemes: a2a.NamedSecuritySchemes{
			"bearer": a2a.HTTPAuthSecurityScheme{Scheme: "bearer"},
		},
		SecurityRequirements: a2a.SecurityRequirementsOptions{{"bearer": {}}},
		Skills: []a2a.AgentSkill{{
			ID: "verify-task-evidence", Name: "Verify task evidence",
			Description: "Send one JSON data part with task_id to verify the evidence of a task you own.",
			Tags:        []string{"task", "evidence"},
		}},
	}
	root.Get("/.well-known/agent-card.json", adaptor.HTTPHandler(a2asrv.NewStaticAgentCardHandler(card)))
	// The interceptor answers every supported operation synchronously. A direct
	// A2A message needs neither an agent executor nor an A2A task lifecycle.
	h := &mcpHandler{cfg: cfg}
	rpc := a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(nil, a2asrv.WithCallInterceptors(a2aEvidenceSkill{deps: h})))
	api.Post("/a2a", h.a2aEvidenceRPC(rpc))
	return nil
}

type a2aEvidenceScopeKey struct{}

type a2aEvidenceScope struct {
	tx     *sql.Tx
	policy accesspkg.SQLPolicy
}

func (h *mcpHandler) a2aEvidenceRPC(rpc stdhttp.Handler) fiber.Handler {
	return func(c *fiber.Ctx) error {
		c.Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(c.UserContext(), 10*time.Second)
		defer cancel()
		ctx = searchEgressContext(c, h.cfg, ctx)
		actor := h.MetadataActor(ctx)
		credential := actor.Credential
		if bearerToken(c.Get("Authorization")) == "" || actor.UserID == "" ||
			(credential.Kind != "jwt" && credential.Kind != "external") {
			c.Set("WWW-Authenticate", "Bearer")
			return c.SendStatus(fiber.StatusUnauthorized)
		}
		if len(c.BodyRaw()) > 16<<10 {
			return c.SendStatus(fiber.StatusRequestEntityTooLarge)
		}
		mediaType, _, err := mime.ParseMediaType(c.Get("Content-Type"))
		if err != nil || mediaType != "application/json" || c.Get("Content-Encoding") != "" {
			return c.SendStatus(fiber.StatusUnsupportedMediaType)
		}
		ctx, cancelExpiry := context.WithDeadline(ctx, time.Unix(credential.ExpiresAt, 0))
		defer cancelExpiry()
		deadline, _ := ctx.Deadline()
		policy := accesspkg.SQLPolicy{DB: h.cfg.DB, Q: Q, QA: QArgs}
		sqlite := GetDBProvider() == DBSQLite
		tx, locked, release, err := policy.BeginTransferFenceTx(ctx, sqlite)
		if err != nil {
			return c.SendStatus(fiber.StatusServiceUnavailable)
		}
		handedOff := false
		defer func() {
			if !handedOff {
				release()
			}
		}()
		if !sqlite {
			if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ"); err != nil {
				return c.SendStatus(fiber.StatusServiceUnavailable)
			}
		}
		if err := locked.RecheckCredential(ctx, actor.UserID, credential.Kind, credential.KeyID,
			actor.APIKeyPermissions, credential.SessionID, credential.Epoch, credential.IssuedAt, credential.ExpiresAt); err != nil {
			c.Set("WWW-Authenticate", "Bearer")
			return c.SendStatus(fiber.StatusUnauthorized)
		}
		if actor.TenantID != "" {
			member, err := locked.IsTenantMember(ctx, actor.UserID, actor.TenantID)
			if err != nil || !member {
				return c.SendStatus(fiber.StatusForbidden)
			}
		}
		ctx = context.WithValue(ctx, a2aEvidenceScopeKey{}, a2aEvidenceScope{tx: tx, policy: locked})
		if err := adaptor.HTTPHandler(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
			rpc.ServeHTTP(w, r.WithContext(ctx))
		}))(c); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return c.Status(fiber.StatusServiceUnavailable).Send(nil)
		}
		transferCtx, cancelTransfer := context.WithDeadline(context.WithoutCancel(ctx), deadline)
		handedOff = true
		if err := sendFencedResponse(c, transferCtx, func() { release(); cancelTransfer() }); err != nil {
			c.Response().ResetBody()
			return err
		}
		return nil
	}
}

type a2aEvidenceSkill struct {
	a2asrv.PassthroughCallInterceptor
	deps mcp.Deps
}

func (s a2aEvidenceSkill) Before(ctx context.Context, call *a2asrv.CallContext, req *a2asrv.Request) (context.Context, any, error) {
	if call.Method() != "SendMessage" {
		return ctx, nil, a2a.ErrUnsupportedOperation
	}
	send, ok := req.Payload.(*a2a.SendMessageRequest)
	if !ok || send.Tenant != "" || send.Message == nil {
		return ctx, nil, a2a.ErrInvalidParams
	}
	msg := send.Message
	if msg.Role != a2a.MessageRoleUser || msg.ID == "" || msg.TaskID != "" ||
		msg.ContextID != "" || len(msg.ReferenceTasks) != 0 || len(msg.Parts) != 1 || msg.Parts[0] == nil {
		return ctx, nil, a2a.ErrInvalidParams
	}
	data, ok := msg.Parts[0].Data().(map[string]any)
	taskID, idOK := data["task_id"].(string)
	id, err := uuid.Parse(taskID)
	if !ok || !idOK || len(data) != 1 || err != nil || id.String() != taskID {
		return ctx, nil, a2a.NewError(a2a.ErrInvalidParams, "expected one data part with task_id as a canonical UUID")
	}
	scope, ok := ctx.Value(a2aEvidenceScopeKey{}).(a2aEvidenceScope)
	if !ok {
		return ctx, nil, a2a.ErrUnauthenticated
	}
	report, err := mcp.ReadOwnedTaskEvidence(ctx, s.deps, scope.tx, scope.policy, taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return ctx, nil, a2a.ErrTaskNotFound
	}
	if err != nil {
		return ctx, nil, a2a.ErrInternalError
	}
	response := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewDataPart(report))
	response.ContextID = uuid.NewString()
	return ctx, response, nil
}
