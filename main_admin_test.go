package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"synapse/internal/auth"
	"synapse/internal/authelia"
	"synapse/internal/db"

	"gopkg.in/yaml.v3"
)

func TestOIDCAdminGating_UsesAdminsGroup(t *testing.T) {
	app, tr := setupOIDCTest(t)

	// Admin OIDC session (groups include admins) can list invites.
	adminSID := createOIDCSession(t, app, "oidc-admin@example.com")
	req := httptest.NewRequest("GET", "/api/invites", nil)
	req.AddCookie(&http.Cookie{Name: "session", Value: adminSID})
	w := tr.serve(req)
	if w.Code != http.StatusOK {
		t.Fatalf("OIDC admin list invites: %d %s", w.Code, w.Body.String())
	}

	// Non-admin OIDC session is rejected on admin reads and mutations.
	uid, err := auth.LinkOrProvisionWithGroups(app.database, "oidc-user@example.com", "sub-user", []string{"users"})
	if err != nil {
		t.Fatalf("provision non-admin: %v", err)
	}
	u, _ := app.database.GetAdminUserByID(uid)
	if u == nil || u.IsAdmin {
		t.Fatalf("non-admin OIDC user should not be admin: %+v", u)
	}
	userSID := generateSessionID()
	if _, err := app.database.CreateSession(userSID, uid, true, "oidc-user@example.com", []string{"users"}, time.Hour); err != nil {
		t.Fatalf("create user session: %v", err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/invites", ""},
		{"POST", "/api/invites", `{"note":"nope"}`},
		{"POST", "/api/users", `{"username":"x","password":"password123"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.AddCookie(&http.Cookie{Name: "session", Value: userSID})
		w := tr.serve(req)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s as non-admin OIDC: expected 403, got %d: %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}

func createNonAdminSession(t *testing.T, app *App, username string) (string, int64) {
	t.Helper()
	uid, err := app.database.CreateUser(username, "$2a$10$dummyhashnotusedfortest", username+"@example.com", false)
	if err != nil {
		t.Fatalf("create non-admin: %v", err)
	}
	sid := generateSessionID()
	if _, err := app.database.CreateSession(sid, uid, false, "", nil, time.Hour); err != nil {
		t.Fatalf("create non-admin session: %v", err)
	}
	secret := generateAPIToken()
	if _, err := app.database.CreateAPIToken(uid, "test", hashToken(secret), nil); err != nil {
		t.Fatalf("create non-admin token: %v", err)
	}
	testTokensMu.Lock()
	testTokens[sid] = secret
	testTokensMu.Unlock()
	return sid, uid
}

func createAutheliaTestInstance(t *testing.T, app *App) (*db.AutheliaInstance, string, string) {
	t.Helper()
	dir := t.TempDir()
	usersPath := filepath.Join(dir, "users_database.yml")
	users := `users:
  existing:
    password: "$argon2id$v=19$m=4096,t=1,p=1$c2FsdA$aGFzaA"
    displayname: Existing
    email: existing@example.com
    groups:
      - admins
`
	if err := os.WriteFile(usersPath, []byte(users), 0644); err != nil {
		t.Fatalf("write users db: %v", err)
	}
	configPath := filepath.Join(dir, "configuration.yml")
	cfg := fmt.Sprintf(`authentication_backend:
  file:
    path: %s
    password:
      algorithm: argon2id
      iterations: 1
      salt_length: 16
      parallelism: 1
      memory: 4

definitions:
  network:
    internal:
      - 127.0.0.1/32

access_control:
  default_policy: deny
  rules:
    - domain: "*.example.com"
      networks:
        - internal
      policy: bypass
`, usersPath)
	if err := os.WriteFile(configPath, []byte(cfg), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	inst, err := app.database.CreateAutheliaInstance(&db.AutheliaInstance{
		Name: "test-auth", ConfigPath: configPath, DefaultPolicy: "one_factor", Enabled: true,
	})
	if err != nil {
		t.Fatalf("create authelia instance: %v", err)
	}
	return inst, configPath, usersPath
}

func TestAdminUsersAndInvites_AdminOnly(t *testing.T) {
	app, r := setupTest(t)
	nonAdminSID, _ := createNonAdminSession(t, app, "regular")

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{"GET", "/api/users", ""},
		{"POST", "/api/users", `{"username":"x","password":"password123"}`},
		{"GET", "/api/invites", ""},
		{"POST", "/api/invites", `{"note":"nope"}`},
		{"POST", "/api/invites/1/revoke", ""},
	}
	for _, tc := range cases {
		req := authRequest(t, tc.method, tc.path, tc.body, nonAdminSID)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s: expected 403, got %d: %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	adminSID := createTestSession(t, app)
	// Forever invite: no expires_at in response and active.
	req := authRequest(t, "POST", "/api/invites", `{"note":"forever"}`, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create forever invite: %d %s", w.Code, w.Body.String())
	}
	var forever map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &forever); err != nil {
		t.Fatalf("decode invite: %v", err)
	}
	if forever["code"] == "" || forever["status"] != "active" {
		t.Fatalf("unexpected invite: %v", forever)
	}
	if _, has := forever["expires_at"]; has {
		t.Fatalf("forever invite should not have expires_at: %v", forever)
	}

	// Timed invite with a day-unit duration.
	req = authRequest(t, "POST", "/api/invites", `{"note":"timed","duration":"7d"}`, adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create timed invite: %d %s", w.Code, w.Body.String())
	}
	var timed map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &timed)
	expStr, _ := timed["expires_at"].(string)
	exp, err := time.Parse(time.RFC3339Nano, expStr)
	if err != nil {
		t.Fatalf("expires_at %q: %v", expStr, err)
	}
	if delta := time.Until(exp); delta < 6*24*time.Hour || delta > 8*24*time.Hour {
		t.Fatalf("7d expiry out of range: %v", delta)
	}

	// Past expiry and invalid duration rejected.
	for _, body := range []string{
		`{"expires_at":"2020-01-01T00:00:00Z"}`,
		`{"duration":"nonsense"}`,
	} {
		req = authRequest(t, "POST", "/api/invites", body, adminSID)
		w = httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("expected 400 for %s, got %d: %s", body, w.Code, w.Body.String())
		}
	}

	// List contains both invites.
	req = authRequest(t, "GET", "/api/invites", "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list invites: %d %s", w.Code, w.Body.String())
	}
	var list []map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if len(list) != 2 {
		t.Fatalf("expected 2 invites, got %d: %v", len(list), list)
	}

	// Revoke the timed invite; it can no longer be redeemed.
	id := int64(timed["id"].(float64))
	req = authRequest(t, "POST", fmt.Sprintf("/api/invites/%d/revoke", id), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("revoke invite: %d %s", w.Code, w.Body.String())
	}
	req = authRequest(t, "POST", "/api/auth/register", fmt.Sprintf(`{"code":%q,"username":"revokeduser","password":"password123"}`, timed["code"]), "")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("revoked invite register: expected 400, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRegisterWithInvite_ProvisionsAutheliaAndNonAdmin(t *testing.T) {
	app, r := setupTest(t)
	inst, _, usersPath := createAutheliaTestInstance(t, app)
	adminSID := createTestSession(t, app)

	body := fmt.Sprintf(`{"note":"invite bob","authelia_instance_id":%d,"authelia_groups":["users","media"]}`, inst.ID)
	req := authRequest(t, "POST", "/api/invites", body, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create invite: %d %s", w.Code, w.Body.String())
	}
	var inv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &inv)
	code := inv["code"].(string)

	// Public invite validation.
	req = httptest.NewRequest("GET", "/api/auth/invites/"+code, nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("invite info: %d %s", w.Code, w.Body.String())
	}

	// Register.
	regBody := fmt.Sprintf(`{"code":%q,"username":"bob","password":"password123","email":"bob@example.com"}`, code)
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(regBody))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	var regSession string
	for _, ck := range w.Result().Cookies() {
		if ck.Name == "session" {
			regSession = ck.Value
		}
	}
	var regResp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &regResp)
	userID := int64(regResp["user_id"].(float64))
	u, err := app.database.GetAdminUser("bob")
	if err != nil || u == nil {
		t.Fatalf("registered user missing: %v", err)
	}
	if u.ID != userID || u.IsAdmin {
		t.Fatalf("registered user should be non-admin: %+v", u)
	}
	if u.Email != "bob@example.com" {
		t.Fatalf("email not stored: %+v", u)
	}

	// Authelia user was created with groups.
	if exists, err := authelia.UserExists(inst.ConfigPath, "bob"); err != nil || !exists {
		t.Fatalf("Authelia user missing: exists=%v err=%v", exists, err)
	}
	userDBData, _ := os.ReadFile(usersPath)
	userDBText := string(userDBData)
	for _, want := range []string{"bob:", "bob@example.com", "- users", "- media", "$argon2id$"} {
		if !strings.Contains(userDBText, want) {
			t.Fatalf("Authelia users db missing %q:\n%s", want, userDBText)
		}
	}

	// Invite is now used; second redemption fails.
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(`{"code":%q,"username":"bob2","password":"password123"}`, code)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("reused invite: expected 400, got %d: %s", w.Code, w.Body.String())
	}

	// Auto-login session exists; login path also verifies credentials.
	sessionCookie := regSession
	if sessionCookie == "" {
		req = httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"username":"bob","password":"password123"}`))
		req.Header.Set("Content-Type", "application/json")
		w = httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("login bob: %d %s", w.Code, w.Body.String())
		}
		for _, ck := range w.Result().Cookies() {
			if ck.Name == "session" {
				sessionCookie = ck.Value
			}
		}
	}
	if sessionCookie == "" {
		t.Fatal("no session cookie established for registered user")
	}

	// Give bob a token and verify admin routes remain forbidden.
	secret := generateAPIToken()
	if _, err := app.database.CreateAPIToken(userID, "test", hashToken(secret), nil); err != nil {
		t.Fatalf("bob token: %v", err)
	}
	testTokensMu.Lock()
	testTokens[sessionCookie] = secret
	testTokensMu.Unlock()
	req = authRequest(t, "POST", "/api/invites", `{"note":"not allowed"}`, sessionCookie)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-admin invite create: expected 403, got %d: %s", w.Code, w.Body.String())
	}
	req = authRequest(t, "GET", "/api/auth/me", "", sessionCookie)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var me map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &me)
	if me["is_admin"] != false || me["username"] != "bob" {
		t.Fatalf("unexpected me: %v", me)
	}
}

