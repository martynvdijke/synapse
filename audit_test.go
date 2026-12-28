package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"synapse/internal/db"
)

func listAuditEntries(t *testing.T, app *App, f db.AuditFilter) ([]db.AuditEntry, int) {
	t.Helper()
	entries, total, err := app.database.ListAudit(f)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	return entries, total
}

func requireAuditOne(t *testing.T, app *App, f db.AuditFilter) db.AuditEntry {
	t.Helper()
	entries, total := listAuditEntries(t, app, f)
	if total < 1 || len(entries) < 1 {
		t.Fatalf("expected at least one audit entry for filter %+v, got total=%d", f, total)
	}
	return entries[0]
}

func auditMetadataMap(t *testing.T, e db.AuditEntry) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(e.Metadata), &m); err != nil {
		t.Fatalf("audit metadata is not valid JSON: %q: %v", e.Metadata, err)
	}
	return m
}

func auditEntryJSON(t *testing.T, e db.AuditEntry) string {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal entry: %v", err)
	}
	return string(b)
}

func TestAudit_SettingsMutationExplicitAndRedacted(t *testing.T) {
	app, r := setupTest(t)
	sessionID := createTestSession(t, app)

	const gotifySecret = "super-secret-gotify-value-123"
	const vapidSecret = "super-secret-vapid-private-key-456"
	body := `{"otel_enabled":true,"gotify_token":"` + gotifySecret + `","web_push_vapid_private_key":"` + vapidSecret + `"}`
	req := authRequest(t, "POST", "/api/settings", body, sessionID)
	req.RemoteAddr = "203.0.113.9:43210"
	req.Header.Set("User-Agent", "synapse-audit-test/2.0")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	e := requireAuditOne(t, app, db.AuditFilter{Action: "settings.update"})
	if e.ActorType != "admin" || e.ActorUsername != "admin" || e.ActorRole != "admin" {
		t.Errorf("unexpected actor: %+v", e)
	}
	if e.AuthMethod != "session" {
		t.Errorf("expected auth_method session, got %q", e.AuthMethod)
	}
	if e.IP != "203.0.113.9" {
		t.Errorf("expected client IP 203.0.113.9, got %q", e.IP)
	}
	if e.UserAgent != "synapse-audit-test/2.0" {
		t.Errorf("unexpected user agent %q", e.UserAgent)
	}
	if e.EntityType != "settings" || e.EntityID != "global" {
		t.Errorf("unexpected entity %q #%q", e.EntityType, e.EntityID)
	}
	if e.Outcome != "success" || e.HTTPStatus != http.StatusOK {
		t.Errorf("unexpected outcome/status %q/%d", e.Outcome, e.HTTPStatus)
	}
	if !strings.Contains(e.Summary, "admin") || !strings.Contains(e.Summary, "updated") {
		t.Errorf("summary should identify actor and action: %q", e.Summary)
	}
	meta := auditMetadataMap(t, e)
	changed, _ := meta["changed_fields"].([]any)
	fields := make([]string, 0, len(changed))
	for _, v := range changed {
		fields = append(fields, v.(string))
	}
	joined := strings.Join(fields, ",")
	for _, want := range []string{"otel_enabled", "gotify_token", "web_push_vapid_private_key"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected changed_fields to include %q, got %v", want, fields)
		}
	}
	raw := auditEntryJSON(t, e)
	if strings.Contains(raw, gotifySecret) || strings.Contains(raw, vapidSecret) {
		t.Fatalf("audit row leaked a secret value: %s", raw)
	}
	// The bearer token id may be recorded as non-secret metadata.
	if _, ok := meta["api_token_id"]; !ok {
		t.Errorf("expected api_token_id metadata from bearer auth, got %v", meta)
	}

	// Explicit record suppresses the generic fallback row.
	if _, total := listAuditEntries(t, app, db.AuditFilter{Action: "http.post./api/settings"}); total != 0 {
		t.Errorf("unexpected fallback audit row for explicit mutation, total=%d", total)
	}
}

