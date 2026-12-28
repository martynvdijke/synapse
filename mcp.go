package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"synapse/internal/db"
	"synapse/internal/kuma"
	"synapse/internal/npm"
	synclib "synapse/internal/sync"
)

const (
	mcpServerName       = "synapse"
	mcpServerVersion    = "1.0.0"
	mcpLegacyProtocol   = "2025-11-25"
	mcpMaxRequestBody   = 4 << 20
	mcpDefaultListLimit = 100
	mcpMaxListLimit     = 500
	// mcpTokenEnvVar is an optional deployment-wide read-only bearer secret.
	// When non-empty, requests whose bearer matches it (compared in constant
	// time via SHA-256 digests) authenticate against the first admin user.
	mcpTokenEnvVar = "SYNAPSE_MCP_TOKEN"
)

// rpcRequest is one JSON-RPC 2.0 request or notification.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var rpcNullID = json.RawMessage("null")

// registerMCPRoute wires the read-only MCP endpoint outside the browser
// session/OIDC/CSRF middleware chain. It is bearer-token only and is
// registered with Any so non-POST methods reach the handler and can answer
// 405 with Allow: POST (as the Streamable HTTP spec permits).
func (app *App) registerMCPRoute(r *gin.Engine) {
	r.Any("/api/mcp", app.mcpAuthMiddleware(), app.MCPHandle)
}

func mcpAbortUnauthorized(c *gin.Context) {
	c.Header("WWW-Authenticate", "Bearer")
	c.AbortWithStatusJSON(http.StatusUnauthorized, rpcResponse{
		JSONRPC: "2.0",
		ID:      rpcNullID,
		Error:   &rpcError{Code: -32001, Message: "unauthorized"},
	})
}

// mcpAuthMiddleware accepts only a valid active API token (matched by hash,
// owned by an existing admin user) or, when SYNAPSE_MCP_TOKEN is non-empty,
// that deployment secret compared in constant time. Cookies, OIDC sessions
// and redirects are never consulted for /api/mcp.
func (app *App) mcpAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		deny := func() {
			if c.Request.Method == http.MethodPost {
				app.recordAudit(c, auditParams{
					Action:     "mcp.auth.denied",
					EntityType: "route",
					EntityID:   "/api/mcp",
					Summary:    "unauthenticated MCP request rejected",
					Metadata:   map[string]any{"route": "/api/mcp"},
					Outcome:    "denied",
					HTTPStatus: http.StatusUnauthorized,
					Actor:      &auditActor{ActorType: "anonymous", AuthMethod: "bearer"},
				})
			}
			mcpAbortUnauthorized(c)
		}
		header := c.GetHeader("Authorization")
		secret := ""
		if strings.HasPrefix(header, "Bearer ") {
			secret = strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
		}
		if secret == "" {
			deny()
			return
		}

		if app.database != nil {
			if token, err := app.database.GetAPITokenByHash(db.HashToken(secret)); err == nil && token != nil &&
				token.RevokedAt == nil && (token.ExpiresAt == nil || time.Now().Before(*token.ExpiresAt)) {
				if owner, oerr := app.database.GetAdminUserByID(token.OwnerID); oerr == nil && owner != nil {
					c.Set("user_id", token.OwnerID)
					c.Set("api_token_id", token.ID)
					c.Set("api_token_owner_id", token.OwnerID)
					c.Set("mcp_auth", "api_token")
					c.Set("auth_method", "api_token")
					_ = app.database.TouchAPIToken(token.ID)
					c.Next()
					return
				}
			}
		}

		if envToken := strings.TrimSpace(os.Getenv(mcpTokenEnvVar)); envToken != "" {
			want := db.HashToken(envToken)
			got := db.HashToken(secret)
			if subtle.ConstantTimeCompare([]byte(want), []byte(got)) == 1 {
				var userID int64
				if app.database != nil {
					if u, err := app.database.GetFirstAdminUser(); err == nil && u != nil {
						userID = u.ID
					}
				}
				c.Set("user_id", userID)
				c.Set("mcp_auth", "env_token")
				c.Set("auth_method", "bearer")
				setAuditActorSnapshot(c, auditActor{ActorType: "system", ActorUsername: "synapse_mcp_token", ActorRole: "admin", AuthMethod: "bearer"})
				c.Next()
				return
			}
		}

		deny()
	}
}

// MCPHandle is the HTTP entry point for POST /api/mcp. It implements the
// JSON-RPC 2.0 messages used by MCP Streamable HTTP: POST carries requests
// and notifications; other methods receive 405 with Allow: POST.
func (app *App) MCPHandle(c *gin.Context) {
	if c.Request.Method != http.MethodPost {
		c.Header("Allow", "POST")
		c.JSON(http.StatusMethodNotAllowed, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32600, Message: "method not allowed; use POST"},
		})
		return
	}

	userID := c.GetInt64("user_id")
	if c.GetString("mcp_auth") == "" && userID == 0 {
		mcpAbortUnauthorized(c)
		return
	}

	if c.Request.Body == nil {
		c.JSON(http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32700, Message: "parse error"},
		})
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, mcpMaxRequestBody+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32700, Message: "failed to read request body"},
		})
		return
	}
	if len(body) > mcpMaxRequestBody {
		c.JSON(http.StatusRequestEntityTooLarge, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32600, Message: "request body too large"},
		})
		return
	}

	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "[") {
		c.JSON(http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32600, Message: "JSON-RPC batch requests are not supported"},
		})
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		c.JSON(http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32700, Message: "parse error"},
		})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		id := req.ID
		if len(id) == 0 {
			id = rpcNullID
		}
		c.JSON(http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: -32600, Message: "invalid JSON-RPC request"},
		})
		return
	}

	// JSON-RPC notifications have no id and expect no response body.
	if len(req.ID) == 0 {
		c.Status(http.StatusAccepted)
		c.Writer.WriteHeaderNow()
		return
	}

	c.Header("MCP-Protocol-Version", mcpNegotiateProtocol(req))
	c.Header("Cache-Control", "no-store")

	result, rpcErr := app.mcpDispatch(c.Request.Context(), userID, req)
	if req.Method == "tools/call" {
		app.auditMCPToolCall(c, req, result, rpcErr)
	}
	if rpcErr != nil {
		c.JSON(http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: rpcErr})
		return
	}
	c.JSON(http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
}

// mcpWriteTool reports whether a tool mutates server state and therefore must
// produce an audit record.
func mcpWriteTool(name string) bool {
	switch name {
	case "create_alert_rule", "update_alert_rule", "delete_alert_rule",
		"ack_incident", "resolve_incident", "resolve_authelia_alert",
		"update_notification_preferences":
		return true
	default:
		return false
	}
}