func TestRegisterWithInvite_ExpiredAndDuplicateUsername(t *testing.T) {
	app, r := setupTest(t)
	adminSID := createTestSession(t, app)

	// Expired invite seeded directly.
	past := time.Now().Add(-time.Hour)
	if _, err := app.database.CreateInviteCode(&db.InviteCode{Code: "expired-code", CreatedBy: 1, ExpiresAt: &past, CreatedAt: time.Now()}); err != nil {
		t.Fatalf("seed expired invite: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(`{"code":"expired-code","username":"someone","password":"password123"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expired invite: expected 400, got %d: %s", w.Code, w.Body.String())
	}

	// Duplicate username leaves invite usable.
	req = authRequest(t, "POST", "/api/invites", `{"note":"dup test"}`, adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var inv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &inv)
	code := inv["code"].(string)
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(`{"code":%q,"username":"admin","password":"password123"}`, code)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("duplicate username: expected 409, got %d: %s", w.Code, w.Body.String())
	}
	stored, _ := app.database.GetInviteCode(code)
	if stored == nil || inviteStatus(stored, time.Now()) != "active" {
		t.Fatalf("invite should remain active after failed registration: %+v", stored)
	}
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(`{"code":%q,"username":"newuser","password":"password123"}`, code)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register after failed duplicate: %d %s", w.Code, w.Body.String())
	}
}