func TestAudit_LoginSuccessAndFailure(t *testing.T) {
	app, r := setupTest(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-horse-battery"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	userID, err := app.database.CreateAdminUser("admin", string(hash))
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}

	const wrongPassword = "wrong-password-value-789"
	req := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"username":"admin","password":"`+wrongPassword+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "198.51.100.5:1234"
	req.Header.Set("User-Agent", "audit-login-test/1.0")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}

	fail := requireAuditOne(t, app, db.AuditFilter{Action: "auth.login.failure"})
	if fail.ActorType != "anonymous" || fail.ActorUsername != "admin" || fail.AuthMethod != "password" {
		t.Errorf("unexpected failure actor: %+v", fail)
	}
	if fail.Outcome != "failure" || fail.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("unexpected failure outcome/status: %q/%d", fail.Outcome, fail.HTTPStatus)
	}
	if fail.IP != "198.51.100.5" || fail.UserAgent != "audit-login-test/1.0" {
		t.Errorf("unexpected ip/ua: %q / %q", fail.IP, fail.UserAgent)
	}
	failJSON := auditEntryJSON(t, fail)
	if strings.Contains(failJSON, wrongPassword) || strings.Contains(failJSON, string(hash)) {
		t.Fatalf("audit row leaked password material: %s", failJSON)
	}

	req2 := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"username":"admin","password":"correct-horse-battery"}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.RemoteAddr = "198.51.100.6:4321"
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w2.Code, w2.Body.String())
	}
	success := requireAuditOne(t, app, db.AuditFilter{Action: "auth.login.success"})
	if success.ActorType != "admin" || success.ActorUsername != "admin" || success.ActorRole != "admin" {
		t.Errorf("unexpected success actor: %+v", success)
	}
	if success.AuthMethod != "password" || success.Outcome != "success" || success.HTTPStatus != http.StatusOK {
		t.Errorf("unexpected success fields: %+v", success)
	}
	if success.EntityType != "user" || success.EntityID != auditEntityID(userID) {
		t.Errorf("expected entity user #%d, got %q #%q", userID, success.EntityType, success.EntityID)
	}
	if strings.Contains(auditEntryJSON(t, success), "correct-horse-battery") {
		t.Fatal("audit row leaked the correct password")
	}
}

func TestAudit_SetupFirstAdminRecorded(t *testing.T) {
	app, r := setupTest(t)
	req := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"username":"rootadmin","password":"setup-password-123","setup":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.77:5555"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	e := requireAuditOne(t, app, db.AuditFilter{Action: "auth.setup.success"})
	if e.ActorType != "admin" || e.ActorUsername != "rootadmin" || e.ActorRole != "admin" || e.AuthMethod != "password" {
		t.Errorf("unexpected setup actor: %+v", e)
	}
	if e.EntityType != "user" || e.EntityID == "" || e.Outcome != "success" {
		t.Errorf("unexpected setup entry: %+v", e)
	}
	if strings.Contains(auditEntryJSON(t, e), "setup-password-123") {
		t.Fatal("setup audit leaked password")
	}
}