// auditMCPToolCall records every write-tool invocation (success or failure)
// with allow-listed argument metadata (sanitized by recordAudit).
func (app *App) auditMCPToolCall(c *gin.Context, req rpcRequest, result any, rpcErr *rpcError) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || !mcpWriteTool(params.Name) {
		return
	}
	args := map[string]any{}
	if len(params.Arguments) > 0 {
		_ = json.Unmarshal(params.Arguments, &args)
	}

	entityType := "mcp"
	switch params.Name {
	case "create_alert_rule", "update_alert_rule", "delete_alert_rule":
		entityType = "alert_rule"
	case "ack_incident", "resolve_incident":
		entityType = "incident"
	case "resolve_authelia_alert":
		entityType = "authelia_alert"
	case "update_notification_preferences":
		entityType = "notification_preferences"
	}
	entityID := ""
	if v, ok := args["id"]; ok {
		entityID = fmt.Sprint(v)
	}
	if entityType == "notification_preferences" {
		userID := c.GetInt64("user_id")
		if userID != 0 {
			entityID = strconv.FormatInt(userID, 10)
		}
	}

	outcome := "success"
	failureReason := ""
	if rpcErr != nil {
		outcome = "failure"
		failureReason = rpcErr.Message
	} else if m, ok := result.(map[string]any); ok {
		if isErr, _ := m["isError"].(bool); isErr {
			outcome = "failure"
			failureReason = "tool_error"
		}
	}

	metadata := map[string]any{"tool": params.Name}
	for k, v := range args {
		metadata[k] = v
	}
	if failureReason != "" {
		metadata["reason"] = failureReason
	}

	actor := app.resolveAuditActor(c)
	summary := fmt.Sprintf("%s invoked MCP tool %s", auditActorLabel(actor), params.Name)
	if v, ok := args["name"]; ok && fmt.Sprint(v) != "" {
		summary += fmt.Sprintf(" (%s)", fmt.Sprint(v))
	} else if entityID != "" {
		summary += " (#" + entityID + ")"
	}
	if outcome != "success" {
		summary += " — failed"
	}
	app.recordAudit(c, auditParams{
		Action:     "mcp." + params.Name,
		EntityType: entityType,
		EntityID:   entityID,
		Summary:    summary,
		Metadata:   metadata,
		Outcome:    outcome,
		HTTPStatus: http.StatusOK,
	})
}

var mcpSupportedLegacyProtocols = []string{
	"2024-11-05",
	"2025-03-26",
	"2025-06-18",
	"2025-11-25",
}

func mcpSupportedProtocol(version string) bool {
	for _, v := range mcpSupportedLegacyProtocols {
		if version == v {
			return true
		}
	}
	return false
}

func mcpNegotiateProtocol(req rpcRequest) string {
	if req.Method == "initialize" && len(req.Params) > 0 {
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &params) == nil && mcpSupportedProtocol(params.ProtocolVersion) {
			return params.ProtocolVersion
		}
	}
	return mcpLegacyProtocol
}

func (app *App) mcpDispatch(ctx context.Context, userID int64, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		version := mcpLegacyProtocol
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &params) == nil && mcpSupportedProtocol(params.ProtocolVersion) {
			version = params.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    mcpServerName,
				"version": mcpServerVersion,
			},
			"instructions": "Access this Synapse deployment: Uptime Kuma monitors and stats, Docker compose services, sync history, Docker events, alert rules and incidents, Authelia alerts, NPM proxy hosts and service links. Read tools: list_monitors, get_monitor, list_services, list_sync_runs, list_docker_events, list_incidents, list_authelia_alerts, list_npm_proxy_hosts and list_service_links. Safe write tools: create_alert_rule, update_alert_rule, delete_alert_rule, ack_incident, resolve_incident, resolve_authelia_alert and update_notification_preferences (owner-scoped).",
		}, nil

	case "ping":
		return map[string]any{}, nil

	case "tools/list":
		return map[string]any{"tools": mcpToolDefinitions()}, nil

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			return nil, &rpcError{Code: -32602, Message: "tools/call requires a tool name"}
		}
		if !mcpToolExists(params.Name) {
			return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", params.Name)}
		}
		result, err := app.callMCPTool(ctx, userID, params.Name, params.Arguments)
		if err != nil {
			return mcpToolErrorResult(err.Error()), nil
		}
		return mcpToolResult(result), nil

	case "notifications/initialized", "notifications/cancelled":
		return map[string]any{}, nil

	default:
		if strings.HasPrefix(req.Method, "notifications/") {
			return map[string]any{}, nil
		}
		return nil, &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)}
	}
}

func mcpToolErrorResult(message string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": message}},
		"isError": true,
	}
}

func mcpToolResult(v any) map[string]any {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcpToolErrorResult("failed to encode tool result")
	}
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(b)}},
		"structuredContent": v,
	}
}

func mcpInputSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func mcpLimitSchema() map[string]any {
	return map[string]any{
		"type":        "integer",
		"minimum":     1,
		"maximum":     mcpMaxListLimit,
		"description": "Maximum number of items to return (default 100, max 500).",
	}
}

func mcpToolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "list_monitors",
			"description": "List Uptime Kuma monitors tracked in Synapse with their live status from the dashboard snapshot when available. Supports filtering by instance, service, type, text and status; returns per-status summary counts.",
			"inputSchema": mcpInputSchema(map[string]any{
				"instance_id": map[string]any{"type": "integer", "minimum": 1, "description": "Filter by Kuma instance ID."},
				"service":     map[string]any{"type": "string", "description": "Case-insensitive substring filter on the linked compose service name."},
				"type":        map[string]any{"type": "string", "description": "Monitor type (for example http, tcp, docker)."},
				"q":           map[string]any{"type": "string", "description": "Case-insensitive text search on monitor name, URL, service and container."},
				"status": map[string]any{
					"type":        "string",
					"enum":        []string{"up", "down", "pending", "maintenance", "unknown", "all"},
					"description": "Filter by current monitor status.",
				},
				"limit": mcpLimitSchema(),
			}),
		},
		{
			"name":        "get_monitor",
			"description": "Get one tracked monitor by id, kuma_id (+ instance_id) or name. Set include_stats to also fetch live uptime, ping and status from its Uptime Kuma instance.",
			"inputSchema": mcpInputSchema(map[string]any{
				"id":            map[string]any{"type": "integer", "minimum": 1, "description": "Synapse monitor record ID."},
				"kuma_id":       map[string]any{"type": "integer", "minimum": 1, "description": "Uptime Kuma monitor ID (pair with instance_id when ambiguous)."},
				"instance_id":   map[string]any{"type": "integer", "minimum": 1, "description": "Kuma instance ID."},
				"name":          map[string]any{"type": "string", "description": "Exact monitor name (case-insensitive)."},
				"include_stats": map[string]any{"type": "boolean", "description": "Fetch live stats from the monitor's Kuma instance (default false)."},
			}),
		},
		{
			"name":        "list_services",
			"description": "List Docker compose services with monitor linkage, ports, image and live container state. Environment variables, labels, volumes and commands are intentionally omitted.",
			"inputSchema": mcpInputSchema(map[string]any{
				"q":       map[string]any{"type": "string", "description": "Case-insensitive text search on service name, container, image and URL."},
				"in_kuma": map[string]any{"type": "boolean", "description": "When true only services with a Kuma monitor; when false only unmonitored services."},
				"type":    map[string]any{"type": "string", "description": "Filter by monitor type for the service."},
				"limit":   mcpLimitSchema(),
			}),
		},
		{
			"name":        "list_sync_runs",
			"description": "List recent sync and reconcile runs (newest first) with totals, added/updated/skipped/failed counts and timing. Filter by source or status.",
			"inputSchema": mcpInputSchema(map[string]any{
				"source": map[string]any{"type": "string", "enum": []string{"docker", "npm", "reconcile", "all"}, "description": "Filter by run source."},
				"status": map[string]any{"type": "string", "enum": []string{"pending", "completed", "completed_with_errors", "failed", "all"}, "description": "Filter by run status."},
				"limit":  mcpLimitSchema(),
			}),
		},
		{
			"name":        "list_docker_events",
			"description": "List persisted Docker events (newest first), optionally filtered by type, action, container and look-back window. Raw payloads are omitted.",
			"inputSchema": mcpInputSchema(map[string]any{
				"type":      map[string]any{"type": "string", "description": "Event type (for example container, image)."},
				"action":    map[string]any{"type": "string", "description": "Event action (for example start, die, health_status)."},
				"container": map[string]any{"type": "string", "description": "Filter on container name or actor ID (substring)."},
				"since":     map[string]any{"type": "string", "description": "RFC3339 timestamp or relative window like 1h, 24h or 7d; omit or 'all' for no lower bound."},
				"limit":     mcpLimitSchema(),
			}),
		},
		{
			"name":        "list_incidents",
			"description": "List alert-rule incidents (newest first) with rule name, subject, status and message. Filter by status and limit; includes the count of open incidents.",
			"inputSchema": mcpInputSchema(map[string]any{
				"status": map[string]any{"type": "string", "enum": []string{"open", "acknowledged", "resolved", "all"}, "description": "Filter by incident status."},
				"limit":  mcpLimitSchema(),
			}),
		},
		{
			"name":        "list_authelia_alerts",
			"description": "List Authelia alerts (newest first), optionally filtered by instance and status.",
			"inputSchema": mcpInputSchema(map[string]any{
				"instance_id": map[string]any{"type": "integer", "minimum": 1, "description": "Filter by Authelia instance ID."},
				"status":      map[string]any{"type": "string", "enum": []string{"open", "resolved", "all"}, "description": "Filter by alert status."},
				"limit":       mcpLimitSchema(),
			}),
		},
		{
			"name":        "list_npm_proxy_hosts",
			"description": "List Nginx Proxy Manager proxy hosts across enabled instances (or one instance) with domains, forwarding target, TLS/HSTS/HTTP2 flags and access list. Advanced config and metadata are omitted.",
			"inputSchema": mcpInputSchema(map[string]any{
				"instance_id": map[string]any{"type": "integer", "minimum": 1, "description": "Only list hosts from this NPM instance ID."},
				"q":           map[string]any{"type": "string", "description": "Case-insensitive text search on domain names and forward host."},
				"enabled":     map[string]any{"type": "boolean", "description": "Filter by whether the proxy host is enabled."},
				"limit":       mcpLimitSchema(),
			}),
		},
		{
			"name":        "list_service_links",
			"description": "List persisted service links between compose services, NPM proxy hosts and Uptime Kuma monitors. Cached integration detail snapshots are omitted.",
			"inputSchema": mcpInputSchema(map[string]any{
				"service": map[string]any{"type": "string", "description": "Case-insensitive substring filter on the compose service name."},
				"limit":   mcpLimitSchema(),
			}),
		},
		{
			"name":        "create_alert_rule",
			"description": "Create an alert rule after validation and name-uniqueness checks. Threshold accepts a duration string (for example 10m) or a number of seconds; duration-based rule types require a positive threshold and a subject where applicable.",
			"inputSchema": mcpInputSchema(map[string]any{
				"name":              map[string]any{"type": "string", "description": "Unique rule name."},
				"type":              map[string]any{"type": "string", "enum": []string{db.AlertTypeMonitorDownFor, db.AlertTypeContainerDown, db.AlertTypeSyncStale, db.AlertTypeReconcileDrift}, "description": "Alert rule type."},
				"subject":           map[string]any{"type": "string", "description": "Monitored subject (monitor or container name, docker/npm sync source, or empty for global rules)."},
				"threshold":         map[string]any{"type": []string{"string", "number"}, "description": "Threshold as a positive duration string (for example 10m) or seconds."},
				"threshold_seconds": map[string]any{"type": "integer", "minimum": 1, "description": "Threshold in seconds."},
				"enabled":           map[string]any{"type": "boolean", "description": "Whether the rule is enabled (default true)."},
			}, "name", "type"),
		},
		{
			"name":        "update_alert_rule",
			"description": "Apply partial changes to an existing alert rule after the same validation and name-uniqueness checks as creation.",
			"inputSchema": mcpInputSchema(map[string]any{
				"id":                map[string]any{"type": "integer", "minimum": 1, "description": "Alert rule ID."},
				"name":              map[string]any{"type": "string", "description": "New unique rule name."},
				"type":              map[string]any{"type": "string", "enum": []string{db.AlertTypeMonitorDownFor, db.AlertTypeContainerDown, db.AlertTypeSyncStale, db.AlertTypeReconcileDrift}, "description": "Alert rule type."},
				"subject":           map[string]any{"type": "string", "description": "Monitored subject."},
				"threshold":         map[string]any{"type": []string{"string", "number"}, "description": "Threshold as a positive duration string or seconds."},
				"threshold_seconds": map[string]any{"type": "integer", "minimum": 1, "description": "Threshold in seconds."},
				"enabled":           map[string]any{"type": "boolean", "description": "Whether the rule is enabled."},
			}, "id"),
		},
		{
			"name":        "delete_alert_rule",
			"description": "Delete an alert rule by ID. Its incidents cascade; the response confirms the deleted rule ID.",
			"inputSchema": mcpInputSchema(map[string]any{
				"id": map[string]any{"type": "integer", "minimum": 1, "description": "Alert rule ID."},
			}, "id"),
		},
		{
			"name":        "ack_incident",
			"description": "Acknowledge an open alert incident. Only open incidents can be acknowledged.",
			"inputSchema": mcpInputSchema(map[string]any{
				"id": map[string]any{"type": "integer", "minimum": 1, "description": "Alert incident ID."},
			}, "id"),
		},
		{
			"name":        "resolve_incident",
			"description": "Manually resolve an unresolved (open or acknowledged) alert incident.",
			"inputSchema": mcpInputSchema(map[string]any{
				"id": map[string]any{"type": "integer", "minimum": 1, "description": "Alert incident ID."},
			}, "id"),
		},
		{
			"name":        "resolve_authelia_alert",
			"description": "Mark an Authelia alert as resolved by ID.",
			"inputSchema": mcpInputSchema(map[string]any{
				"id": map[string]any{"type": "integer", "minimum": 1, "description": "Authelia alert ID."},
			}, "id"),
		},
		{
			"name":        "update_notification_preferences",
			"description": "Update the authenticated caller's own push notification preferences. Omitted fields keep their current values.",
			"inputSchema": mcpInputSchema(map[string]any{
				"enabled":  map[string]any{"type": "boolean", "description": "Master push notification toggle."},
				"web_push": map[string]any{"type": "boolean", "description": "Web Push toggle."},
				"fcm":      map[string]any{"type": "boolean", "description": "FCM toggle."},
				"new_item": map[string]any{"type": "boolean", "description": "New-item notifications toggle."},
			}),
		},
	}
}

func mcpToolExists(name string) bool {
	for _, t := range mcpToolDefinitions() {
		if t["name"] == name {
			return true
		}
	}
	return false
}

func decodeMCPArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %v", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("invalid tool arguments: unexpected trailing data")
	}
	return nil
}

func clampMCPLimit(limit int) int {
	if limit <= 0 {
		return mcpDefaultListLimit
	}
	if limit > mcpMaxListLimit {
		return mcpMaxListLimit
	}
	return limit
}

func mcpTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func mcpTimePtr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return mcpTime(*t)
}