func TestAdminCreateUser_WithAuthelia(t *testing.T) {
	app, r := setupTest(t)
	inst, _, _ := createAutheliaTestInstance(t, app)
	adminSID := createTestSession(t, app)

	body := fmt.Sprintf(`{"username":"carol","password":"password123","email":"carol@example.com","is_admin":false,"authelia_instance_id":%d,"authelia_groups":["users"]}`, inst.ID)
	req := authRequest(t, "POST", "/api/users", body, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create user: %d %s", w.Code, w.Body.String())
	}
	u, err := app.database.GetAdminUser("carol")
	if err != nil || u == nil || u.IsAdmin {
		t.Fatalf("carol = %+v, %v", u, err)
	}
	if exists, err := authelia.UserExists(inst.ConfigPath, "carol"); err != nil || !exists {
		t.Fatalf("carol not in Authelia: %v, %v", exists, err)
	}

	// Duplicate username conflict.
	req = authRequest(t, "POST", "/api/users", body, adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("duplicate user: expected 409, got %d: %s", w.Code, w.Body.String())
	}

	// List users omits passwords and contains carol.
	req = authRequest(t, "GET", "/api/users", "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list users: %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "password") || strings.Contains(w.Body.String(), "$2a$") {
		t.Fatalf("user list leaked password data: %s", w.Body.String())
	}

	// Cannot delete own account.
	meReq := authRequest(t, "GET", "/api/auth/me", "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, meReq)
	var me map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &me)
	selfID := int64(me["id"].(float64))
	req = authRequest(t, "DELETE", fmt.Sprintf("/api/users/%d", selfID), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("delete self: expected 400, got %d: %s", w.Code, w.Body.String())
	}
	// Delete carol succeeds.
	req = authRequest(t, "DELETE", fmt.Sprintf("/api/users/%d", u.ID), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("delete carol: %d %s", w.Code, w.Body.String())
	}
}