func TestAudit_TokenCreateAndRevoke(t *testing.T) {
	app, r := setupTest(t)
	sessionID := createTestSession(t, app)

	req := authRequest(t, "POST", "/api/tokens", `{"name":"ci-bot"}`, sessionID)
	req.RemoteAddr = "203.0.113.44:9000"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create token: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var created struct {
		ID    int64  `json:"id"`
		Name  string `json:"name"`
		Token string `json:"token"`
	}
	if err := json.NewDecoder(w.Body).Decode(&created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if created.ID == 0 || created.Token == "" {
		t.Fatalf("unexpected created token: %+v", created)
	}

	createEntry := requireAuditOne(t, app, db.AuditFilter{Action: "auth.token.create", EntityType: "token", EntityID: auditEntityID(created.ID)})
	if createEntry.ActorUsername != "admin" || createEntry.AuthMethod != "session" || createEntry.IP != "203.0.113.44" {
		t.Errorf("unexpected create entry: %+v", createEntry)
	}
	meta := auditMetadataMap(t, createEntry)
	if meta["name"] != "ci-bot" {
		t.Errorf("expected metadata name ci-bot, got %v", meta["name"])
	}
	createdJSON := auditEntryJSON(t, createEntry)
	if strings.Contains(createdJSON, created.Token) || strings.Contains(createdJSON, hashToken(created.Token)) {
		t.Fatal("token create audit leaked the bearer secret or hash")
	}

	revokeReq := authRequest(t, "POST", "/api/tokens/"+auditEntityID(created.ID)+"/revoke", "", sessionID)
	revokeReq.RemoteAddr = "203.0.113.44:9001"
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, revokeReq)
	if w2.Code != http.StatusOK {
		t.Fatalf("revoke token: expected 200, got %d: %s", w2.Code, w2.Body.String())
	}
	revokeEntry := requireAuditOne(t, app, db.AuditFilter{Action: "auth.token.revoke", EntityType: "token", EntityID: auditEntityID(created.ID)})
	if revokeEntry.Summary == "" || revokeEntry.Outcome != "success" {
		t.Errorf("unexpected revoke entry: %+v", revokeEntry)
	}
	if strings.Contains(auditEntryJSON(t, revokeEntry), created.Token) {
		t.Fatal("token revoke audit leaked the bearer secret")
	}

	// Rotation must also be recorded without the new secret.
	rotateReq := authRequest(t, "POST", "/api/tokens/"+auditEntityID(created.ID)+"/rotate", "", sessionID)
	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, rotateReq)
	if w3.Code != http.StatusOK {
		t.Fatalf("rotate token: expected 200, got %d: %s", w3.Code, w3.Body.String())
	}
	var rotated struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(w3.Body).Decode(&rotated)
	rotateEntry := requireAuditOne(t, app, db.AuditFilter{Action: "auth.token.rotate", EntityType: "token", EntityID: auditEntityID(created.ID)})
	if strings.Contains(auditEntryJSON(t, rotateEntry), rotated.Token) {
		t.Fatal("token rotate audit leaked the new bearer secret")
	}
}

func TestAudit_FallbackOnMutationFailureAndDenial(t *testing.T) {
	app, r := setupTest(t)
	rawSessionID, _ := createTestUser(t, app, "rawadmin")

	// Missing bearer token: mutation rejected with 401 and audited by fallback.
	req := authRequestNoToken(t, "POST", "/api/alert-rules", `{}`, rawSessionID)
	req.RemoteAddr = "203.0.113.60:1111"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}
	denied := requireAuditOne(t, app, db.AuditFilter{Action: "http.post./api/alert-rules", Outcome: "denied"})
	if denied.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", denied.HTTPStatus)
	}
	if denied.ActorUsername != "rawadmin" || denied.IP != "203.0.113.60" {
		t.Errorf("unexpected denied entry: %+v", denied)
	}
	if denied.EntityType != "route" || denied.EntityID != "/api/alert-rules" {
		t.Errorf("unexpected denied entity: %q #%q", denied.EntityType, denied.EntityID)
	}
	dm := auditMetadataMap(t, denied)
	if dm["method"] != "POST" || dm["route"] != "/api/alert-rules" {
		t.Errorf("unexpected fallback metadata: %v", dm)
	}

	// Validation failure on an explicit-route mutation falls back to a generic
	// failure row (status 400).
	sessionID := createTestSession(t, app)
	req2 := authRequest(t, "POST", "/api/alert-rules", `{}`, sessionID)
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w2.Code, w2.Body.String())
	}
	failure := requireAuditOne(t, app, db.AuditFilter{Action: "http.post./api/alert-rules", Outcome: "failure"})
	if failure.HTTPStatus != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", failure.HTTPStatus)
	}
	if failure.ActorUsername != "admin" {
		t.Errorf("expected actor admin, got %+v", failure)
	}
}

