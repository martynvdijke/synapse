package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"synapse/internal/db"
	synclib "synapse/internal/sync"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func mcpTestSetup(t *testing.T) (*App, *gin.Engine) {
	t.Helper()
	t.Setenv(mcpTokenEnvVar, "")
	app, r := setupTest(t)
	return app, r
}

func mcpCreateAdminToken(t *testing.T, app *App, username string) (string, int64) {
	t.Helper()
	uid, err := app.database.CreateAdminUser(username, "$2a$10$mcpdummyhashnotusedfortest")
	if err != nil {
		t.Fatalf("create admin user %s: %v", username, err)
	}
	secret := generateAPIToken()
	if secret == "" {
		t.Fatal("generate token failed")
	}
	if _, err := app.database.CreateAPIToken(uid, "mcp-test", hashToken(secret), nil); err != nil {
		t.Fatalf("create api token: %v", err)
	}
	return secret, uid
}

func mcpDo(t *testing.T, r http.Handler, method, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/api/mcp", strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

type mcpTestEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func mcpDecodeEnvelope(t *testing.T, w *httptest.ResponseRecorder) mcpTestEnvelope {
	t.Helper()
	var env mcpTestEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("invalid JSON-RPC envelope (%q): %v", w.Body.String(), err)
	}
	if env.JSONRPC != "2.0" {
		t.Errorf("response jsonrpc = %q, want 2.0", env.JSONRPC)
	}
	return env
}