func TestAutheliaWhitelistAndTempAccess(t *testing.T) {
	app, r := setupTest(t)
	inst, configPath, _ := createAutheliaTestInstance(t, app)
	adminSID := createTestSession(t, app)
	nonAdminSID, _ := createNonAdminSession(t, app, "regular")

	// Non-admin is denied.
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/api/authelia/whitelist", `{"ip":"10.0.0.1"}`},
		{"POST", "/api/authelia/temp-access", `{"ip":"10.0.0.2","duration":"1h"}`},
	} {
		req := authRequest(t, tc.method, tc.path, tc.body, nonAdminSID)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s %s as non-admin: expected 403, got %d: %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// Permanent allowlist CRUD.
	body := fmt.Sprintf(`{"ip":"192.168.1.50","instance_id":%d}`, inst.ID)
	req := authRequest(t, "POST", "/api/authelia/whitelist", body, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("add whitelist: %d %s", w.Code, w.Body.String())
	}
	entries, _ := authelia.ListWhitelistIPs(configPath)
	if !strings.Contains(strings.Join(entries, ","), "192.168.1.50") {
		t.Fatalf("whitelist entry not in config: %v", entries)
	}
	req = authRequest(t, "GET", fmt.Sprintf("/api/authelia/whitelist?instance_id=%d", inst.ID), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "192.168.1.50") {
		t.Fatalf("list whitelist: %d %s", w.Code, w.Body.String())
	}
	req = authRequest(t, "POST", "/api/authelia/whitelist/remove", body, adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("remove whitelist: %d %s", w.Code, w.Body.String())
	}
	entries, _ = authelia.ListWhitelistIPs(configPath)
	if strings.Contains(strings.Join(entries, ","), "192.168.1.50") {
		t.Fatalf("whitelist entry still present: %v", entries)
	}
	invalid := fmt.Sprintf(`{"ip":"not-an-ip","instance_id":%d}`, inst.ID)
	req = authRequest(t, "POST", "/api/authelia/whitelist", invalid, adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid whitelist IP: expected 400, got %d", w.Code)
	}

	// Temporary access writes config and revoking the last rule removes it.
	tempBody := fmt.Sprintf(`{"ip":"10.1.2.3","reason":"debug","duration":"7d","instance_id":%d}`, inst.ID)
	req = authRequest(t, "POST", "/api/authelia/temp-access", tempBody, adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("add temp access: %d %s", w.Code, w.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if created["applied"] != true {
		t.Fatalf("first temp rule should be applied: %v", created)
	}
	firstID := int64(created["id"].(float64))
	entries, _ = authelia.ListWhitelistIPs(configPath)
	if !strings.Contains(strings.Join(entries, ","), "10.1.2.3") {
		t.Fatalf("temp IP not in config: %v", entries)
	}

	// Second rule for the same IP shares ownership; revoking first keeps config.
	req = authRequest(t, "POST", "/api/authelia/temp-access", fmt.Sprintf(`{"ip":"10.1.2.3","reason":"second","duration":"2h","instance_id":%d}`, inst.ID), adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("add second temp access: %d %s", w.Code, w.Body.String())
	}
	var second map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &second)
	secondID := int64(second["id"].(float64))

	req = authRequest(t, "POST", fmt.Sprintf("/api/authelia/temp-access/%d/revoke", firstID), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("revoke first: %d %s", w.Code, w.Body.String())
	}
	entries, _ = authelia.ListWhitelistIPs(configPath)
	if !strings.Contains(strings.Join(entries, ","), "10.1.2.3") {
		t.Fatalf("config removed while second rule still active: %v", entries)
	}
	req = authRequest(t, "POST", fmt.Sprintf("/api/authelia/temp-access/%d/revoke", secondID), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("revoke second: %d %s", w.Code, w.Body.String())
	}
	entries, _ = authelia.ListWhitelistIPs(configPath)
	if strings.Contains(strings.Join(entries, ","), "10.1.2.3") {
		t.Fatalf("config entry not removed after last rule revoked: %v", entries)
	}

	// Expiry cleanup removes a Synapse-managed IP from the config.
	if _, err := authelia.AddWhitelistIP(configPath, "10.9.9.9"); err != nil {
		t.Fatalf("seed expired IP: %v", err)
	}
	if err := app.database.AddTempAccess(&db.TempAccess{
		IP:                 "10.9.9.9",
		Reason:             "expired",
		AutheliaInstanceID: inst.ID,
		ExpiresAt:          time.Now().Add(-time.Minute),
		CreatedAt:          time.Now().Add(-time.Hour),
		Applied:            true,
	}); err != nil {
		t.Fatalf("seed expired temp rule: %v", err)
	}
	req = authRequest(t, "GET", fmt.Sprintf("/api/authelia/temp-access?instance_id=%d", inst.ID), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list temp access: %d %s", w.Code, w.Body.String())
	}
	entries, _ = authelia.ListWhitelistIPs(configPath)
	if strings.Contains(strings.Join(entries, ","), "10.9.9.9") {
		t.Fatalf("expired rule IP still in config: %v", entries)
	}
	if !strings.Contains(w.Body.String(), `"status":"expired"`) {
		t.Fatalf("expired rule not marked expired: %s", w.Body.String())
	}
}

func decodeInviteJSON(t *testing.T, raw []byte) struct {
	Code               string   `json:"code"`
	AutheliaInstanceID int64    `json:"authelia_instance_id"`
	AutheliaGroups     []string `json:"authelia_groups"`
} {
	t.Helper()
	var inv struct {
		Code               string   `json:"code"`
		AutheliaInstanceID int64    `json:"authelia_instance_id"`
		AutheliaGroups     []string `json:"authelia_groups"`
	}
	if err := json.Unmarshal(raw, &inv); err != nil {
		t.Fatalf("decode invite: %v (%s)", err, string(raw))
	}
	return inv
}

func readAutheliaGroups(t *testing.T, usersPath, username string) []string {
	t.Helper()
	data, err := os.ReadFile(usersPath)
	if err != nil {
		t.Fatalf("read users db: %v", err)
	}
	var doc struct {
		Users map[string]struct {
			Groups []string `yaml:"groups"`
		} `yaml:"users"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse users db: %v", err)
	}
	user, ok := doc.Users[username]
	if !ok {
		t.Fatalf("user %q missing from users db:\n%s", username, string(data))
	}
	return user.Groups
}

func hasGroup(groups []string, want string) bool {
	for _, g := range groups {
		if g == want {
			return true
		}
	}
	return false
}

func TestCreateInvite_DefaultsToAutheliaAndNormalGroup(t *testing.T) {
	app, r := setupTest(t)
	inst, _, usersPath := createAutheliaTestInstance(t, app)
	adminSID := createTestSession(t, app)

	req := authRequest(t, "POST", "/api/invites", `{"note":"automatic"}`, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create invite: %d %s", w.Code, w.Body.String())
	}
	inv := decodeInviteJSON(t, w.Body.Bytes())
	if inv.AutheliaInstanceID != inst.ID {
		t.Fatalf("default authelia_instance_id = %d, want %d", inv.AutheliaInstanceID, inst.ID)
	}
	if len(inv.AutheliaGroups) != 1 || inv.AutheliaGroups[0] != "users" {
		t.Fatalf("default authelia_groups = %v, want [users]", inv.AutheliaGroups)
	}

	// Public invite info reports the same defaults.
	req = httptest.NewRequest("GET", "/api/auth/invites/"+inv.Code, nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("invite info: %d %s", w.Code, w.Body.String())
	}
	info := decodeInviteJSON(t, w.Body.Bytes())
	if info.AutheliaInstanceID != inst.ID || len(info.AutheliaGroups) != 1 || info.AutheliaGroups[0] != "users" {
		t.Fatalf("invite info defaults = %+v", info)
	}

	// Registration without a code is rejected and provisions nothing.
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(`{"username":"nobody","password":"password123","email":"nobody@example.com"}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code < 400 || w.Code >= 500 {
		t.Fatalf("register without code: expected 4xx, got %d: %s", w.Code, w.Body.String())
	}
	if exists, err := authelia.UserExists(inst.ConfigPath, "nobody"); err != nil || exists {
		t.Fatalf("nobody should not exist in Authelia: exists=%v err=%v", exists, err)
	}

	// A nonexistent code is rejected and provisions nothing.
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(`{"code":"does-not-exist","username":"ghost","password":"password123","email":"ghost@example.com"}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code < 400 || w.Code >= 500 {
		t.Fatalf("register with bad code: expected 4xx, got %d: %s", w.Code, w.Body.String())
	}
	if exists, err := authelia.UserExists(inst.ConfigPath, "ghost"); err != nil || exists {
		t.Fatalf("ghost should not exist in Authelia: exists=%v err=%v", exists, err)
	}

	// Valid invite creates a non-admin local user and a normal Authelia user.
	regBody := fmt.Sprintf(`{"code":%q,"username":"invitee","password":"password123","email":"invitee@example.com"}`, inv.Code)
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(regBody))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register with invite: %d %s", w.Code, w.Body.String())
	}
	u, err := app.database.GetAdminUser("invitee")
	if err != nil || u == nil {
		t.Fatalf("local invitee missing: %v", err)
	}
	if u.IsAdmin {
		t.Fatalf("invitee should be non-admin: %+v", u)
	}
	if exists, err := authelia.UserExists(inst.ConfigPath, "invitee"); err != nil || !exists {
		t.Fatalf("invitee missing from Authelia: exists=%v err=%v", exists, err)
	}
	userDBData, err := os.ReadFile(usersPath)
	if err != nil {
		t.Fatalf("read users db: %v", err)
	}
	userDBText := string(userDBData)
	for _, want := range []string{"invitee:", "invitee@example.com", "- users", "$argon2id$"} {
		if !strings.Contains(userDBText, want) {
			t.Fatalf("Authelia users db missing %q:\n%s", want, userDBText)
		}
	}
	groups := readAutheliaGroups(t, usersPath, "invitee")
	if !hasGroup(groups, "users") || hasGroup(groups, "admins") {
		t.Fatalf("invitee groups = %v, want users without admins", groups)
	}

	// The invite is single-use.
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(`{"code":%q,"username":"invitee2","password":"password123"}`, inv.Code)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("reused invite: expected 400, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateInvite_ExplicitZeroStaysLocalOnly(t *testing.T) {
	app, r := setupTest(t)
	inst, _, usersPath := createAutheliaTestInstance(t, app)
	adminSID := createTestSession(t, app)

	req := authRequest(t, "POST", "/api/invites", `{"note":"local","authelia_instance_id":0}`, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create local invite: %d %s", w.Code, w.Body.String())
	}
	inv := decodeInviteJSON(t, w.Body.Bytes())
	if inv.AutheliaInstanceID != 0 {
		t.Fatalf("explicit zero authelia_instance_id = %d, want 0", inv.AutheliaInstanceID)
	}

	regBody := fmt.Sprintf(`{"code":%q,"username":"localonly","password":"password123","email":"localonly@example.com"}`, inv.Code)
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(regBody))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register local invite: %d %s", w.Code, w.Body.String())
	}
	u, err := app.database.GetAdminUser("localonly")
	if err != nil || u == nil || u.IsAdmin {
		t.Fatalf("localonly user = %+v, %v", u, err)
	}
	if exists, err := authelia.UserExists(inst.ConfigPath, "localonly"); err != nil || exists {
		t.Fatalf("localonly should not exist in Authelia: exists=%v err=%v", exists, err)
	}
	userDBData, _ := os.ReadFile(usersPath)
	if strings.Contains(string(userDBData), "localonly:") {
		t.Fatalf("localonly leaked into Authelia users db:\n%s", string(userDBData))
	}
}

func TestAdminCreateUser_DefaultAutheliaGroup(t *testing.T) {
	app, r := setupTest(t)
	inst, _, usersPath := createAutheliaTestInstance(t, app)
	adminSID := createTestSession(t, app)

	body := fmt.Sprintf(`{"username":"dave","password":"password123","email":"dave@example.com","is_admin":false,"authelia_instance_id":%d}`, inst.ID)
	req := authRequest(t, "POST", "/api/users", body, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create user dave: %d %s", w.Code, w.Body.String())
	}
	if exists, err := authelia.UserExists(inst.ConfigPath, "dave"); err != nil || !exists {
		t.Fatalf("dave missing from Authelia: exists=%v err=%v", exists, err)
	}
	groups := readAutheliaGroups(t, usersPath, "dave")
	if len(groups) != 1 || groups[0] != "users" {
		t.Fatalf("dave groups = %v, want [users]", groups)
	}
}