func TestAudit_AdminAPIRequiresAdminAndFilters(t *testing.T) {
	app, r := setupTest(t)
	adminSession := createTestSession(t, app)

	// Seed entries directly with explicit timestamps for deterministic filters.
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	seed := []*db.AuditEntry{
		{CreatedAt: db.FormatAuditTime(base), ActorType: "admin", ActorID: "1", ActorUsername: "admin", Action: "auth.login.success", EntityType: "user", EntityID: "1", IP: "198.51.100.1", Outcome: "success", HTTPStatus: 200, Metadata: `{"k":"v1"}`},
		{CreatedAt: db.FormatAuditTime(base.Add(24 * time.Hour)), ActorType: "user", ActorID: "2", ActorUsername: "alice", Action: "order.create", EntityType: "order", EntityID: "42", IP: "198.51.100.2", Outcome: "failure", HTTPStatus: 500, Metadata: `{"k":"v2"}`},
		{CreatedAt: db.FormatAuditTime(base.Add(48 * time.Hour)), ActorType: "admin", ActorID: "1", ActorUsername: "admin", Action: "auth.logout", EntityType: "user", EntityID: "1", IP: "198.51.100.1", Outcome: "success", HTTPStatus: 200, Metadata: `{"k":"v3"}`},
	}
	for _, e := range seed {
		if _, err := app.database.RecordAudit(e); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	// Unauthenticated -> 401.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/audit", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauth: expected 401, got %d", w.Code)
	}

	// Non-admin -> 403.
	userID, err := app.database.CreateUser("viewer", "$2a$10$dummyhashnotusedfortest", "", false)
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	viewerSession := generateSessionID()
	if _, err := app.database.CreateSession(viewerSession, userID, false, "", nil, time.Hour); err != nil {
		t.Fatalf("viewer session: %v", err)
	}
	req := httptest.NewRequest("GET", "/api/audit", nil)
	req.AddCookie(&http.Cookie{Name: "session", Value: viewerSession})
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req)
	if w2.Code != http.StatusForbidden {
		t.Fatalf("non-admin: expected 403, got %d: %s", w2.Code, w2.Body.String())
	}

	type auditResp struct {
		Entries []db.AuditEntry `json:"entries"`
		Total   int             `json:"total"`
		Limit   int             `json:"limit"`
		Offset  int             `json:"offset"`
		Error   string          `json:"error"`
	}
	get := func(query string, sessionID string) (*httptest.ResponseRecorder, auditResp) {
		req := httptest.NewRequest("GET", "/api/audit"+query, nil)
		req.AddCookie(&http.Cookie{Name: "session", Value: sessionID})
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		var resp auditResp
		_ = json.NewDecoder(rec.Body).Decode(&resp)
		return rec, resp
	}

	w3, all := get("", adminSession)
	if w3.Code != http.StatusOK {
		t.Fatalf("admin list: expected 200, got %d: %s", w3.Code, w3.Body.String())
	}
	if all.Total != 3 || len(all.Entries) != 3 {
		t.Fatalf("expected 3 entries, got total=%d len=%d", all.Total, len(all.Entries))
	}
	if all.Entries[0].Action != "auth.logout" || all.Entries[2].Action != "auth.login.success" {
		t.Errorf("expected newest-first ordering, got %q .. %q", all.Entries[0].Action, all.Entries[2].Action)
	}
	if all.Limit != 100 || all.Offset != 0 {
		t.Errorf("unexpected default paging: limit=%d offset=%d", all.Limit, all.Offset)
	}

	filters := []struct {
		query string
		want  int
	}{
		{"?actor=admin", 2},
		{"?actor=alice", 1},
		{"?action=auth.login.success", 1},
		{"?action=auth.*", 2},
		{"?entity_type=order&entity_id=42", 1},
		{"?ip=198.51.100.2", 1},
		{"?status=failure", 1},
		{"?outcome=failure", 1},
		{"?from=2026-01-02&to=2026-01-03", 2},
		{"?from=2026-01-04", 0},
		{"?to=2026-01-01", 1},
	}
	for _, tc := range filters {
		rec, resp := get(tc.query, adminSession)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d: %s", tc.query, rec.Code, rec.Body.String())
		}
		if resp.Total != tc.want || len(resp.Entries) != tc.want {
			t.Errorf("%s: want %d, got total=%d len=%d", tc.query, tc.want, resp.Total, len(resp.Entries))
		}
	}

	// Pagination: newest first, page 2 is the middle entry.
	rec, page := get("?limit=1&offset=1", adminSession)
	if rec.Code != http.StatusOK || page.Total != 3 || len(page.Entries) != 1 || page.Entries[0].Action != "order.create" {
		t.Fatalf("unexpected page: code=%d %+v", rec.Code, page)
	}

	// Invalid filters are rejected.
	for _, q := range []string{"?from=notadate", "?to=2026-13-40", "?limit=0", "?offset=-1"} {
		rec, _ := get(q, adminSession)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", q, rec.Code)
		}
	}
}