func mcpCallTool(t *testing.T, r http.Handler, token, name string, args any) (map[string]any, bool, string) {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal tool call: %v", err)
	}
	w := mcpDo(t, r, "POST", token, string(b))
	if w.Code != http.StatusOK {
		t.Fatalf("tool %s: expected HTTP 200, got %d: %s", name, w.Code, w.Body.String())
	}
	env := mcpDecodeEnvelope(t, w)
	if env.Error != nil {
		t.Fatalf("tool %s: unexpected RPC error %+v", name, env.Error)
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent map[string]any `json:"structuredContent"`
		IsError           bool           `json:"isError"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		t.Fatalf("tool %s: invalid result: %v", name, err)
	}
	text := ""
	if len(result.Content) > 0 {
		text = result.Content[0].Text
	}
	return result.StructuredContent, result.IsError, text
}

func mcpMapSlice(t *testing.T, v any) []map[string]any {
	t.Helper()
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("expected array, got %T", v)
	}
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("expected object item, got %T", item)
		}
		out = append(out, m)
	}
	return out
}

func mcpNum(v any) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return -1
}

func mcpFindByName(t *testing.T, items []map[string]any, key, value string) map[string]any {
	t.Helper()
	for _, item := range items {
		if item[key] == value {
			return item
		}
	}
	t.Fatalf("no item with %s=%q in %+v", key, value, items)
	return nil
}

func mcpAssertNoSecrets(t *testing.T, context, text string, secrets []string) {
	t.Helper()
	for _, s := range secrets {
		if strings.Contains(text, s) {
			t.Errorf("%s leaked secret %q in response: %s", context, s, text)
		}
	}
}

// ---------------------------------------------------------------------------
// auth, protocol and malformed input
// ---------------------------------------------------------------------------

func TestMCP_AuthProtocolAndErrors(t *testing.T) {
	app, r := mcpTestSetup(t)
	secret, uid := mcpCreateAdminToken(t, app, "admin")

	// Missing / malformed / invalid bearer -> 401 JSON + WWW-Authenticate.
	for _, hdr := range []string{"", "Basic abc", "Bearer ", "Bearer not-a-real-token"} {
		req := httptest.NewRequest("POST", "/api/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Header.Set("Content-Type", "application/json")
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("auth header %q: expected 401, got %d: %s", hdr, w.Code, w.Body.String())
		}
		if got := w.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("auth header %q: expected WWW-Authenticate Bearer, got %q", hdr, got)
		}
		if env := mcpDecodeEnvelope(t, w); env.Error == nil || env.Error.Code != -32001 {
			t.Errorf("auth header %q: expected -32001, got %+v", hdr, env.Error)
		}
	}

	// Revoked token is rejected.
	revoked := generateAPIToken()
	rid, err := app.database.CreateAPIToken(uid, "revoked", hashToken(revoked), nil)
	if err != nil {
		t.Fatalf("create revoked token: %v", err)
	}
	if err := app.database.RevokeAPIToken(rid); err != nil {
		t.Fatalf("revoke token: %v", err)
	}
	if w := mcpDo(t, r, "POST", revoked, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); w.Code != http.StatusUnauthorized {
		t.Errorf("revoked token: expected 401, got %d", w.Code)
	}

	// Expired token is rejected.
	expired := generateAPIToken()
	past := time.Now().Add(-time.Hour)
	if _, err := app.database.CreateAPIToken(uid, "expired", hashToken(expired), &past); err != nil {
		t.Fatalf("create expired token: %v", err)
	}
	if w := mcpDo(t, r, "POST", expired, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); w.Code != http.StatusUnauthorized {
		t.Errorf("expired token: expected 401, got %d", w.Code)
	}

	// Token whose owner does not exist is rejected.
	orphan := generateAPIToken()
	if _, err := app.database.CreateAPIToken(999999, "orphan", hashToken(orphan), nil); err != nil {
		t.Fatalf("create orphan token: %v", err)
	}
	if w := mcpDo(t, r, "POST", orphan, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); w.Code != http.StatusUnauthorized {
		t.Errorf("orphan token: expected 401, got %d", w.Code)
	}

	// A browser session cookie alone does not authenticate /api/mcp.
	sessionID, _ := createTestUser(t, app, "cookieuser")
	req := httptest.NewRequest("POST", "/api/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "session", Value: sessionID})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("cookie-only /api/mcp: expected 401, got %d: %s", w.Code, w.Body.String())
	}

	// Non-POST methods -> 405 with Allow: POST.
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		w := mcpDo(t, r, method, secret, "")
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: expected 405, got %d", method, w.Code)
		}
		if got := w.Header().Get("Allow"); got != "POST" {
			t.Errorf("%s: expected Allow: POST, got %q", method, got)
		}
		if env := mcpDecodeEnvelope(t, w); env.Error == nil || env.Error.Code != -32600 {
			t.Errorf("%s: expected -32600, got %+v", method, env.Error)
		}
	}

	// initialize negotiates a supported protocol and advertises capabilities.
	w = mcpDo(t, r, "POST", secret, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("initialize: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := w.Header().Get("MCP-Protocol-Version"); got != "2025-03-26" {
		t.Errorf("MCP-Protocol-Version = %q, want 2025-03-26", got)
	}
	env := mcpDecodeEnvelope(t, w)
	if env.Error != nil {
		t.Fatalf("initialize RPC error: %+v", env.Error)
	}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools struct {
				ListChanged bool `json:"listChanged"`
			} `json:"tools"`
		} `json:"capabilities"`
		ServerInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(env.Result, &init); err != nil {
		t.Fatalf("decode initialize: %v", err)
	}
	if init.ProtocolVersion != "2025-03-26" {
		t.Errorf("protocolVersion = %q, want 2025-03-26", init.ProtocolVersion)
	}
	if init.ServerInfo.Name != "synapse" || init.ServerInfo.Version != "1.0.0" {
		t.Errorf("serverInfo = %+v, want synapse 1.0.0", init.ServerInfo)
	}
	if init.Capabilities.Tools.ListChanged {
		t.Errorf("tools.listChanged should be false")
	}
	if init.Instructions == "" {
		t.Errorf("expected non-empty instructions")
	}

	// Unsupported protocol falls back to the latest supported revision.
	w = mcpDo(t, r, "POST", secret, `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	if got := w.Header().Get("MCP-Protocol-Version"); got != mcpLegacyProtocol {
		t.Errorf("fallback MCP-Protocol-Version = %q, want %q", got, mcpLegacyProtocol)
	}
	var fallback struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(mcpDecodeEnvelope(t, w).Result, &fallback); err != nil {
		t.Fatalf("decode fallback initialize: %v", err)
	}
	if fallback.ProtocolVersion != mcpLegacyProtocol {
		t.Errorf("fallback protocolVersion = %q, want %q", fallback.ProtocolVersion, mcpLegacyProtocol)
	}

	// Notification -> 202 with empty body.
	wn := mcpDo(t, r, "POST", secret, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if wn.Code != http.StatusAccepted {
		t.Errorf("notification: expected 202, got %d", wn.Code)
	}
	if wn.Body.Len() != 0 {
		t.Errorf("notification: expected empty body, got %q", wn.Body.String())
	}

	// ping -> {}.
	wp := mcpDo(t, r, "POST", secret, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	penv := mcpDecodeEnvelope(t, wp)
	if penv.Error != nil {
		t.Fatalf("ping RPC error: %+v", penv.Error)
	}
	if strings.TrimSpace(string(penv.Result)) != "{}" {
		t.Errorf("ping result = %s, want {}", penv.Result)
	}

	// tools/list exposes only the read-only tools, each with a JSON schema.
	wl := mcpDo(t, r, "POST", secret, `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)
	lenv := mcpDecodeEnvelope(t, wl)
	if lenv.Error != nil {
		t.Fatalf("tools/list RPC error: %+v", lenv.Error)
	}
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(lenv.Result, &list); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	wantTools := []string{
		"list_monitors", "get_monitor", "list_services", "list_sync_runs",
		"list_docker_events", "list_incidents", "list_authelia_alerts",
		"list_npm_proxy_hosts", "list_service_links",
		"create_alert_rule", "update_alert_rule", "delete_alert_rule",
		"ack_incident", "resolve_incident", "resolve_authelia_alert",
		"update_notification_preferences",
	}
	gotTools := map[string]bool{}
	for _, tool := range list.Tools {
		gotTools[tool.Name] = true
		if tool.Description == "" {
			t.Errorf("tool %s has empty description", tool.Name)
		}
		if tool.InputSchema["type"] != "object" {
			t.Errorf("tool %s schema type = %v, want object", tool.Name, tool.InputSchema["type"])
		}
		if tool.InputSchema["additionalProperties"] != false {
			t.Errorf("tool %s schema should disallow additional properties", tool.Name)
		}
	}
	for _, name := range wantTools {
		if !gotTools[name] {
			t.Errorf("tools/list missing %s", name)
		}
	}
	if len(gotTools) != len(wantTools) {
		t.Errorf("tools/list returned %d tools, want %d", len(gotTools), len(wantTools))
	}

	// Unknown method -> -32601, unknown/missing tool -> -32602.
	w = mcpDo(t, r, "POST", secret, `{"jsonrpc":"2.0","id":5,"method":"does/not/exist"}`)
	if e := mcpDecodeEnvelope(t, w); e.Error == nil || e.Error.Code != -32601 {
		t.Errorf("unknown method: expected -32601, got %+v", e.Error)
	}
	w = mcpDo(t, r, "POST", secret, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"nope"}}`)
	if e := mcpDecodeEnvelope(t, w); e.Error == nil || e.Error.Code != -32602 {
		t.Errorf("unknown tool: expected -32602, got %+v", e.Error)
	}
	w = mcpDo(t, r, "POST", secret, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"arguments":{}}}`)
	if e := mcpDecodeEnvelope(t, w); e.Error == nil || e.Error.Code != -32602 {
		t.Errorf("missing tool name: expected -32602, got %+v", e.Error)
	}

	// Malformed tool arguments are reported as an MCP tool error (isError).
	if _, isErr, text := mcpCallTool(t, r, secret, "list_monitors", "bad"); !isErr || !strings.Contains(text, "invalid tool arguments") {
		t.Errorf("non-object arguments: expected invalid arguments tool error, isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := mcpCallTool(t, r, secret, "list_monitors", map[string]any{"bogus_field": 1}); !isErr || !strings.Contains(text, "invalid tool arguments") {
		t.Errorf("unknown argument field: expected invalid arguments tool error, isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := mcpCallTool(t, r, secret, "list_monitors", map[string]any{"limit": "many"}); !isErr || !strings.Contains(text, "invalid tool arguments") {
		t.Errorf("wrong argument type: expected invalid arguments tool error, isErr=%v text=%q", isErr, text)
	}

	// Malformed JSON, wrong jsonrpc version and batch requests -> 400.
	w = mcpDo(t, r, "POST", secret, `{not-json`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON: expected 400, got %d", w.Code)
	}
	if e := mcpDecodeEnvelope(t, w); e.Error == nil || e.Error.Code != -32700 {
		t.Errorf("malformed JSON: expected -32700, got %+v", e.Error)
	}
	w = mcpDo(t, r, "POST", secret, `{"jsonrpc":"1.0","id":1,"method":"ping"}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("bad jsonrpc: expected 400, got %d", w.Code)
	}
	if e := mcpDecodeEnvelope(t, w); e.Error == nil || e.Error.Code != -32600 {
		t.Errorf("bad jsonrpc: expected -32600, got %+v", e.Error)
	}
	for _, batch := range []string{`[]`, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`} {
		w = mcpDo(t, r, "POST", secret, batch)
		if w.Code != http.StatusBadRequest {
			t.Errorf("batch %s: expected 400, got %d", batch, w.Code)
		}
		if e := mcpDecodeEnvelope(t, w); e.Error == nil || e.Error.Code != -32600 {
			t.Errorf("batch %s: expected -32600, got %+v", batch, e.Error)
		}
	}

	// Bodies over 4 MiB -> 413.
	huge := `{"jsonrpc":"2.0","id":1,"method":"ping","padding":"` + strings.Repeat("a", mcpMaxRequestBody) + `"}`
	w = mcpDo(t, r, "POST", secret, huge)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize body: expected 413, got %d", w.Code)
	}
	if e := mcpDecodeEnvelope(t, w); e.Error == nil || e.Error.Code != -32600 {
		t.Errorf("oversize body: expected -32600, got %+v", e.Error)
	}

	// SYNAPSE_MCP_TOKEN env fallback works only while set and matching.
	t.Setenv(mcpTokenEnvVar, "env-mcp-secret")
	if w := mcpDo(t, r, "POST", "env-mcp-secret", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); w.Code != http.StatusOK {
		t.Errorf("env token: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if w := mcpDo(t, r, "POST", "wrong-env-secret", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong env token: expected 401, got %d", w.Code)
	}
	t.Setenv(mcpTokenEnvVar, "")
	if w := mcpDo(t, r, "POST", "env-mcp-secret", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); w.Code != http.StatusUnauthorized {
		t.Errorf("env token after unset: expected 401, got %d", w.Code)
	}
}

func TestMCP_ClampLimit(t *testing.T) {
	cases := map[int]int{-5: 100, 0: 100, 1: 1, 42: 42, 500: 500, 501: 500, 9999: 500}
	for in, want := range cases {
		if got := clampMCPLimit(in); got != want {
			t.Errorf("clampMCPLimit(%d) = %d, want %d", in, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// data tools
// ---------------------------------------------------------------------------

type mcpSeed struct {
	secret         string
	adminID        int64
	kumaInstanceID int
	npmInstanceID  int
	plexMonitorID  int64
	redisMonitorID int64
	plexIncidentID int64
}

func mcpSeedAll(t *testing.T, app *App) *mcpSeed {
	t.Helper()
	secret, uid := mcpCreateAdminToken(t, app, "admin")
	now := time.Now().UTC()

	kumaInst, err := app.database.CreateKumaInstance(&db.KumaInstance{
		Name: "kuma-main", URL: "http://kuma.invalid:3001", Username: "kuma-user",
		Password: "kuma-secret-pw", Enabled: true,
	})
	if err != nil {
		t.Fatalf("create kuma instance: %v", err)
	}
	kumaInstanceID := int(kumaInst.ID)

	if err := app.database.AddMonitor(&db.Monitor{
		Name: "Plex", ServiceName: "plex", MonitorType: "http", URL: "http://plex:32400",
		DockerContainer: "plex", KumaID: 101, KumaInstanceID: kumaInstanceID, CreatedAt: now.Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("add monitor plex: %v", err)
	}
	if err := app.database.AddMonitor(&db.Monitor{
		Name: "Redis", ServiceName: "redis", MonitorType: "tcp", URL: "",
		DockerContainer: "cache-redis", KumaID: 102, KumaInstanceID: kumaInstanceID, CreatedAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("add monitor redis: %v", err)
	}
	monitors, err := app.database.GetMonitors()
	if err != nil {
		t.Fatalf("get monitors: %v", err)
	}
	var plexID, redisID int64
	for _, m := range monitors {
		switch m.Name {
		case "Plex":
			plexID = m.ID
		case "Redis":
			redisID = m.ID
		}
	}

	app.snapshot.Store(&DashboardSnapshot{
		GeneratedAt: now,
		Version:     1,
		Monitors: []KumaMonitorSummary{
			{ID: 101, Name: "Plex", Type: "http", Status: 1, Uptime24h: 99.5, Uptime7d: 99.1, AvgPing: 12, InstanceID: kumaInstanceID, InstanceName: "kuma-main"},
			{ID: 102, Name: "Redis", Type: "tcp", Status: 0, Uptime24h: 50, InstanceID: kumaInstanceID, InstanceName: "kuma-main"},
		},
		Services: []synclib.ServiceInfo{
			{
				Name: "plex", ContainerName: "plex", MonitorType: "http", URL: "http://plex:32400",
				InKuma: true, KumaID: 101, Image: "plex:latest", Ports: []string{"32400:32400"},
				Restart: "unless-stopped", ContainerState: "running", ContainerStatus: "Up 2 hours",
				Environment: []string{"PLEX_CLAIM=svc-env-secret"},
				Labels:      map[string]string{"secret": "svc-label-secret"},
				Volumes:     []string{"/secret-volume"},
				Command:     "--token svc-command-secret",
			},
			{
				Name: "redis", ContainerName: "cache-redis", MonitorType: "tcp", URL: "",
				InKuma: false, Image: "redis:8", ContainerState: "exited", ContainerStatus: "Exited (0)",
				Environment: []string{"REDIS_PASSWORD=svc-env-secret"},
			},
		},
	})

	for _, run := range []*db.SyncRun{
		{Source: "docker", Status: "completed", StartedAt: now.Add(-3 * time.Hour), TotalServices: 2, Added: 1, Updated: 1},
		{Source: "npm", Status: "failed", StartedAt: now.Add(-2 * time.Hour), TotalServices: 1, Failed: 1, ErrorMessage: "connection refused"},
		{Source: "reconcile", Status: "completed", StartedAt: now.Add(-time.Hour), DryRun: true, TotalServices: 2},
	} {
		if _, err := app.database.CreateSyncRun(run); err != nil {
			t.Fatalf("create sync run: %v", err)
		}
	}

	for _, ev := range []*db.DockerEvent{
		{EventType: "container", Action: "die", ActorID: "abc123", ActorName: "plex", Image: "plex:latest", Status: "exited", Payload: `{"secret":"docker-payload-secret"}`, CreatedAt: now.Add(-time.Hour)},
		{EventType: "container", Action: "start", ActorID: "def456", ActorName: "cache-redis", Image: "redis:8", Status: "running", CreatedAt: now.Add(-30 * time.Minute)},
	} {
		if err := app.database.CreateDockerEvent(ev); err != nil {
			t.Fatalf("create docker event: %v", err)
		}
	}

	rule1, err := app.database.CreateAlertRule(&db.AlertRule{Name: "plex-down", Type: db.AlertTypeMonitorDownFor, Subject: "plex", Threshold: 300, Enabled: true, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatalf("create rule 1: %v", err)
	}
	rule2, err := app.database.CreateAlertRule(&db.AlertRule{Name: "redis-down", Type: db.AlertTypeContainerDown, Subject: "cache-redis", Threshold: 60, Enabled: true, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatalf("create rule 2: %v", err)
	}
	inc1, _, err := app.database.OpenIncident(rule1, "plex", "Plex monitor is down", now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("open incident 1: %v", err)
	}
	inc2, _, err := app.database.OpenIncident(rule2, "cache-redis", "Redis container stopped", now)
	if err != nil {
		t.Fatalf("open incident 2: %v", err)
	}
	if err := app.database.ResolveIncident(inc2.ID, now); err != nil {
		t.Fatalf("resolve incident 2: %v", err)
	}

	if err := app.database.AddAutheliaAlert(&db.AutheliaAlert{CNAME: "auth.example.com", Message: "Certificate expires soon", Severity: "warning", AutheliaInstanceID: 1, CreatedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatalf("add authelia alert 1: %v", err)
	}
	if err := app.database.AddAutheliaAlert(&db.AutheliaAlert{CNAME: "media.example.com", Message: "Domain missing from config", Severity: "error", AutheliaInstanceID: 2, CreatedAt: now}); err != nil {
		t.Fatalf("add authelia alert 2: %v", err)
	}
	autheliaAlerts, err := app.database.GetAutheliaAlerts(0)
	if err != nil {
		t.Fatalf("get authelia alerts: %v", err)
	}
	if len(autheliaAlerts) != 2 {
		t.Fatalf("expected 2 authelia alerts, got %d", len(autheliaAlerts))
	}
	if err := app.database.ResolveAutheliaAlert(autheliaAlerts[0].ID); err != nil {
		t.Fatalf("resolve authelia alert: %v", err)
	}

	hosts := []map[string]any{
		{
			"id": 1, "domain_names": []string{"plex.example.com"}, "forward_host": "plex",
			"forward_port": 32400, "forward_scheme": "http", "enabled": true, "ssl_forced": true,
			"http2_support": true, "hsts_enabled": true, "advanced_config": "advanced-config-secret",
			"meta":      map[string]any{"secret": "npm-meta-secret"},
			"locations": []map[string]any{{"path": "/secret", "forward_host": "plex", "forward_port": 32400, "advanced_config": "advanced-config-secret"}},
		},
		{
			"id": 2, "domain_names": []string{"disabled.example.com"}, "forward_host": "nginx-web",
			"forward_port": 80, "forward_scheme": "http", "enabled": false, "advanced_config": "advanced-config-secret",
		},
	}
	srv := mockNPMServer(t, &hosts)
	npmInst, err := app.database.CreateNPMInstance(&db.NPMInstance{
		Name: "npm-main", URL: srv.URL, Username: "npm-user", Password: "npm-secret-pw", Enabled: true,
	})
	if err != nil {
		t.Fatalf("create npm instance: %v", err)
	}
	npmInstanceID := int(npmInst.ID)

	if _, err := app.database.CreateServiceLink(&db.ServiceLink{
		ServiceName: "plex", NPMInstanceID: npmInstanceID, NPMHostName: "plex.example.com",
		NPMDetails:     `{"secret":"npm-detail-secret"}`,
		KumaInstanceID: kumaInstanceID, KumaMonitorID: 101, KumaMonitorName: "Plex",
		KumaDetails: `{"secret":"kuma-detail-secret"}`, CreatedAt: now,
	}); err != nil {
		t.Fatalf("create service link: %v", err)
	}

	return &mcpSeed{
		secret:         secret,
		adminID:        uid,
		kumaInstanceID: kumaInstanceID,
		npmInstanceID:  npmInstanceID,
		plexMonitorID:  plexID,
		redisMonitorID: redisID,
		plexIncidentID: inc1.ID,
	}
}

func mcpAllSecrets() []string {
	return []string{
		"kuma-secret-pw", "npm-secret-pw", "svc-env-secret", "svc-label-secret",
		"svc-command-secret", "docker-payload-secret", "npm-detail-secret",
		"kuma-detail-secret", "advanced-config-secret", "npm-meta-secret",
		"/secret-volume", "$2a$10$mcpdummyhash",
	}
}

func TestMCP_ToolsDataAndNoSecretLeakage(t *testing.T) {
	app, r := mcpTestSetup(t)
	fx := mcpSeedAll(t, app)
	secrets := mcpAllSecrets()

	// --- list_monitors -----------------------------------------------------
	out, isErr, text := mcpCallTool(t, r, fx.secret, "list_monitors", map[string]any{})
	if isErr {
		t.Fatalf("list_monitors error: %s", text)
	}
	mcpAssertNoSecrets(t, "list_monitors", text, secrets)
	if mcpNum(out["count"]) != 2 || mcpNum(out["total_matched"]) != 2 {
		t.Errorf("list_monitors counts = count %v total %v, want 2/2", out["count"], out["total_matched"])
	}
	summary := out["summary"].(map[string]any)
	if mcpNum(summary["total"]) != 2 || mcpNum(summary["up"]) != 1 || mcpNum(summary["down"]) != 1 || mcpNum(summary["unknown"]) != 0 {
		t.Errorf("unexpected monitor summary: %+v", summary)
	}
	monitors := mcpMapSlice(t, out["monitors"])
	plex := mcpFindByName(t, monitors, "name", "Plex")
	if plex["status"] != "up" || plex["status_known"] != true || mcpNum(plex["instance_id"]) != fx.kumaInstanceID || plex["instance_name"] != "kuma-main" {
		t.Errorf("unexpected Plex monitor: %+v", plex)
	}
	if mcpNum(plex["id"]) != int(fx.plexMonitorID) || mcpNum(plex["kuma_id"]) != 101 {
		t.Errorf("unexpected Plex identifiers: %+v", plex)
	}
	redis := mcpFindByName(t, monitors, "name", "Redis")
	if redis["status"] != "down" || redis["status_known"] != true || mcpNum(redis["uptime_24h"]) != 50 {
		t.Errorf("unexpected Redis monitor: %+v", redis)
	}

	out, isErr, text = mcpCallTool(t, r, fx.secret, "list_monitors", map[string]any{"status": "up"})
	if isErr || mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["monitors"])[0]["name"] != "Plex" {
		t.Errorf("status=up filter failed: isErr=%v out=%+v text=%s", isErr, out, text)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_monitors", map[string]any{"q": "redis"})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["monitors"])[0]["name"] != "Redis" {
		t.Errorf("q=redis filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_monitors", map[string]any{"service": "plex"})
	if mcpNum(out["count"]) != 1 {
		t.Errorf("service=plex filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_monitors", map[string]any{"type": "tcp"})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["monitors"])[0]["name"] != "Redis" {
		t.Errorf("type=tcp filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_monitors", map[string]any{"instance_id": fx.kumaInstanceID})
	if mcpNum(out["count"]) != 2 {
		t.Errorf("instance_id filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_monitors", map[string]any{"status": "unknown"})
	if mcpNum(out["count"]) != 0 {
		t.Errorf("status=unknown expected 0, got %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_monitors", map[string]any{"limit": 1})
	if mcpNum(out["count"]) != 1 || mcpNum(out["total_matched"]) != 2 || mcpNum(out["summary"].(map[string]any)["total"]) != 2 {
		t.Errorf("limit=1 should truncate items but keep total/summary: %+v", out)
	}
	if _, isErr, text := mcpCallTool(t, r, fx.secret, "list_monitors", map[string]any{"status": "bogus"}); !isErr {
		t.Errorf("invalid monitor status should be a tool error, got %s", text)
	}
	if _, isErr, _ := mcpCallTool(t, r, fx.secret, "list_monitors", map[string]any{"instance_id": -1}); !isErr {
		t.Errorf("negative instance_id should be a tool error")
	}

	// --- get_monitor -------------------------------------------------------
	out, isErr, text = mcpCallTool(t, r, fx.secret, "get_monitor", map[string]any{"id": fx.plexMonitorID})
	if isErr {
		t.Fatalf("get_monitor error: %s", text)
	}
	mcpAssertNoSecrets(t, "get_monitor", text, secrets)
	mon := out["monitor"].(map[string]any)
	if mon["name"] != "Plex" || mon["status"] != "up" {
		t.Errorf("unexpected get_monitor result: %+v", mon)
	}
	if _, hasStats := out["stats"]; hasStats {
		t.Errorf("stats should be omitted unless include_stats is true")
	}
	out, isErr, _ = mcpCallTool(t, r, fx.secret, "get_monitor", map[string]any{"kuma_id": 102, "instance_id": fx.kumaInstanceID})
	if isErr || out["monitor"].(map[string]any)["name"] != "Redis" {
		t.Errorf("get_monitor by kuma_id/instance failed: isErr=%v out=%+v", isErr, out)
	}
	out, isErr, _ = mcpCallTool(t, r, fx.secret, "get_monitor", map[string]any{"name": "plex"})
	if isErr || out["monitor"].(map[string]any)["name"] != "Plex" {
		t.Errorf("get_monitor by name failed: isErr=%v out=%+v", isErr, out)
	}
	if _, isErr, text := mcpCallTool(t, r, fx.secret, "get_monitor", map[string]any{}); !isErr || !strings.Contains(text, "provide") {
		t.Errorf("get_monitor without identifier should fail: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := mcpCallTool(t, r, fx.secret, "get_monitor", map[string]any{"id": 999999}); !isErr || !strings.Contains(text, "not found") {
		t.Errorf("get_monitor unknown id should fail not found: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := mcpCallTool(t, r, fx.secret, "get_monitor", map[string]any{"id": fx.plexMonitorID, "include_stats": true, "instance_id": 999}); !isErr || !strings.Contains(text, "monitor stats unavailable") {
		t.Errorf("get_monitor stats for unknown instance should fail: isErr=%v text=%q", isErr, text)
	}

	// --- list_services -----------------------------------------------------
	out, isErr, text = mcpCallTool(t, r, fx.secret, "list_services", map[string]any{})
	if isErr {
		t.Fatalf("list_services error: %s", text)
	}
	mcpAssertNoSecrets(t, "list_services", text, secrets)
	if strings.Contains(text, "Environment") || strings.Contains(text, "Labels") || strings.Contains(text, "Volumes") || strings.Contains(text, "svc-") {
		t.Errorf("list_services exposed compose environment/labels/volumes: %s", text)
	}
	if mcpNum(out["count"]) != 2 || mcpNum(out["total_matched"]) != 2 {
		t.Errorf("list_services counts = %v/%v, want 2/2", out["count"], out["total_matched"])
	}
	svcSummary := out["summary"].(map[string]any)
	if mcpNum(svcSummary["total"]) != 2 || mcpNum(svcSummary["in_kuma"]) != 1 || mcpNum(svcSummary["running"]) != 1 {
		t.Errorf("unexpected services summary: %+v", svcSummary)
	}
	services := mcpMapSlice(t, out["services"])
	plexSvc := mcpFindByName(t, services, "name", "plex")
	if plexSvc["in_kuma"] != true || mcpNum(plexSvc["kuma_id"]) != 101 || plexSvc["container_state"] != "running" {
		t.Errorf("unexpected plex service: %+v", plexSvc)
	}
	redisSvc := mcpFindByName(t, services, "name", "redis")
	if redisSvc["in_kuma"] != false || redisSvc["container_state"] != "exited" {
		t.Errorf("unexpected redis service: %+v", redisSvc)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_services", map[string]any{"in_kuma": true})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["services"])[0]["name"] != "plex" {
		t.Errorf("in_kuma=true filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_services", map[string]any{"q": "redis"})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["services"])[0]["name"] != "redis" {
		t.Errorf("q=redis service filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_services", map[string]any{"type": "http"})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["services"])[0]["name"] != "plex" {
		t.Errorf("type=http service filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_services", map[string]any{"limit": 1})
	if mcpNum(out["count"]) != 1 || mcpNum(out["total_matched"]) != 2 {
		t.Errorf("list_services limit failed: %+v", out)
	}

	// --- list_sync_runs ----------------------------------------------------
	out, isErr, text = mcpCallTool(t, r, fx.secret, "list_sync_runs", map[string]any{})
	if isErr {
		t.Fatalf("list_sync_runs error: %s", text)
	}
	mcpAssertNoSecrets(t, "list_sync_runs", text, secrets)
	if mcpNum(out["count"]) != 3 || mcpNum(out["total_matched"]) != 3 {
		t.Errorf("list_sync_runs counts = %v/%v, want 3/3", out["count"], out["total_matched"])
	}
	runs := mcpMapSlice(t, out["runs"])
	if runs[0]["source"] != "reconcile" || runs[0]["status"] != "completed" {
		t.Errorf("expected newest reconcile run first, got %+v", runs[0])
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_sync_runs", map[string]any{"source": "npm"})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["runs"])[0]["status"] != "failed" {
		t.Errorf("source=npm filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_sync_runs", map[string]any{"status": "failed"})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["runs"])[0]["source"] != "npm" {
		t.Errorf("status=failed filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_sync_runs", map[string]any{"limit": 1})
	if mcpNum(out["count"]) != 1 || mcpNum(out["total_matched"]) != 3 {
		t.Errorf("list_sync_runs limit failed: %+v", out)
	}
	if _, isErr, text := mcpCallTool(t, r, fx.secret, "list_sync_runs", map[string]any{"source": "bogus"}); !isErr {
		t.Errorf("invalid source should be a tool error, got %s", text)
	}

	// --- list_docker_events ------------------------------------------------
	out, isErr, text = mcpCallTool(t, r, fx.secret, "list_docker_events", map[string]any{})
	if isErr {
		t.Fatalf("list_docker_events error: %s", text)
	}
	mcpAssertNoSecrets(t, "list_docker_events", text, secrets)
	if strings.Contains(text, "payload") {
		t.Errorf("list_docker_events should omit raw payloads: %s", text)
	}
	if mcpNum(out["count"]) != 2 {
		t.Errorf("expected 2 docker events, got %v", out["count"])
	}
	events := mcpMapSlice(t, out["events"])
	if events[0]["action"] != "start" || events[1]["action"] != "die" {
		t.Errorf("expected newest event first, got %+v", events)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_docker_events", map[string]any{"action": "die"})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["events"])[0]["actor_name"] != "plex" {
		t.Errorf("action=die filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_docker_events", map[string]any{"container": "abc"})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["events"])[0]["actor_name"] != "plex" {
		t.Errorf("container=abc (actor id) filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_docker_events", map[string]any{"since": "24h"})
	if mcpNum(out["count"]) != 2 {
		t.Errorf("since=24h expected 2 events, got %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_docker_events", map[string]any{"since": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	if mcpNum(out["count"]) != 0 {
		t.Errorf("future since expected 0 events, got %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_docker_events", map[string]any{"limit": 1})
	if mcpNum(out["count"]) != 1 {
		t.Errorf("docker events limit=1 expected 1, got %+v", out)
	}
	if _, isErr, text := mcpCallTool(t, r, fx.secret, "list_docker_events", map[string]any{"since": "not-a-duration"}); !isErr || !strings.Contains(text, "invalid since") {
		t.Errorf("invalid since should be a tool error, isErr=%v text=%q", isErr, text)
	}

	// --- list_incidents ----------------------------------------------------
	out, isErr, text = mcpCallTool(t, r, fx.secret, "list_incidents", map[string]any{})
	if isErr {
		t.Fatalf("list_incidents error: %s", text)
	}
	mcpAssertNoSecrets(t, "list_incidents", text, secrets)
	if mcpNum(out["count"]) != 2 || mcpNum(out["open_count"]) != 1 || out["status"] != "all" {
		t.Errorf("unexpected incidents overview: %+v", out)
	}
	incidents := mcpMapSlice(t, out["incidents"])
	openInc := mcpFindByName(t, incidents, "rule_name", "plex-down")
	if openInc["status"] != "open" || openInc["subject"] != "plex" {
		t.Errorf("unexpected open incident: %+v", openInc)
	}
	resolvedInc := mcpFindByName(t, incidents, "rule_name", "redis-down")
	if resolvedInc["status"] != "resolved" {
		t.Errorf("expected redis-down resolved, got %+v", resolvedInc)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_incidents", map[string]any{"status": "open"})
	if mcpNum(out["count"]) != 1 || out["status"] != "open" {
		t.Errorf("incidents status=open filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_incidents", map[string]any{"status": "acknowledged"})
	if mcpNum(out["count"]) != 0 {
		t.Errorf("incidents status=acknowledged expected 0, got %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_incidents", map[string]any{"limit": 1})
	if mcpNum(out["count"]) != 1 {
		t.Errorf("incidents limit=1 expected 1, got %+v", out)
	}
	if _, isErr, _ := mcpCallTool(t, r, fx.secret, "list_incidents", map[string]any{"status": "bogus"}); !isErr {
		t.Errorf("invalid incident status should be a tool error")
	}

	// --- list_authelia_alerts ----------------------------------------------
	out, isErr, text = mcpCallTool(t, r, fx.secret, "list_authelia_alerts", map[string]any{})
	if isErr {
		t.Fatalf("list_authelia_alerts error: %s", text)
	}
	mcpAssertNoSecrets(t, "list_authelia_alerts", text, secrets)
	if mcpNum(out["count"]) != 2 || mcpNum(out["total_matched"]) != 2 {
		t.Errorf("expected 2 authelia alerts, got %+v", out)
	}
	alerts := mcpMapSlice(t, out["alerts"])
	openAlert := mcpFindByName(t, alerts, "cname", "auth.example.com")
	if openAlert["status"] != "open" || mcpNum(openAlert["authelia_instance_id"]) != 1 {
		t.Errorf("unexpected open authelia alert: %+v", openAlert)
	}
	resolvedAlert := mcpFindByName(t, alerts, "cname", "media.example.com")
	if resolvedAlert["status"] != "resolved" {
		t.Errorf("expected media.example.com resolved, got %+v", resolvedAlert)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_authelia_alerts", map[string]any{"status": "open"})
	if mcpNum(out["count"]) != 1 {
		t.Errorf("authelia status=open filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_authelia_alerts", map[string]any{"instance_id": 1})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["alerts"])[0]["cname"] != "auth.example.com" {
		t.Errorf("authelia instance_id filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_authelia_alerts", map[string]any{"limit": 1})
	if mcpNum(out["count"]) != 1 || mcpNum(out["total_matched"]) != 2 {
		t.Errorf("authelia limit failed: %+v", out)
	}
	if _, isErr, _ := mcpCallTool(t, r, fx.secret, "list_authelia_alerts", map[string]any{"status": "bogus"}); !isErr {
		t.Errorf("invalid authelia alert status should be a tool error")
	}

	// --- list_npm_proxy_hosts ----------------------------------------------
	out, isErr, text = mcpCallTool(t, r, fx.secret, "list_npm_proxy_hosts", map[string]any{})
	if isErr {
		t.Fatalf("list_npm_proxy_hosts error: %s", text)
	}
	mcpAssertNoSecrets(t, "list_npm_proxy_hosts", text, secrets)
	if strings.Contains(text, "advanced_config") || strings.Contains(text, "meta") || strings.Contains(text, "locations") {
		t.Errorf("list_npm_proxy_hosts should omit advanced config/meta/locations: %s", text)
	}
	if mcpNum(out["count"]) != 2 || mcpNum(out["total_matched"]) != 2 {
		t.Errorf("expected 2 proxy hosts, got %+v", out)
	}
	hostsOut := mcpMapSlice(t, out["proxy_hosts"])
	plexHost := mcpFindByName(t, hostsOut, "forward_host", "plex")
	if plexHost["enabled"] != true || plexHost["ssl_forced"] != true || mcpNum(plexHost["forward_port"]) != 32400 {
		t.Errorf("unexpected plex proxy host: %+v", plexHost)
	}
	if mcpNum(plexHost["instance_id"]) != fx.npmInstanceID || plexHost["instance_name"] != "npm-main" {
		t.Errorf("unexpected proxy host instance info: %+v", plexHost)
	}
	domains, ok := plexHost["domain_names"].([]any)
	if !ok || len(domains) != 1 || domains[0] != "plex.example.com" {
		t.Errorf("unexpected proxy host domains: %+v", plexHost["domain_names"])
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_npm_proxy_hosts", map[string]any{"enabled": true})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["proxy_hosts"])[0]["forward_host"] != "plex" {
		t.Errorf("enabled=true filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_npm_proxy_hosts", map[string]any{"q": "disabled"})
	if mcpNum(out["count"]) != 1 || mcpMapSlice(t, out["proxy_hosts"])[0]["forward_host"] != "nginx-web" {
		t.Errorf("q=disabled filter failed: %+v", out)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_npm_proxy_hosts", map[string]any{"instance_id": fx.npmInstanceID, "limit": 1})
	if mcpNum(out["count"]) != 1 || mcpNum(out["total_matched"]) != 2 {
		t.Errorf("npm instance/limit filter failed: %+v", out)
	}
	if _, isErr, text := mcpCallTool(t, r, fx.secret, "list_npm_proxy_hosts", map[string]any{"instance_id": 99999}); !isErr || !strings.Contains(text, "not found") {
		t.Errorf("unknown npm instance should be a tool error: isErr=%v text=%q", isErr, text)
	}

	// --- list_service_links ------------------------------------------------
	out, isErr, text = mcpCallTool(t, r, fx.secret, "list_service_links", map[string]any{})
	if isErr {
		t.Fatalf("list_service_links error: %s", text)
	}
	mcpAssertNoSecrets(t, "list_service_links", text, secrets)
	if strings.Contains(text, "npm_details") || strings.Contains(text, "kuma_details") {
		t.Errorf("list_service_links should omit cached integration snapshots: %s", text)
	}
	if mcpNum(out["count"]) != 1 || mcpNum(out["total_matched"]) != 1 {
		t.Errorf("expected 1 service link, got %+v", out)
	}
	link := mcpMapSlice(t, out["links"])[0]
	if link["service_name"] != "plex" || link["npm_host_name"] != "plex.example.com" || link["kuma_monitor_name"] != "Plex" {
		t.Errorf("unexpected service link: %+v", link)
	}
	if link["npm_instance_name"] != "npm-main" || link["kuma_instance_name"] != "kuma-main" {
		t.Errorf("unexpected service link instance names: %+v", link)
	}
	out, _, _ = mcpCallTool(t, r, fx.secret, "list_service_links", map[string]any{"service": "nomatch"})
	if mcpNum(out["count"]) != 0 || mcpNum(out["total_matched"]) != 0 {
		t.Errorf("service link filter expected 0, got %+v", out)
	}
}

func TestMCP_ListServicesFromComposeFallback(t *testing.T) {
	app, r := mcpTestSetup(t)
	secret, _ := mcpCreateAdminToken(t, app, "admin")

	out, isErr, text := mcpCallTool(t, r, secret, "list_services", map[string]any{})
	if isErr {
		t.Fatalf("list_services fallback error: %s", text)
	}
	if strings.Contains(text, "POSTGRES_PASSWORD") || strings.Contains(text, "DB_HOST") || strings.Contains(text, "environment") || strings.Contains(text, "labels") {
		t.Errorf("compose fallback leaked environment/labels: %s", text)
	}
	if mcpNum(out["count"]) < 1 {
		t.Fatalf("expected at least one compose service, got %+v", out)
	}
	services := mcpMapSlice(t, out["services"])
	web := mcpFindByName(t, services, "name", "web")
	if web["container_name"] != "nginx-web" || web["in_kuma"] != false {
		t.Errorf("unexpected web service: %+v", web)
	}
}

// ---------------------------------------------------------------------------
// write tools: alert rules
// ---------------------------------------------------------------------------

func TestMCP_WriteAlertRules(t *testing.T) {
	app, r := mcpTestSetup(t)
	secret, _ := mcpCreateAdminToken(t, app, "admin")

	// Create with a duration threshold, trimmed name/subject and default enabled.
	out, isErr, text := mcpCallTool(t, r, secret, "create_alert_rule", map[string]any{
		"name": "  kuma-down  ", "type": "monitor_down_for", "subject": " plex ", "threshold": "10m",
	})
	if isErr {
		t.Fatalf("create_alert_rule error: %s", text)
	}
	if out["name"] != "kuma-down" || out["type"] != "monitor_down_for" || out["subject"] != "plex" {
		t.Errorf("unexpected created rule fields: %+v", out)
	}
	if mcpNum(out["threshold_seconds"]) != 600 || out["enabled"] != true {
		t.Errorf("unexpected threshold/enabled: %+v", out)
	}
	id1 := mcpNum(out["id"])
	if id1 <= 0 {
		t.Fatalf("expected persisted rule id, got %+v", out)
	}
	ruleObj, ok := out["rule"].(map[string]any)
	if !ok || mcpNum(ruleObj["id"]) != id1 || ruleObj["name"] != "kuma-down" {
		t.Errorf("missing/incorrect rule wrapper: %+v", out["rule"])
	}

	// Create with numeric threshold and explicit enabled=false.
	out, isErr, text = mcpCallTool(t, r, secret, "create_alert_rule", map[string]any{
		"name": "sync-stale-old", "type": "sync_stale", "subject": "docker", "threshold": 3600, "enabled": false,
	})
	if isErr {
		t.Fatalf("create numeric threshold rule error: %s", text)
	}
	id2 := mcpNum(out["id"])
	if mcpNum(out["threshold_seconds"]) != 3600 || out["enabled"] != false {
		t.Errorf("unexpected numeric rule: %+v", out)
	}

	// threshold_seconds accepted directly.
	out, isErr, text = mcpCallTool(t, r, secret, "create_alert_rule", map[string]any{
		"name": "drift", "type": "reconcile_drift", "threshold_seconds": 90,
	})
	if isErr {
		t.Fatalf("create threshold_seconds rule error: %s", text)
	}
	id3 := mcpNum(out["id"])
	if mcpNum(out["threshold_seconds"]) != 90 || id3 <= 0 {
		t.Errorf("unexpected threshold_seconds rule: %+v", out)
	}

	rules, err := app.database.ListAlertRules()
	if err != nil || len(rules) != 3 {
		t.Fatalf("expected 3 persisted rules, got %d err=%v", len(rules), err)
	}

	// Duplicate name rejected.
	if _, isErr, text := mcpCallTool(t, r, secret, "create_alert_rule", map[string]any{
		"name": "kuma-down", "type": "reconcile_drift",
	}); !isErr || !strings.Contains(text, "already exists") {
		t.Errorf("duplicate create should fail: isErr=%v text=%q", isErr, text)
	}

	// Validation failures match REST semantics.
	invalidCreates := []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing name", map[string]any{"type": "reconcile_drift"}, "name is required"},
		{"blank name", map[string]any{"name": "   ", "type": "reconcile_drift"}, "name is required"},
		{"missing type", map[string]any{"name": "x"}, "type is required"},
		{"unknown type", map[string]any{"name": "x", "type": "nope"}, "unknown rule type"},
		{"missing subject", map[string]any{"name": "x", "type": "monitor_down_for", "threshold": "5m"}, "subject is required"},
		{"missing threshold", map[string]any{"name": "x", "type": "container_down", "subject": "web"}, "threshold is required"},
		{"bad sync subject", map[string]any{"name": "x", "type": "sync_stale", "subject": "kuma", "threshold": "1h"}, "docker"},
		{"zero numeric threshold", map[string]any{"name": "x", "type": "monitor_down_for", "subject": "plex", "threshold": 0}, "positive"},
		{"negative threshold_seconds", map[string]any{"name": "x", "type": "monitor_down_for", "subject": "plex", "threshold_seconds": -5}, "threshold_seconds must be positive"},
		{"bad duration", map[string]any{"name": "x", "type": "monitor_down_for", "subject": "plex", "threshold": "soon"}, "invalid threshold"},
		{"bad threshold type", map[string]any{"name": "x", "type": "reconcile_drift", "threshold": true}, "threshold must be a duration"},
		{"unknown field", map[string]any{"name": "x", "type": "reconcile_drift", "bogus": 1}, "invalid tool arguments"},
		{"wrong name type", map[string]any{"name": 42, "type": "reconcile_drift"}, "invalid tool arguments"},
	}
	for _, tc := range invalidCreates {
		if _, isErr, text := mcpCallTool(t, r, secret, "create_alert_rule", tc.args); !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s: expected tool error containing %q, isErr=%v text=%q", tc.name, tc.want, isErr, text)
		}
	}

	// Partial update: threshold duration + enabled=false; name unchanged.
	out, isErr, text = mcpCallTool(t, r, secret, "update_alert_rule", map[string]any{
		"id": id1, "enabled": false, "threshold": "5m",
	})
	if isErr {
		t.Fatalf("update_alert_rule error: %s", text)
	}
	if out["enabled"] != false || mcpNum(out["threshold_seconds"]) != 300 || out["name"] != "kuma-down" {
		t.Errorf("unexpected updated rule: %+v", out)
	}
	persisted, err := app.database.GetAlertRule(int64(id1))
	if err != nil || persisted == nil || persisted.Enabled || persisted.Threshold != 300 {
		t.Errorf("update not persisted: %+v err=%v", persisted, err)
	}

	// Rename to an existing rule name conflicts.
	if _, isErr, text := mcpCallTool(t, r, secret, "update_alert_rule", map[string]any{
		"id": id1, "name": "drift",
	}); !isErr || !strings.Contains(text, "already exists") {
		t.Errorf("rename conflict should fail: isErr=%v text=%q", isErr, text)
	}

	// Blank name is ignored (REST partial-update semantics); subject trimmed.
	out, isErr, text = mcpCallTool(t, r, secret, "update_alert_rule", map[string]any{
		"id": id1, "name": "   ", "subject": " redis ",
	})
	if isErr {
		t.Fatalf("update whitespace name error: %s", text)
	}
	if out["name"] != "kuma-down" || out["subject"] != "redis" {
		t.Errorf("unexpected partial update result: %+v", out)
	}

	// Invalid updates.
	invalidUpdates := []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing id", map[string]any{"enabled": true}, "invalid rule id"},
		{"negative id", map[string]any{"id": -1}, "invalid rule id"},
		{"unknown id", map[string]any{"id": 99999}, "rule not found"},
		{"invalid type", map[string]any{"id": id1, "type": "nope"}, "unknown rule type"},
		{"cleared subject", map[string]any{"id": id1, "subject": "  "}, "subject is required"},
		{"bad duration", map[string]any{"id": id1, "threshold": "never"}, "invalid threshold"},
		{"wrong id type", map[string]any{"id": "one"}, "invalid tool arguments"},
		{"unknown field", map[string]any{"id": id1, "nope": true}, "invalid tool arguments"},
	}
	for _, tc := range invalidUpdates {
		if _, isErr, text := mcpCallTool(t, r, secret, "update_alert_rule", tc.args); !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s: expected tool error containing %q, isErr=%v text=%q", tc.name, tc.want, isErr, text)
		}
	}

	// Delete succeeds once, then reports not found.
	out, isErr, text = mcpCallTool(t, r, secret, "delete_alert_rule", map[string]any{"id": id2})
	if isErr {
		t.Fatalf("delete_alert_rule error: %s", text)
	}
	if mcpNum(out["deleted"]) != id2 || mcpNum(out["id"]) != id2 {
		t.Errorf("unexpected delete result: %+v", out)
	}
	if gone, _ := app.database.GetAlertRule(int64(id2)); gone != nil {
		t.Errorf("rule %d still present after delete", id2)
	}
	if _, isErr, text := mcpCallTool(t, r, secret, "delete_alert_rule", map[string]any{"id": id2}); !isErr || !strings.Contains(text, "rule not found") {
		t.Errorf("second delete should fail not found: isErr=%v text=%q", isErr, text)
	}
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing id", map[string]any{}, "invalid rule id"},
		{"negative id", map[string]any{"id": -2}, "invalid rule id"},
		{"wrong type", map[string]any{"id": "x"}, "invalid tool arguments"},
		{"unknown field", map[string]any{"id": id3, "force": true}, "invalid tool arguments"},
	} {
		if _, isErr, text := mcpCallTool(t, r, secret, "delete_alert_rule", tc.args); !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s: expected tool error containing %q, isErr=%v text=%q", tc.name, tc.want, isErr, text)
		}
	}

	// Delete cascades incidents.
	now := time.Now()
	inc, _, err := app.database.OpenIncident(int64(id3), "", "drift", now)
	if err != nil {
		t.Fatalf("open incident for cascade test: %v", err)
	}
	if _, isErr, text := mcpCallTool(t, r, secret, "delete_alert_rule", map[string]any{"id": id3}); isErr {
		t.Fatalf("delete rule 3 error: %s", text)
	}
	if gone, _ := app.database.GetIncident(inc.ID); gone != nil {
		t.Errorf("incident %d should cascade-delete with rule %d", inc.ID, id3)
	}
}

// ---------------------------------------------------------------------------
// write tools: incidents
// ---------------------------------------------------------------------------

func TestMCP_WriteIncidents(t *testing.T) {
	app, r := mcpTestSetup(t)
	secret, _ := mcpCreateAdminToken(t, app, "admin")

	now := time.Now()
	ruleID, err := app.database.CreateAlertRule(&db.AlertRule{Name: "plex-down", Type: db.AlertTypeMonitorDownFor, Subject: "plex", Threshold: 600, Enabled: true})
	if err != nil {
		t.Fatalf("seed rule: %v", err)
	}
	openInc, _, _ := app.database.OpenIncident(ruleID, "plex", "plex down", now)
	ackedInc, _, _ := app.database.OpenIncident(ruleID, "jelly", "jelly down", now)
	if err := app.database.AckIncident(ackedInc.ID, now); err != nil {
		t.Fatalf("seed ack incident: %v", err)
	}
	resolvedInc, _, _ := app.database.OpenIncident(ruleID, "sonarr", "sonarr down", now)
	if err := app.database.ResolveIncident(resolvedInc.ID, now); err != nil {
		t.Fatalf("seed resolved incident: %v", err)
	}

	// Ack ack open incident.
	out, isErr, text := mcpCallTool(t, r, secret, "ack_incident", map[string]any{"id": openInc.ID})
	if isErr {
		t.Fatalf("ack_incident error: %s", text)
	}
	if out["status"] != "acknowledged" || out["ack_at"] == nil || out["ack_at"] == "" {
		t.Errorf("unexpected ack result: %+v", out)
	}
	incObj, ok := out["incident"].(map[string]any)
	if !ok || incObj["status"] != "acknowledged" {
		t.Errorf("missing/incorrect incident wrapper: %+v", out["incident"])
	}
	stored, _ := app.database.GetIncident(openInc.ID)
	if stored == nil || stored.Status != "acknowledged" || stored.AckAt == nil {
		t.Errorf("ack not persisted: %+v", stored)
	}

	// Ack again fails; ack resolved fails.
	if _, isErr, text := mcpCallTool(t, r, secret, "ack_incident", map[string]any{"id": openInc.ID}); !isErr || !strings.Contains(text, "only open incidents") {
		t.Errorf("second ack should fail: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := mcpCallTool(t, r, secret, "ack_incident", map[string]any{"id": resolvedInc.ID}); !isErr || !strings.Contains(text, "only open incidents") {
		t.Errorf("ack resolved should fail: isErr=%v text=%q", isErr, text)
	}

	// Resolve an acknowledged incident.
	out, isErr, text = mcpCallTool(t, r, secret, "resolve_incident", map[string]any{"id": openInc.ID})
	if isErr {
		t.Fatalf("resolve_incident error: %s", text)
	}
	if out["status"] != "resolved" || out["resolved_at"] == nil || out["resolved_at"] == "" {
		t.Errorf("unexpected resolve result: %+v", out)
	}
	stored, _ = app.database.GetIncident(openInc.ID)
	if stored == nil || stored.Status != "resolved" || stored.ResolvedAt == nil {
		t.Errorf("resolve not persisted: %+v", stored)
	}

	// Resolve an already-resolved incident conflicts.
	if _, isErr, text := mcpCallTool(t, r, secret, "resolve_incident", map[string]any{"id": resolvedInc.ID}); !isErr || !strings.Contains(text, "already resolved") {
		t.Errorf("resolve resolved should fail: isErr=%v text=%q", isErr, text)
	}

	// Read tool reflects the persisted transitions.
	out, isErr, _ = mcpCallTool(t, r, secret, "list_incidents", map[string]any{"status": "resolved"})
	if isErr || mcpNum(out["count"]) != 2 {
		t.Errorf("expected 2 resolved incidents after writes, got %+v", out)
	}

	// Errors: unknown ids and invalid arguments.
	for _, tc := range []struct {
		tool string
		name string
		args map[string]any
		want string
	}{
		{"ack_incident", "missing id", map[string]any{}, "invalid incident id"},
		{"ack_incident", "negative id", map[string]any{"id": -1}, "invalid incident id"},
		{"ack_incident", "unknown id", map[string]any{"id": 99999}, "incident not found"},
		{"ack_incident", "wrong type", map[string]any{"id": "x"}, "invalid tool arguments"},
		{"ack_incident", "unknown field", map[string]any{"id": openInc.ID, "actor": "x"}, "invalid tool arguments"},
		{"resolve_incident", "missing id", map[string]any{}, "invalid incident id"},
		{"resolve_incident", "unknown id", map[string]any{"id": 99999}, "incident not found"},
		{"resolve_incident", "wrong type", map[string]any{"id": "x"}, "invalid tool arguments"},
	} {
		if _, isErr, text := mcpCallTool(t, r, secret, tc.tool, tc.args); !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s/%s: expected tool error containing %q, isErr=%v text=%q", tc.tool, tc.name, tc.want, isErr, text)
		}
	}
}

// ---------------------------------------------------------------------------
// write tools: authelia alerts
// ---------------------------------------------------------------------------

func TestMCP_WriteAutheliaAlerts(t *testing.T) {
	app, r := mcpTestSetup(t)
	secret, _ := mcpCreateAdminToken(t, app, "admin")

	now := time.Now()
	if err := app.database.AddAutheliaAlert(&db.AutheliaAlert{CNAME: "auth.example.com", Message: "Cert expiring", Severity: "warning", AutheliaInstanceID: 1, CreatedAt: now}); err != nil {
		t.Fatalf("seed alert 1: %v", err)
	}
	if err := app.database.AddAutheliaAlert(&db.AutheliaAlert{CNAME: "media.example.com", Message: "Missing domain", Severity: "error", AutheliaInstanceID: 2, CreatedAt: now}); err != nil {
		t.Fatalf("seed alert 2: %v", err)
	}
	alerts, err := app.database.GetAutheliaAlerts(0)
	if err != nil || len(alerts) != 2 {
		t.Fatalf("get seeded alerts: len=%d err=%v", len(alerts), err)
	}
	var targetID, otherID int64
	for _, a := range alerts {
		if a.CNAME == "auth.example.com" {
			targetID = a.ID
		} else {
			otherID = a.ID
		}
	}

	out, isErr, text := mcpCallTool(t, r, secret, "resolve_authelia_alert", map[string]any{"id": targetID})
	if isErr {
		t.Fatalf("resolve_authelia_alert error: %s", text)
	}
	if out["status"] != "resolved" || mcpNum(out["id"]) != int(targetID) {
		t.Errorf("unexpected resolve result: %+v", out)
	}
	alertObj, ok := out["alert"].(map[string]any)
	if !ok || alertObj["status"] != "resolved" || mcpNum(alertObj["id"]) != int(targetID) {
		t.Errorf("missing/incorrect alert wrapper: %+v", out["alert"])
	}

	// Persisted state: target resolved, other alert untouched.
	after, err := app.database.GetAutheliaAlerts(0)
	if err != nil {
		t.Fatalf("reload alerts: %v", err)
	}
	for _, a := range after {
		switch a.ID {
		case targetID:
			if a.Status != "resolved" {
				t.Errorf("target alert status = %q, want resolved", a.Status)
			}
		case otherID:
			if a.Status != "open" {
				t.Errorf("other alert status = %q, want open", a.Status)
			}
		}
	}

	// Resolving again is idempotent (DB update succeeds for an existing alert).
	if _, isErr, text := mcpCallTool(t, r, secret, "resolve_authelia_alert", map[string]any{"id": targetID}); isErr {
		t.Errorf("idempotent resolve failed: %s", text)
	}

	// Errors.
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing id", map[string]any{}, "invalid id"},
		{"negative id", map[string]any{"id": -1}, "invalid id"},
		{"unknown id", map[string]any{"id": 99999}, "not found"},
		{"wrong type", map[string]any{"id": "x"}, "invalid tool arguments"},
		{"unknown field", map[string]any{"id": targetID, "reason": "x"}, "invalid tool arguments"},
	} {
		if _, isErr, text := mcpCallTool(t, r, secret, "resolve_authelia_alert", tc.args); !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s: expected tool error containing %q, isErr=%v text=%q", tc.name, tc.want, isErr, text)
		}
	}
}

// ---------------------------------------------------------------------------
// write tools: notification preferences
// ---------------------------------------------------------------------------

func TestMCP_WriteNotificationPreferencesOwnerScope(t *testing.T) {
	app, r := mcpTestSetup(t)
	aliceSecret, aliceID := mcpCreateAdminToken(t, app, "alice")
	bobSecret, bobID := mcpCreateAdminToken(t, app, "bob")

	// Defaults are all true.
	out, isErr, text := mcpCallTool(t, r, aliceSecret, "update_notification_preferences", map[string]any{"web_push": false})
	if isErr {
		t.Fatalf("alice update preferences error: %s", text)
	}
	prefs, ok := out["preferences"].(map[string]any)
	if !ok {
		t.Fatalf("missing preferences wrapper: %+v", out)
	}
	if prefs["web_push"] != false || prefs["enabled"] != true || prefs["fcm"] != true || prefs["new_item"] != true {
		t.Errorf("unexpected alice preferences after partial update: %+v", prefs)
	}
	if out["web_push"] != false {
		t.Errorf("expected top-level web_push=false, got %+v", out)
	}

	// Alice's next partial update preserves previous values.
	out, isErr, text = mcpCallTool(t, r, aliceSecret, "update_notification_preferences", map[string]any{"fcm": false, "new_item": false})
	if isErr {
		t.Fatalf("alice second update error: %s", text)
	}
	prefs = out["preferences"].(map[string]any)
	if prefs["enabled"] != true || prefs["web_push"] != false || prefs["fcm"] != false || prefs["new_item"] != false {
		t.Errorf("unexpected alice prefs after second update: %+v", prefs)
	}

	// Alice's writes did not touch Bob's preferences.
	bobPrefs, err := app.database.GetPushPreferences(bobID)
	if err != nil {
		t.Fatalf("load bob prefs: %v", err)
	}
	if !bobPrefs.Enabled || !bobPrefs.WebPush || !bobPrefs.FCM || !bobPrefs.NewItem {
		t.Errorf("alice's update leaked into bob's preferences: %+v", bobPrefs)
	}

	// Bob updates only his own preferences.
	out, isErr, text = mcpCallTool(t, r, bobSecret, "update_notification_preferences", map[string]any{"enabled": false})
	if isErr {
		t.Fatalf("bob update preferences error: %s", text)
	}
	prefs = out["preferences"].(map[string]any)
	if prefs["enabled"] != false || prefs["web_push"] != true || prefs["fcm"] != true || prefs["new_item"] != true {
		t.Errorf("unexpected bob preferences: %+v", prefs)
	}
	alicePrefs, err := app.database.GetPushPreferences(aliceID)
	if err != nil {
		t.Fatalf("load alice prefs: %v", err)
	}
	if !alicePrefs.Enabled || alicePrefs.WebPush || alicePrefs.FCM || alicePrefs.NewItem {
		t.Errorf("bob's update leaked into alice's preferences: %+v", alicePrefs)
	}

	// Empty update is a no-op returning current values.
	out, isErr, text = mcpCallTool(t, r, aliceSecret, "update_notification_preferences", map[string]any{})
	if isErr {
		t.Fatalf("empty preferences update error: %s", text)
	}
	prefs = out["preferences"].(map[string]any)
	if prefs["enabled"] != true || prefs["web_push"] != false {
		t.Errorf("empty update changed alice prefs: %+v", prefs)
	}

	// Strict argument validation.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"wrong bool type", map[string]any{"web_push": "no"}},
		{"unknown field", map[string]any{"user_id": bobID}},
		{"wrong field type", map[string]any{"enabled": 1}},
	} {
		if _, isErr, text := mcpCallTool(t, r, aliceSecret, "update_notification_preferences", tc.args); !isErr || !strings.Contains(text, "invalid tool arguments") {
			t.Errorf("%s: expected invalid arguments tool error, isErr=%v text=%q", tc.name, isErr, text)
		}
	}

	// Cookie-only cannot invoke the write tool.
	cookieSession, _ := createTestUser(t, app, "cookieuser")
	payload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"update_notification_preferences","arguments":{"enabled":false}}}`
	req := httptest.NewRequest("POST", "/api/mcp", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "session", Value: cookieSession})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("cookie-only write: expected 401, got %d: %s", w.Code, w.Body.String())
	}
	// Ensure the rejected cookie call did not alter anyone's preferences.
	aliceAfterReject, _ := app.database.GetPushPreferences(aliceID)
	if !aliceAfterReject.Enabled {
		t.Errorf("rejected cookie request mutated alice preferences: %+v", aliceAfterReject)
	}
}