func (app *App) callMCPTool(ctx context.Context, userID int64, name string, rawArgs json.RawMessage) (any, error) {
	switch name {
	case "list_monitors":
		return app.mcpToolListMonitors(ctx, userID, rawArgs)
	case "get_monitor":
		return app.mcpToolGetMonitor(ctx, userID, rawArgs)
	case "list_services":
		return app.mcpToolListServices(ctx, userID, rawArgs)
	case "list_sync_runs":
		return app.mcpToolListSyncRuns(ctx, userID, rawArgs)
	case "list_docker_events":
		return app.mcpToolListDockerEvents(ctx, userID, rawArgs)
	case "list_incidents":
		return app.mcpToolListIncidents(ctx, userID, rawArgs)
	case "list_authelia_alerts":
		return app.mcpToolListAutheliaAlerts(ctx, userID, rawArgs)
	case "list_npm_proxy_hosts":
		return app.mcpToolListNPMProxyHosts(ctx, userID, rawArgs)
	case "list_service_links":
		return app.mcpToolListServiceLinks(ctx, userID, rawArgs)
	case "create_alert_rule":
		return app.mcpToolCreateAlertRule(ctx, userID, rawArgs)
	case "update_alert_rule":
		return app.mcpToolUpdateAlertRule(ctx, userID, rawArgs)
	case "delete_alert_rule":
		return app.mcpToolDeleteAlertRule(ctx, userID, rawArgs)
	case "ack_incident":
		return app.mcpToolAckIncident(ctx, userID, rawArgs)
	case "resolve_incident":
		return app.mcpToolResolveIncident(ctx, userID, rawArgs)
	case "resolve_authelia_alert":
		return app.mcpToolResolveAutheliaAlert(ctx, userID, rawArgs)
	case "update_notification_preferences":
		return app.mcpToolUpdateNotificationPreferences(ctx, userID, rawArgs)
	default:
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
}

// ---------------------------------------------------------------------------
// monitors
// ---------------------------------------------------------------------------

type mcpMonitorRecord struct {
	ID              int64   `json:"id"`
	Name            string  `json:"name"`
	ServiceName     string  `json:"service_name,omitempty"`
	MonitorType     string  `json:"type"`
	URL             string  `json:"url,omitempty"`
	DockerContainer string  `json:"docker_container,omitempty"`
	KumaID          int     `json:"kuma_id"`
	InstanceID      int     `json:"instance_id"`
	InstanceName    string  `json:"instance_name,omitempty"`
	Status          string  `json:"status"`
	StatusKnown     bool    `json:"status_known"`
	Uptime24h       float64 `json:"uptime_24h,omitempty"`
	Uptime7d        float64 `json:"uptime_7d,omitempty"`
	Uptime1y        float64 `json:"uptime_1y,omitempty"`
	AvgPing         float64 `json:"avg_ping,omitempty"`
	LastMsg         string  `json:"last_msg,omitempty"`
	CreatedAt       string  `json:"created_at"`
}

type mcpMonitorSummary struct {
	Total       int `json:"total"`
	Up          int `json:"up"`
	Down        int `json:"down"`
	Pending     int `json:"pending"`
	Maintenance int `json:"maintenance"`
	Unknown     int `json:"unknown"`
}

func mcpKumaStatus(status int) string {
	switch status {
	case 0:
		return "down"
	case 1:
		return "up"
	case 2:
		return "pending"
	case 3:
		return "maintenance"
	default:
		return "unknown"
	}
}

func (app *App) mcpKumaInstanceNames() map[int]string {
	names := make(map[int]string)
	if app.database == nil {
		return names
	}
	instances, err := app.database.GetKumaInstances()
	if err != nil {
		return names
	}
	for _, inst := range instances {
		names[int(inst.ID)] = inst.Name
	}
	return names
}

func (app *App) mcpLiveMonitorMap() map[[2]int]KumaMonitorSummary {
	snap := app.getSnapshot()
	if snap == nil || len(snap.Monitors) == 0 {
		return nil
	}
	out := make(map[[2]int]KumaMonitorSummary, len(snap.Monitors))
	for _, km := range snap.Monitors {
		out[[2]int{km.InstanceID, km.ID}] = km
	}
	return out
}

func (app *App) mcpMonitorRecord(m db.Monitor, instNames map[int]string, live map[[2]int]KumaMonitorSummary) mcpMonitorRecord {
	rec := mcpMonitorRecord{
		ID:              m.ID,
		Name:            m.Name,
		ServiceName:     m.ServiceName,
		MonitorType:     m.MonitorType,
		URL:             m.URL,
		DockerContainer: m.DockerContainer,
		KumaID:          m.KumaID,
		InstanceID:      m.KumaInstanceID,
		InstanceName:    instNames[m.KumaInstanceID],
		Status:          "unknown",
		CreatedAt:       mcpTime(m.CreatedAt),
	}
	if m.KumaID != 0 {
		if km, ok := live[[2]int{m.KumaInstanceID, m.KumaID}]; ok {
			rec.StatusKnown = true
			rec.Status = mcpKumaStatus(km.Status)
			rec.Uptime24h = km.Uptime24h
			rec.Uptime7d = km.Uptime7d
			rec.Uptime1y = km.Uptime1y
			rec.AvgPing = km.AvgPing
			rec.LastMsg = km.LastMsg
		}
	}
	return rec
}

func mcpMonitorMatchesQuery(m db.Monitor, q string) bool {
	for _, field := range []string{m.Name, m.URL, m.ServiceName, m.DockerContainer, m.MonitorType} {
		if strings.Contains(strings.ToLower(field), q) {
			return true
		}
	}
	return false
}

func (app *App) mcpToolListMonitors(_ context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		InstanceID int    `json:"instance_id"`
		Service    string `json:"service"`
		Type       string `json:"type"`
		Q          string `json:"q"`
		Status     string `json:"status"`
		Limit      int    `json:"limit"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.InstanceID < 0 {
		return nil, fmt.Errorf("instance_id must not be negative")
	}
	statusFilter := strings.ToLower(strings.TrimSpace(args.Status))
	switch statusFilter {
	case "", "all", "up", "down", "pending", "maintenance", "unknown":
	default:
		return nil, fmt.Errorf("status must be up, down, pending, maintenance, unknown, or all")
	}

	monitors, err := app.database.GetMonitors()
	if err != nil {
		log.Printf("mcp: list_monitors: %v", err)
		return nil, fmt.Errorf("failed to query monitors")
	}
	instNames := app.mcpKumaInstanceNames()
	live := app.mcpLiveMonitorMap()
	serviceFilter := strings.ToLower(strings.TrimSpace(args.Service))
	typeFilter := strings.ToLower(strings.TrimSpace(args.Type))
	q := strings.ToLower(strings.TrimSpace(args.Q))

	matched := make([]mcpMonitorRecord, 0, len(monitors))
	var summary mcpMonitorSummary
	for _, m := range monitors {
		if args.InstanceID > 0 && m.KumaInstanceID != args.InstanceID {
			continue
		}
		if serviceFilter != "" && !strings.Contains(strings.ToLower(m.ServiceName), serviceFilter) {
			continue
		}
		if typeFilter != "" && strings.ToLower(m.MonitorType) != typeFilter {
			continue
		}
		if q != "" && !mcpMonitorMatchesQuery(m, q) {
			continue
		}
		rec := app.mcpMonitorRecord(m, instNames, live)
		if statusFilter != "" && statusFilter != "all" {
			if statusFilter == "unknown" {
				if rec.StatusKnown {
					continue
				}
			} else if !rec.StatusKnown || rec.Status != statusFilter {
				continue
			}
		}
		matched = append(matched, rec)
		summary.Total++
		switch {
		case !rec.StatusKnown:
			summary.Unknown++
		case rec.Status == "up":
			summary.Up++
		case rec.Status == "down":
			summary.Down++
		case rec.Status == "pending":
			summary.Pending++
		case rec.Status == "maintenance":
			summary.Maintenance++
		default:
			summary.Unknown++
		}
	}

	total := len(matched)
	limit := clampMCPLimit(args.Limit)
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return map[string]any{
		"monitors":      matched,
		"count":         len(matched),
		"total_matched": total,
		"summary":       summary,
	}, nil
}

func (app *App) mcpToolGetMonitor(ctx context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		ID           int64  `json:"id"`
		KumaID       int    `json:"kuma_id"`
		InstanceID   int    `json:"instance_id"`
		Name         string `json:"name"`
		IncludeStats bool   `json:"include_stats"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.ID < 0 || args.KumaID < 0 || args.InstanceID < 0 {
		return nil, fmt.Errorf("id, kuma_id, and instance_id must not be negative")
	}
	if args.ID == 0 && args.KumaID == 0 && strings.TrimSpace(args.Name) == "" {
		return nil, fmt.Errorf("provide id, kuma_id, or name")
	}

	monitors, err := app.database.GetMonitors()
	if err != nil {
		log.Printf("mcp: get_monitor: %v", err)
		return nil, fmt.Errorf("failed to query monitors")
	}
	var matches []db.Monitor
	switch {
	case args.ID > 0:
		for _, m := range monitors {
			if m.ID == args.ID {
				matches = append(matches, m)
			}
		}
	case args.KumaID > 0:
		for _, m := range monitors {
			if m.KumaID != args.KumaID {
				continue
			}
			if args.InstanceID > 0 && m.KumaInstanceID != args.InstanceID {
				continue
			}
			matches = append(matches, m)
		}
		if len(matches) > 1 && args.InstanceID == 0 {
			return nil, fmt.Errorf("multiple monitors share kuma_id %d; provide instance_id", args.KumaID)
		}
	default:
		name := strings.TrimSpace(args.Name)
		for _, m := range monitors {
			if strings.EqualFold(m.Name, name) {
				matches = append(matches, m)
			}
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("multiple monitors named %q; provide id", name)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("monitor not found")
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("multiple monitors matched; provide id")
	}

	m := matches[0]
	rec := app.mcpMonitorRecord(m, app.mcpKumaInstanceNames(), app.mcpLiveMonitorMap())
	out := map[string]any{"monitor": rec}

	if args.IncludeStats {
		kumaID := m.KumaID
		instanceID := m.KumaInstanceID
		if args.KumaID > 0 {
			kumaID = args.KumaID
		}
		if args.InstanceID > 0 {
			instanceID = args.InstanceID
		}
		if kumaID <= 0 {
			return nil, fmt.Errorf("monitor has no kuma_id; stats unavailable")
		}
		if instanceID <= 0 {
			return nil, fmt.Errorf("monitor has no instance_id; pass instance_id with include_stats")
		}
		if app.kumaRegistry == nil {
			return nil, fmt.Errorf("kuma registry unavailable")
		}
		client, err := app.kumaRegistry.Get(instanceID)
		if err != nil {
			return nil, fmt.Errorf("monitor stats unavailable: %v", err)
		}
		stats, err := kuma.GetMonitorStats(client, kumaID)
		if err != nil {
			return nil, fmt.Errorf("monitor stats unavailable: %v", err)
		}
		out["stats"] = stats
	}
	_ = ctx
	return out, nil
}

// ---------------------------------------------------------------------------
// services
// ---------------------------------------------------------------------------

type mcpService struct {
	Name            string   `json:"name"`
	ContainerName   string   `json:"container_name,omitempty"`
	Type            string   `json:"type,omitempty"`
	URL             string   `json:"url,omitempty"`
	InKuma          bool     `json:"in_kuma"`
	KumaID          int      `json:"kuma_id,omitempty"`
	Image           string   `json:"image,omitempty"`
	Ports           []string `json:"ports,omitempty"`
	Restart         string   `json:"restart,omitempty"`
	ContainerState  string   `json:"container_state,omitempty"`
	ContainerStatus string   `json:"container_status,omitempty"`
}

// mcpLoadServices mirrors the /api/services data path but returns raw
// ServiceInfo values so the MCP layer can strip environment variables,
// labels, volumes and other fields that may carry secrets.
func (app *App) mcpLoadServices(ctx context.Context) ([]synclib.ServiceInfo, error) {
	if snap := app.getSnapshot(); snap != nil && snap.Services != nil {
		out := make([]synclib.ServiceInfo, len(snap.Services))
		copy(out, snap.Services)
		return out, nil
	}
	s := app.settings()
	readDeadline := getEnvDuration("UPSTREAM_READ_DEADLINE", 2*time.Second)
	sctx, cancel := context.WithTimeout(ctx, readDeadline)
	defer cancel()
	instances := app.kumaSnapshot(sctx)
	result, err := synclib.GetDockerServicesWithStatus(sctx, s.ComposePath, instances)
	if err != nil {
		return nil, fmt.Errorf("failed to load docker services: %v", err)
	}
	app.enrichWithContainerState(sctx, result)
	return result, nil
}

func mcpServiceMatchesQuery(s synclib.ServiceInfo, q string) bool {
	for _, field := range []string{s.Name, s.ContainerName, s.Image, s.URL} {
		if strings.Contains(strings.ToLower(field), q) {
			return true
		}
	}
	return false
}

func (app *App) mcpToolListServices(ctx context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		Q      string `json:"q"`
		InKuma *bool  `json:"in_kuma"`
		Type   string `json:"type"`
		Limit  int    `json:"limit"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	services, err := app.mcpLoadServices(ctx)
	if err != nil {
		return nil, err
	}
	q := strings.ToLower(strings.TrimSpace(args.Q))
	typeFilter := strings.ToLower(strings.TrimSpace(args.Type))
	items := make([]mcpService, 0, len(services))
	total, inKumaCount, runningCount := 0, 0, 0
	for _, s := range services {
		if args.InKuma != nil && s.InKuma != *args.InKuma {
			continue
		}
		if typeFilter != "" && strings.ToLower(s.MonitorType) != typeFilter {
			continue
		}
		if q != "" && !mcpServiceMatchesQuery(s, q) {
			continue
		}
		total++
		if s.InKuma {
			inKumaCount++
		}
		if strings.EqualFold(s.ContainerState, "running") {
			runningCount++
		}
		ports := append([]string(nil), s.Ports...)
		items = append(items, mcpService{
			Name:            s.Name,
			ContainerName:   s.ContainerName,
			Type:            s.MonitorType,
			URL:             s.URL,
			InKuma:          s.InKuma,
			KumaID:          s.KumaID,
			Image:           s.Image,
			Ports:           ports,
			Restart:         s.Restart,
			ContainerState:  s.ContainerState,
			ContainerStatus: s.ContainerStatus,
		})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	limit := clampMCPLimit(args.Limit)
	if len(items) > limit {
		items = items[:limit]
	}
	return map[string]any{
		"services":      items,
		"count":         len(items),
		"total_matched": total,
		"summary": map[string]any{
			"total":   total,
			"in_kuma": inKumaCount,
			"running": runningCount,
		},
	}, nil
}

// ---------------------------------------------------------------------------
// sync runs
// ---------------------------------------------------------------------------

func (app *App) mcpToolListSyncRuns(_ context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		Source string `json:"source"`
		Status string `json:"status"`
		Limit  int    `json:"limit"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	source := strings.ToLower(strings.TrimSpace(args.Source))
	switch source {
	case "", "all":
		source = ""
	case "docker", "npm", "reconcile":
	default:
		return nil, fmt.Errorf("source must be docker, npm, reconcile, or all")
	}
	status := strings.ToLower(strings.TrimSpace(args.Status))
	switch status {
	case "", "all":
		status = ""
	case "pending", "completed", "completed_with_errors", "failed":
	default:
		return nil, fmt.Errorf("status must be pending, completed, completed_with_errors, failed, or all")
	}

	runs, err := app.database.GetSyncRuns(mcpMaxListLimit)
	if err != nil {
		log.Printf("mcp: list_sync_runs: %v", err)
		return nil, fmt.Errorf("failed to query sync runs")
	}
	filtered := make([]db.SyncRun, 0, len(runs))
	for _, r := range runs {
		if source != "" && r.Source != source {
			continue
		}
		if status != "" && r.Status != status {
			continue
		}
		filtered = append(filtered, r)
	}
	total := len(filtered)
	limit := clampMCPLimit(args.Limit)
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return map[string]any{
		"runs":          filtered,
		"count":         len(filtered),
		"total_matched": total,
	}, nil
}

// ---------------------------------------------------------------------------
// docker events
// ---------------------------------------------------------------------------

type mcpDockerEvent struct {
	ID        int64  `json:"id"`
	EventType string `json:"event_type"`
	Action    string `json:"action"`
	ActorID   string `json:"actor_id,omitempty"`
	ActorName string `json:"actor_name,omitempty"`
	Image     string `json:"image,omitempty"`
	Status    string `json:"status,omitempty"`
	ImageOld  string `json:"image_old,omitempty"`
	ImageNew  string `json:"image_new,omitempty"`
	CreatedAt string `json:"created_at"`
}

func parseMCPSince(raw string) (*time.Time, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "all" || s == "0" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err == nil {
		return &t, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); err == nil {
		return &t, nil
	}
	var d time.Duration
	if strings.HasSuffix(s, "d") {
		n, err := strconv.ParseFloat(strings.TrimSuffix(s, "d"), 64)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid since %q: use an RFC3339 timestamp or relative duration like 24h or 7d", raw)
		}
		d = time.Duration(n * float64(24*time.Hour))
	} else {
		dd, err := time.ParseDuration(s)
		if err != nil || dd <= 0 {
			return nil, fmt.Errorf("invalid since %q: use an RFC3339 timestamp or relative duration like 24h or 7d", raw)
		}
		d = dd
	}
	t := time.Now().Add(-d)
	return &t, nil
}

func (app *App) mcpToolListDockerEvents(_ context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		Type      string `json:"type"`
		Action    string `json:"action"`
		Container string `json:"container"`
		Since     string `json:"since"`
		Limit     int    `json:"limit"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	since, err := parseMCPSince(args.Since)
	if err != nil {
		return nil, err
	}
	limit := clampMCPLimit(args.Limit)
	events, err := app.database.ListDockerEvents(db.DockerEventFilter{
		EventType: strings.TrimSpace(args.Type),
		Action:    strings.TrimSpace(args.Action),
		Container: strings.TrimSpace(args.Container),
		Since:     since,
		Limit:     limit,
	})
	if err != nil {
		log.Printf("mcp: list_docker_events: %v", err)
		return nil, fmt.Errorf("failed to query docker events")
	}
	out := make([]mcpDockerEvent, 0, len(events))
	for _, e := range events {
		out = append(out, mcpDockerEvent{
			ID:        e.ID,
			EventType: e.EventType,
			Action:    e.Action,
			ActorID:   e.ActorID,
			ActorName: e.ActorName,
			Image:     e.Image,
			Status:    e.Status,
			ImageOld:  e.ImageOld,
			ImageNew:  e.ImageNew,
			CreatedAt: mcpTime(e.CreatedAt),
		})
	}
	return map[string]any{"events": out, "count": len(out)}, nil
}

// ---------------------------------------------------------------------------
// incidents and alerts
// ---------------------------------------------------------------------------

func (app *App) mcpToolListIncidents(_ context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		Status string `json:"status"`
		Limit  int    `json:"limit"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	status := strings.ToLower(strings.TrimSpace(args.Status))
	switch status {
	case "", "all":
		status = ""
	case "open", "acknowledged", "resolved":
	default:
		return nil, fmt.Errorf("status must be open, acknowledged, resolved, or all")
	}
	limit := clampMCPLimit(args.Limit)
	incidents, err := app.database.ListIncidents(status, limit)
	if err != nil {
		log.Printf("mcp: list_incidents: %v", err)
		return nil, fmt.Errorf("failed to query incidents")
	}
	if incidents == nil {
		incidents = []db.AlertIncident{}
	}
	label := status
	if label == "" {
		label = "all"
	}
	openCount, _ := app.database.CountOpenIncidents()
	return map[string]any{
		"incidents":  incidents,
		"count":      len(incidents),
		"status":     label,
		"open_count": openCount,
	}, nil
}

func (app *App) mcpToolListAutheliaAlerts(_ context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		InstanceID int64  `json:"instance_id"`
		Status     string `json:"status"`
		Limit      int    `json:"limit"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.InstanceID < 0 {
		return nil, fmt.Errorf("instance_id must not be negative")
	}
	status := strings.ToLower(strings.TrimSpace(args.Status))
	switch status {
	case "", "all":
		status = ""
	case "open", "resolved":
	default:
		return nil, fmt.Errorf("status must be open, resolved, or all")
	}
	alerts, err := app.database.GetAutheliaAlerts(args.InstanceID)
	if err != nil {
		log.Printf("mcp: list_authelia_alerts: %v", err)
		return nil, fmt.Errorf("failed to query authelia alerts")
	}
	filtered := make([]db.AutheliaAlert, 0, len(alerts))
	for _, a := range alerts {
		if status != "" && a.Status != status {
			continue
		}
		filtered = append(filtered, a)
	}
	total := len(filtered)
	limit := clampMCPLimit(args.Limit)
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return map[string]any{
		"alerts":        filtered,
		"count":         len(filtered),
		"total_matched": total,
	}, nil
}

// ---------------------------------------------------------------------------
// NPM proxy hosts
// ---------------------------------------------------------------------------

type mcpProxyHost struct {
	ID                    int      `json:"id"`
	InstanceID            int      `json:"instance_id"`
	InstanceName          string   `json:"instance_name,omitempty"`
	DomainNames           []string `json:"domain_names"`
	ForwardScheme         string   `json:"forward_scheme,omitempty"`
	ForwardHost           string   `json:"forward_host,omitempty"`
	ForwardPort           int      `json:"forward_port,omitempty"`
	Enabled               bool     `json:"enabled"`
	SSLForced             bool     `json:"ssl_forced"`
	CertificateID         int      `json:"certificate_id,omitempty"`
	HTTP2Support          bool     `json:"http2_support"`
	HSTSEnabled           bool     `json:"hsts_enabled"`
	HSTSSubdomains        bool     `json:"hsts_subdomains"`
	BlockExploits         bool     `json:"block_exploits"`
	CachingEnabled        bool     `json:"caching_enabled"`
	AllowWebsocketUpgrade bool     `json:"allow_websocket_upgrade"`
	AccessListID          int      `json:"access_list_id,omitempty"`
}

func (app *App) mcpToolListNPMProxyHosts(ctx context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		InstanceID int    `json:"instance_id"`
		Q          string `json:"q"`
		Enabled    *bool  `json:"enabled"`
		Limit      int    `json:"limit"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.InstanceID < 0 {
		return nil, fmt.Errorf("instance_id must not be negative")
	}
	if app.npmRegistry == nil {
		return nil, fmt.Errorf("npm registry unavailable")
	}

	type hostGroup struct {
		instanceID int
		hosts      []npm.ProxyHost
	}
	var groups []hostGroup
	if args.InstanceID > 0 {
		client, err := app.npmRegistry.Get(args.InstanceID)
		if err != nil {
			return nil, fmt.Errorf("npm instance %d not found or unreachable", args.InstanceID)
		}
		hosts, err := client.GetProxyHostsFull(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch npm proxy hosts: %v", err)
		}
		groups = append(groups, hostGroup{instanceID: args.InstanceID, hosts: hosts})
	} else {
		clients, _ := app.npmRegistry.All()
		for _, ic := range clients {
			hosts, err := ic.Client.GetProxyHostsFull(ctx)
			if err != nil {
				log.Printf("mcp: npm instance %d: %v", ic.InstanceID, err)
				continue
			}
			groups = append(groups, hostGroup{instanceID: ic.InstanceID, hosts: hosts})
		}
	}

	names := make(map[int]string)
	if insts, err := app.database.GetNPMInstances(); err == nil {
		for _, inst := range insts {
			names[int(inst.ID)] = inst.Name
		}
	}

	q := strings.ToLower(strings.TrimSpace(args.Q))
	items := make([]mcpProxyHost, 0)
	total := 0
	for _, g := range groups {
		for _, h := range g.hosts {
			if args.Enabled != nil && h.Enabled != *args.Enabled {
				continue
			}
			if q != "" && !mcpProxyHostMatchesQuery(h, q) {
				continue
			}
			total++
			domains := append([]string(nil), h.DomainNames...)
			items = append(items, mcpProxyHost{
				ID:                    h.ID,
				InstanceID:            g.instanceID,
				InstanceName:          names[g.instanceID],
				DomainNames:           domains,
				ForwardScheme:         h.ForwardScheme,
				ForwardHost:           h.ForwardHost,
				ForwardPort:           h.ForwardPort,
				Enabled:               h.Enabled,
				SSLForced:             h.SSLForced,
				CertificateID:         h.CertificateID,
				HTTP2Support:          h.HTTP2Support,
				HSTSEnabled:           h.HSTSEnabled,
				HSTSSubdomains:        h.HSTSSubdomains,
				BlockExploits:         h.BlockExploits,
				CachingEnabled:        h.CachingEnabled,
				AllowWebsocketUpgrade: h.AllowWebsocketUpgrade,
				AccessListID:          h.AccessListID,
			})
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		di, dj := "", ""
		if len(items[i].DomainNames) > 0 {
			di = items[i].DomainNames[0]
		}
		if len(items[j].DomainNames) > 0 {
			dj = items[j].DomainNames[0]
		}
		if di != dj {
			return di < dj
		}
		return items[i].ID < items[j].ID
	})
	limit := clampMCPLimit(args.Limit)
	if len(items) > limit {
		items = items[:limit]
	}
	return map[string]any{
		"proxy_hosts":   items,
		"count":         len(items),
		"total_matched": total,
	}, nil
}

func mcpProxyHostMatchesQuery(h npm.ProxyHost, q string) bool {
	if strings.Contains(strings.ToLower(h.ForwardHost), q) {
		return true
	}
	for _, d := range h.DomainNames {
		if strings.Contains(strings.ToLower(d), q) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// service links
// ---------------------------------------------------------------------------

type mcpServiceLink struct {
	ID               int64  `json:"id"`
	ServiceName      string `json:"service_name"`
	NPMInstanceID    int    `json:"npm_instance_id"`
	NPMInstanceName  string `json:"npm_instance_name,omitempty"`
	NPMHostName      string `json:"npm_host_name,omitempty"`
	KumaInstanceID   int    `json:"kuma_instance_id"`
	KumaInstanceName string `json:"kuma_instance_name,omitempty"`
	KumaMonitorID    int    `json:"kuma_monitor_id"`
	KumaMonitorName  string `json:"kuma_monitor_name,omitempty"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at,omitempty"`
}

func (app *App) mcpToolListServiceLinks(_ context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		Service string `json:"service"`
		Limit   int    `json:"limit"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	links, err := app.database.GetServiceLinks()
	if err != nil {
		log.Printf("mcp: list_service_links: %v", err)
		return nil, fmt.Errorf("failed to query service links")
	}
	npmNames, kumaNames := app.instanceNameMaps()
	filter := strings.ToLower(strings.TrimSpace(args.Service))
	items := make([]mcpServiceLink, 0, len(links))
	for _, l := range links {
		if filter != "" && !strings.Contains(strings.ToLower(l.ServiceName), filter) {
			continue
		}
		items = append(items, mcpServiceLink{
			ID:               l.ID,
			ServiceName:      l.ServiceName,
			NPMInstanceID:    l.NPMInstanceID,
			NPMInstanceName:  npmNames[l.NPMInstanceID],
			NPMHostName:      l.NPMHostName,
			KumaInstanceID:   l.KumaInstanceID,
			KumaInstanceName: kumaNames[l.KumaInstanceID],
			KumaMonitorID:    l.KumaMonitorID,
			KumaMonitorName:  l.KumaMonitorName,
			CreatedAt:        mcpTime(l.CreatedAt),
			UpdatedAt:        mcpTimePtr(l.UpdatedAt),
		})
	}
	total := len(items)
	limit := clampMCPLimit(args.Limit)
	if len(items) > limit {
		items = items[:limit]
	}
	return map[string]any{
		"links":         items,
		"count":         len(items),
		"total_matched": total,
	}, nil
}

// ---------------------------------------------------------------------------
// alert rules, incidents, authelia alerts and notification preferences
// ---------------------------------------------------------------------------

type mcpAlertRuleArgs struct {
	ID               int64   `json:"id"`
	Name             *string `json:"name"`
	Type             *string `json:"type"`
	Subject          *string `json:"subject"`
	Threshold        any     `json:"threshold"`
	ThresholdSeconds *int    `json:"threshold_seconds"`
	Enabled          *bool   `json:"enabled"`
}

// mcpFlattenResult exposes a single entity's fields at the top level and under
// a descriptive key, keeping write results easy to consume whether the caller
// reads the entity directly or through its wrapper.
func mcpFlattenResult(key string, v any) map[string]any {
	out := map[string]any{}
	if b, err := json.Marshal(v); err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			out = m
		}
	}
	out[key] = v
	return out
}

func (app *App) mcpActorName(userID int64) string {
	if app.database != nil && userID != 0 {
		if u, err := app.database.GetAdminUserByID(userID); err == nil && u != nil && u.Username != "" {
			return u.Username
		}
	}
	return "a user"
}

func (app *App) mcpToolCreateAlertRule(ctx context.Context, userID int64, raw json.RawMessage) (any, error) {
	var args mcpAlertRuleArgs
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Name == nil || strings.TrimSpace(*args.Name) == "" {
		return nil, fmt.Errorf("name is required")
	}
	if args.Type == nil {
		return nil, fmt.Errorf("type is required")
	}
	name := strings.TrimSpace(*args.Name)
	typ := *args.Type
	subject := ""
	if args.Subject != nil {
		subject = strings.TrimSpace(*args.Subject)
	}
	threshold, provided, err := parseThresholdSeconds(alertRuleInput{Threshold: args.Threshold, ThresholdSeconds: args.ThresholdSeconds})
	if err != nil {
		return nil, err
	}
	if !provided {
		threshold = 0
	}
	if err := validateAlertRule(typ, subject, threshold); err != nil {
		return nil, err
	}
	existing, err := app.database.GetAlertRuleByName(name)
	if err != nil {
		log.Printf("mcp: create_alert_rule: %v", err)
		return nil, fmt.Errorf("failed to query alert rules")
	}
	if existing != nil {
		return nil, fmt.Errorf("rule name %q already exists", name)
	}
	enabled := true
	if args.Enabled != nil {
		enabled = *args.Enabled
	}
	rule := &db.AlertRule{Name: name, Type: typ, Subject: subject, Threshold: threshold, Enabled: enabled}
	id, err := app.database.CreateAlertRule(rule)
	if err != nil {
		log.Printf("mcp: create_alert_rule: %v", err)
		return nil, fmt.Errorf("failed to create alert rule")
	}
	rule.ID = id
	app.pushNotifier().NotifyNewItemAsync(ctx, app.mcpActorName(userID), "alert rule", rule.Name)
	if persisted, perr := app.database.GetAlertRule(id); perr == nil && persisted != nil {
		rule = persisted
	}
	return mcpFlattenResult("rule", rule), nil
}

func (app *App) mcpToolUpdateAlertRule(_ context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args mcpAlertRuleArgs
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.ID <= 0 {
		return nil, fmt.Errorf("invalid rule id")
	}
	rule, err := app.database.GetAlertRule(args.ID)
	if err != nil {
		log.Printf("mcp: update_alert_rule: %v", err)
		return nil, fmt.Errorf("failed to query alert rules")
	}
	if rule == nil {
		return nil, fmt.Errorf("rule not found")
	}
	if args.Name != nil && strings.TrimSpace(*args.Name) != "" {
		name := strings.TrimSpace(*args.Name)
		existing, err := app.database.GetAlertRuleByName(name)
		if err != nil {
			log.Printf("mcp: update_alert_rule: %v", err)
			return nil, fmt.Errorf("failed to query alert rules")
		}
		if existing != nil && existing.ID != rule.ID {
			return nil, fmt.Errorf("rule name %q already exists", name)
		}
		rule.Name = name
	}
	if args.Type != nil {
		rule.Type = *args.Type
	}
	if args.Subject != nil {
		rule.Subject = strings.TrimSpace(*args.Subject)
	}
	if threshold, provided, err := parseThresholdSeconds(alertRuleInput{Threshold: args.Threshold, ThresholdSeconds: args.ThresholdSeconds}); err != nil {
		return nil, err
	} else if provided {
		rule.Threshold = threshold
	}
	if args.Enabled != nil {
		rule.Enabled = *args.Enabled
	}
	if err := validateAlertRule(rule.Type, rule.Subject, rule.Threshold); err != nil {
		return nil, err
	}
	if err := app.database.UpdateAlertRule(rule); err != nil {
		log.Printf("mcp: update_alert_rule: %v", err)
		return nil, fmt.Errorf("failed to update alert rule")
	}
	if updated, uerr := app.database.GetAlertRule(rule.ID); uerr == nil && updated != nil {
		rule = updated
	}
	return mcpFlattenResult("rule", rule), nil
}

func (app *App) mcpToolDeleteAlertRule(_ context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		ID int64 `json:"id"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.ID <= 0 {
		return nil, fmt.Errorf("invalid rule id")
	}
	existing, err := app.database.GetAlertRule(args.ID)
	if err != nil {
		log.Printf("mcp: delete_alert_rule: %v", err)
		return nil, fmt.Errorf("failed to query alert rules")
	}
	if existing == nil {
		return nil, fmt.Errorf("rule not found")
	}
	if err := app.database.DeleteAlertRule(args.ID); err != nil {
		log.Printf("mcp: delete_alert_rule: %v", err)
		return nil, fmt.Errorf("failed to delete alert rule")
	}
	return map[string]any{"deleted": args.ID, "id": args.ID}, nil
}

func (app *App) mcpToolAckIncident(_ context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		ID int64 `json:"id"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.ID <= 0 {
		return nil, fmt.Errorf("invalid incident id")
	}
	inc, err := app.database.GetIncident(args.ID)
	if err != nil {
		log.Printf("mcp: ack_incident: %v", err)
		return nil, fmt.Errorf("failed to query incident")
	}
	if inc == nil {
		return nil, fmt.Errorf("incident not found")
	}
	if inc.Status != "open" {
		return nil, fmt.Errorf("only open incidents can be acknowledged")
	}
	if err := app.database.AckIncident(args.ID, time.Now()); err != nil {
		return nil, fmt.Errorf("failed to acknowledge incident: %v", err)
	}
	if updated, uerr := app.database.GetIncident(args.ID); uerr == nil && updated != nil {
		inc = updated
	}
	return mcpFlattenResult("incident", inc), nil
}

func (app *App) mcpToolResolveIncident(_ context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		ID int64 `json:"id"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.ID <= 0 {
		return nil, fmt.Errorf("invalid incident id")
	}
	inc, err := app.database.GetIncident(args.ID)
	if err != nil {
		log.Printf("mcp: resolve_incident: %v", err)
		return nil, fmt.Errorf("failed to query incident")
	}
	if inc == nil {
		return nil, fmt.Errorf("incident not found")
	}
	if inc.Status == "resolved" {
		return nil, fmt.Errorf("incident already resolved")
	}
	if err := app.database.ResolveIncident(args.ID, time.Now()); err != nil {
		return nil, fmt.Errorf("failed to resolve incident: %v", err)
	}
	if updated, uerr := app.database.GetIncident(args.ID); uerr == nil && updated != nil {
		inc = updated
	}
	return mcpFlattenResult("incident", inc), nil
}

func (app *App) mcpToolResolveAutheliaAlert(_ context.Context, _ int64, raw json.RawMessage) (any, error) {
	var args struct {
		ID int64 `json:"id"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.ID <= 0 {
		return nil, fmt.Errorf("invalid id")
	}
	alerts, err := app.database.GetAutheliaAlerts(0)
	if err != nil {
		log.Printf("mcp: resolve_authelia_alert: %v", err)
		return nil, fmt.Errorf("failed to query authelia alerts")
	}
	var alert *db.AutheliaAlert
	for i := range alerts {
		if alerts[i].ID == args.ID {
			alert = &alerts[i]
			break
		}
	}
	if alert == nil {
		return nil, fmt.Errorf("authelia alert not found")
	}
	if err := app.database.ResolveAutheliaAlert(args.ID); err != nil {
		log.Printf("mcp: resolve_authelia_alert: %v", err)
		return nil, fmt.Errorf("failed to resolve authelia alert")
	}
	alert.Status = "resolved"
	out := mcpFlattenResult("alert", alert)
	out["status"] = "resolved"
	return out, nil
}

func (app *App) mcpToolUpdateNotificationPreferences(_ context.Context, userID int64, raw json.RawMessage) (any, error) {
	var args struct {
		Enabled *bool `json:"enabled"`
		WebPush *bool `json:"web_push"`
		FCM     *bool `json:"fcm"`
		NewItem *bool `json:"new_item"`
	}
	if err := decodeMCPArgs(raw, &args); err != nil {
		return nil, err
	}
	if app.database == nil || userID <= 0 {
		return nil, fmt.Errorf("unable to resolve authenticated user for notification preferences")
	}
	prefs, err := app.database.GetPushPreferences(userID)
	if err != nil {
		log.Printf("mcp: update_notification_preferences: %v", err)
		return nil, fmt.Errorf("failed to load notification preferences")
	}
	prefs.UserID = userID
	if args.Enabled != nil {
		prefs.Enabled = *args.Enabled
	}
	if args.WebPush != nil {
		prefs.WebPush = *args.WebPush
	}
	if args.FCM != nil {
		prefs.FCM = *args.FCM
	}
	if args.NewItem != nil {
		prefs.NewItem = *args.NewItem
	}
	if err := app.database.SavePushPreferences(prefs); err != nil {
		log.Printf("mcp: update_notification_preferences: %v", err)
		return nil, fmt.Errorf("failed to save notification preferences")
	}
	view := map[string]any{
		"enabled":  prefs.Enabled,
		"web_push": prefs.WebPush,
		"fcm":      prefs.FCM,
		"new_item": prefs.NewItem,
	}
	return mcpFlattenResult("preferences", view), nil
}