func TestAudit_MCPWriteToolRecordedAndAuthDenied(t *testing.T) {
	app, r := setupTest(t)
	sessionID := createTestSession(t, app)
	testTokensMu.Lock()
	token := testTokens[sessionID]
	testTokensMu.Unlock()
	if token == "" {
		t.Fatal("missing test bearer token")
	}

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_alert_rule","arguments":{"name":"mcp-audit-rule","type":"reconcile_drift","threshold":"1h"}}}`
	req := httptest.NewRequest("POST", "/api/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.RemoteAddr = "203.0.113.88:7000"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("mcp write: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"isError":true`) || strings.Contains(w.Body.String(), `"isError": true`) {
		t.Fatalf("mcp tool returned error: %s", w.Body.String())
	}

	e := requireAuditOne(t, app, db.AuditFilter{Action: "mcp.create_alert_rule"})
	if e.ActorUsername != "admin" || e.AuthMethod != "api_token" || e.Outcome != "success" {
		t.Errorf("unexpected mcp audit actor/outcome: %+v", e)
	}
	if e.EntityType != "alert_rule" || e.IP != "203.0.113.88" {
		t.Errorf("unexpected mcp entity/ip: %+v", e)
	}
	meta := auditMetadataMap(t, e)
	if meta["tool"] != "create_alert_rule" || meta["name"] != "mcp-audit-rule" {
		t.Errorf("unexpected mcp metadata: %v", meta)
	}
	if strings.Contains(auditEntryJSON(t, e), token) {
		t.Fatal("mcp audit leaked bearer token")
	}

	// Unauthenticated MCP call is recorded as denied.
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, httptest.NewRequest("POST", "/api/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)))
	if w2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w2.Code)
	}
	denied := requireAuditOne(t, app, db.AuditFilter{Action: "mcp.auth.denied"})
	if denied.Outcome != "denied" || denied.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("unexpected mcp denied entry: %+v", denied)
	}
}

func TestAudit_OIDCFailureRecordedOnGET(t *testing.T) {
	app, r := setupTest(t)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/auth/oidc/callback", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when OIDC disabled, got %d", w.Code)
	}
	e := requireAuditOne(t, app, db.AuditFilter{Action: "auth.oidc.failure"})
	if e.ActorType != "anonymous" || e.AuthMethod != "oidc" || e.Outcome != "failure" || e.HTTPStatus != http.StatusNotFound {
		t.Errorf("unexpected oidc failure entry: %+v", e)
	}
}

func TestAudit_RedactionSanitizesCredentialKeys(t *testing.T) {
	out := sanitizeAuditMetadata(map[string]any{
		"password":      "hunter2",
		"api_token":     "tok-secret",
		"authorization": "Bearer abc",
		"cookie":        "session=xyz",
		"session_id":    "sess-123",
		"secret":        "s3cr3t",
		"api_token_id":  7,
		"changed_fields": []string{
			"gotify_token",
			"otel_enabled",
		},
		"nested": map[string]any{
			"private_key": "super-private-key-material",
			"count":       2,
		},
	})
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(b)
	for _, leaked := range []string{"hunter2", "tok-secret", "Bearer abc", "session=xyz", "sess-123", "s3cr3t", "super-private-key-material"} {
		if strings.Contains(got, leaked) {
			t.Errorf("sanitized metadata leaked %q: %s", leaked, got)
		}
	}
	for _, kept := range []string{`"api_token_id":7`, "otel_enabled", `"count":2`} {
		if !strings.Contains(got, kept) {
			t.Errorf("expected safe metadata to retain %s, got %s", kept, got)
		}
	}
	if !strings.Contains(got, "gotify_token") {
		t.Errorf("field-name list should keep non-secret names: %s", got)
	}
}