func TestMCP_WriteNotificationPreferencesEnvTokenScope(t *testing.T) {
	app, r := mcpTestSetup(t)
	_, aliceID := mcpCreateAdminToken(t, app, "alice")
	_, bobID := mcpCreateAdminToken(t, app, "bob")

	// The env token maps to the first admin user (alice), not every user.
	t.Setenv(mcpTokenEnvVar, "env-mcp-secret")
	out, isErr, text := mcpCallTool(t, r, "env-mcp-secret", "update_notification_preferences", map[string]any{"fcm": false})
	if isErr {
		t.Fatalf("env token preferences update error: %s", text)
	}
	prefs := out["preferences"].(map[string]any)
	if prefs["fcm"] != false || prefs["enabled"] != true {
		t.Errorf("unexpected env token preferences result: %+v", prefs)
	}
	alicePrefs, _ := app.database.GetPushPreferences(aliceID)
	bobPrefs, _ := app.database.GetPushPreferences(bobID)
	if alicePrefs.FCM {
		t.Errorf("env token update did not apply to first admin (alice): %+v", alicePrefs)
	}
	if !bobPrefs.FCM {
		t.Errorf("env token update leaked to bob: %+v", bobPrefs)
	}

	// With no admin user at all, owner-scoped preference writes fail cleanly.
	app2, r2 := mcpTestSetup(t)
	t.Setenv(mcpTokenEnvVar, "env-mcp-secret")
	if _, isErr, text := mcpCallTool(t, r2, "env-mcp-secret", "update_notification_preferences", map[string]any{"enabled": false}); !isErr || !strings.Contains(text, "unable to resolve authenticated user") {
		t.Errorf("env token without admin should fail preference update: isErr=%v text=%q", isErr, text)
	}
	_ = app2
}
