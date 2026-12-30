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
	req = authRequest(t, "POST", "/api/auth/register", fmt.Sprintf(`{"code":%q,"username":"revokeduser","password":"password123","email":"revokeduser@example.com"}`, timed["code"]), "")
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
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(`{"code":%q,"username":"bob2","password":"password123","email":"bob2@example.com"}`, code)))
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
	req := httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(`{"code":"expired-code","username":"someone","password":"password123","email":"someone@example.com"}`))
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
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(`{"code":%q,"username":"admin","password":"password123","email":"admin@example.com"}`, code)))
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
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(`{"code":%q,"username":"newuser","password":"password123","email":"newuser@example.com"}`, code)))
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
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(`{"code":%q,"username":"invitee2","password":"password123","email":"invitee2@example.com"}`, inv.Code)))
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

func createUnverifiedSession(t *testing.T, app *App, username, email string) (string, int64) {
	t.Helper()
	uid, err := app.database.CreateUnverifiedUser(username, "$2a$10$dummyhashnotusedfortest", email, false)
	if err != nil {
		t.Fatalf("create unverified user %s: %v", username, err)
	}
	sid := generateSessionID()
	if _, err := app.database.CreateSession(sid, uid, false, "", nil, time.Hour); err != nil {
		t.Fatalf("create session for %s: %v", username, err)
	}
	return sid, uid
}

func extractLinkToken(t *testing.T, body, marker string) string {
	t.Helper()
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("link marker %q missing from email body:\n%s", marker, body)
	}
	rest := body[i+len(marker):]
	if j := strings.IndexAny(rest, "\r\n \"<>"); j >= 0 {
		rest = rest[:j]
	}
	if rest == "" {
		t.Fatalf("empty token after marker %q in:\n%s", marker, body)
	}
	return rest
}

func sessionCookieFromRecorder(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	for _, ck := range w.Result().Cookies() {
		if ck.Name == "session" && ck.Value != "" {
			return ck.Value
		}
	}
	t.Fatalf("no session cookie in response (headers: %v)", w.Header())
	return ""
}

func TestCreateInviteEmailSuccessAndResend(t *testing.T) {
	app, r := setupTest(t)
	srv := startTestSMTPServer(t)
	configureTestSMTP(t, app, srv.host, srv.port, "https://synapse.example.com/")
	adminSID := createTestSession(t, app)

	body := `{"note":"welcome aboard","duration":"7d","email":"Invitee@Example.COM"}`
	req := authRequest(t, "POST", "/api/invites", body, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create invite with email: %d %s", w.Code, w.Body.String())
	}
	var inv map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &inv); err != nil {
		t.Fatalf("decode invite: %v", err)
	}
	if inv["recipient_email"] != "invitee@example.com" {
		t.Fatalf("recipient_email = %v", inv["recipient_email"])
	}
	if inv["email_sent"] != true {
		t.Fatalf("email_sent = %v, email_error = %v", inv["email_sent"], inv["email_error"])
	}
	if _, ok := inv["email_sent_at"].(string); !ok || inv["email_sent_at"] == "" {
		t.Fatalf("email_sent_at missing: %v", inv["email_sent_at"])
	}
	if _, hasErr := inv["email_error"]; hasErr {
		t.Fatalf("unexpected email_error on success: %v", inv["email_error"])
	}
	code := inv["code"].(string)
	id := int64(inv["id"].(float64))

	msg := srv.nextMessage(t)
	if msg.To != "invitee@example.com" {
		t.Fatalf("invite recipient = %q", msg.To)
	}
	wantLink := "https://synapse.example.com/register?code=" + code
	if !strings.Contains(msg.Body(), wantLink) {
		t.Fatalf("invite email missing link %q:\n%s", wantLink, msg.Body())
	}
	if strings.Contains(msg.Body(), "https://synapse.example.com//register") {
		t.Fatalf("invite link has double slash:\n%s", msg.Body())
	}
	if !strings.Contains(msg.Body(), code) || !strings.Contains(msg.Body(), "welcome aboard") {
		t.Fatalf("invite email missing code/note:\n%s", msg.Body())
	}
	if !strings.Contains(msg.Body(), "Expires:") {
		t.Fatalf("invite email missing expiry:\n%s", msg.Body())
	}

	// List exposes recipient email and delivery timestamp.
	req = authRequest(t, "GET", "/api/invites", "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list invites: %d", w.Code)
	}
	var list []map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	var found map[string]any
	for _, item := range list {
		if int64(item["id"].(float64)) == id {
			found = item
		}
	}
	if found == nil || found["recipient_email"] != "invitee@example.com" || found["email_sent_at"] == nil || found["email_sent"] != true {
		t.Fatalf("listed invite = %v", found)
	}

	// Resend updates the timestamp and sends again.
	beforeSentAt := found["email_sent_at"].(string)
	req = authRequest(t, "POST", fmt.Sprintf("/api/invites/%d/send-email", id), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("resend invite email: %d %s", w.Code, w.Body.String())
	}
	var resent map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resent)
	if resent["email_sent"] != true || resent["code"] != code || resent["recipient_email"] != "invitee@example.com" {
		t.Fatalf("resend response = %v", resent)
	}
	if resent["email_sent_at"] == beforeSentAt {
		t.Fatalf("email_sent_at was not updated: %v", resent["email_sent_at"])
	}
	msg2 := srv.nextMessage(t)
	if msg2.To != "invitee@example.com" || !strings.Contains(msg2.Body(), wantLink) {
		t.Fatalf("resend message = to %q body %q", msg2.To, msg2.Body())
	}

	// Non-admin cannot send invite email.
	nonAdminSID, _ := createNonAdminSession(t, app, "notadmin-invite")
	req = authRequest(t, "POST", fmt.Sprintf("/api/invites/%d/send-email", id), "", nonAdminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-admin send-email: expected 403, got %d: %s", w.Code, w.Body.String())
	}

	// Invite without recipient -> 400; missing invite -> 404.
	req = authRequest(t, "POST", "/api/invites", `{"note":"no recipient"}`, adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var noEmailInv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &noEmailInv)
	var noEmailID int64
	if v, ok := noEmailInv["id"].(float64); ok {
		noEmailID = int64(v)
	}
	if noEmailID == 0 {
		// Invite creation may have failed only if fake server issue; create directly.
		id2, err := app.database.CreateInviteCode(&db.InviteCode{Code: "direct-none", CreatedAt: time.Now()})
		if err != nil {
			t.Fatalf("create direct invite: %v", err)
		}
		noEmailID = id2
	}
	req = authRequest(t, "POST", fmt.Sprintf("/api/invites/%d/send-email", noEmailID), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("send-email without recipient: expected 400, got %d: %s", w.Code, w.Body.String())
	}
	req = authRequest(t, "POST", "/api/invites/999999/send-email", "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("send-email missing invite: expected 404, got %d: %s", w.Code, w.Body.String())
	}

	// Inactive invite -> 400.
	if err := app.database.RevokeInviteCode(id); err != nil {
		t.Fatalf("revoke invite: %v", err)
	}
	req = authRequest(t, "POST", fmt.Sprintf("/api/invites/%d/send-email", id), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("send-email inactive invite: expected 400, got %d: %s", w.Code, w.Body.String())
	}

	// SMTP failure on create still creates the invite and reports error.
	host, port := unusedTestPort(t)
	configureTestSMTP(t, app, host, port, "https://synapse.example.com")
	req = authRequest(t, "POST", "/api/invites", `{"email":"fail@example.com","note":"fail"}`, adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create invite with SMTP failure: %d %s", w.Code, w.Body.String())
	}
	var failedInv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &failedInv)
	if failedInv["email_sent"] != false {
		t.Fatalf("email_sent should be false: %v", failedInv)
	}
	if errStr, _ := failedInv["email_error"].(string); errStr == "" {
		t.Fatalf("expected email_error, got %v", failedInv)
	}
	if _, ok := failedInv["email_sent_at"]; ok {
		t.Fatalf("email_sent_at should be absent on failure: %v", failedInv)
	}
	stored, _ := app.database.GetInviteCodeByID(int64(failedInv["id"].(float64)))
	if stored == nil || stored.RecipientEmail != "fail@example.com" || stored.EmailSentAt != nil {
		t.Fatalf("stored failed invite = %+v", stored)
	}

	// Resend with SMTP failure -> 502 and timestamp unchanged.
	req = authRequest(t, "POST", fmt.Sprintf("/api/invites/%d/send-email", int64(failedInv["id"].(float64))), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("send-email SMTP failure: expected 502, got %d: %s", w.Code, w.Body.String())
	}
	stored, _ = app.database.GetInviteCodeByID(int64(failedInv["id"].(float64)))
	if stored == nil || stored.EmailSentAt != nil {
		t.Fatalf("failed resend must not set email_sent_at: %+v", stored)
	}
}

func TestInviteEmailDisabledAndValidation(t *testing.T) {
	app, r := setupTest(t)
	adminSID := createTestSession(t, app)

	// Invalid email rejected.
	req := authRequest(t, "POST", "/api/invites", `{"email":"not-an-email"}`, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid invite email: expected 400, got %d: %s", w.Code, w.Body.String())
	}

	// SMTP disabled: invite still created with email_sent false and error.
	req = authRequest(t, "POST", "/api/invites", `{"email":"  Person@Example.COM  ","note":"disabled"}`, adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create invite disabled SMTP: %d %s", w.Code, w.Body.String())
	}
	var inv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &inv)
	if inv["recipient_email"] != "person@example.com" {
		t.Fatalf("normalized recipient = %v", inv["recipient_email"])
	}
	if inv["email_sent"] != false {
		t.Fatalf("email_sent = %v", inv["email_sent"])
	}
	if errStr, _ := inv["email_error"].(string); errStr == "" {
		t.Fatal("expected email_error when SMTP disabled")
	}
	if _, ok := inv["email_sent_at"]; ok {
		t.Fatalf("email_sent_at should be absent: %v", inv)
	}

	// Resend disabled -> 400.
	req = authRequest(t, "POST", fmt.Sprintf("/api/invites/%d/send-email", int64(inv["id"].(float64))), "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("send-email disabled SMTP: expected 400, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRegisterWithInvite_EmailMismatchAndRequired(t *testing.T) {
	app, r := setupTest(t)
	adminSID := createTestSession(t, app)

	req := authRequest(t, "POST", "/api/invites", `{"email":"Invitee@Example.COM","note":"matching"}`, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create invite: %d %s", w.Code, w.Body.String())
	}
	var inv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &inv)
	code := inv["code"].(string)

	// Invite info prefills recipient_email.
	req = httptest.NewRequest("GET", "/api/auth/invites/"+code, nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("invite info: %d %s", w.Code, w.Body.String())
	}
	var info map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &info)
	if info["recipient_email"] != "invitee@example.com" {
		t.Fatalf("invite info recipient_email = %v", info["recipient_email"])
	}

	// Email is required and must look valid.
	for _, body := range []string{
		fmt.Sprintf(`{"code":%q,"username":"bob","password":"password123"}`, code),
		fmt.Sprintf(`{"code":%q,"username":"bob","password":"password123","email":"bad-email"}`, code),
	} {
		req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w = httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("register invalid/missing email %s: expected 400, got %d: %s", body, w.Code, w.Body.String())
		}
	}

	// Mismatched email rejected and invite remains active.
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(
		`{"code":%q,"username":"bob","password":"password123","email":"other@example.com"}`, code)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("mismatched email: expected 400, got %d: %s", w.Code, w.Body.String())
	}
	if u, _ := app.database.GetAdminUser("bob"); u != nil {
		t.Fatalf("user created despite email mismatch: %+v", u)
	}

	// Case-insensitive match succeeds; SMTP disabled -> account still created.
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(
		`{"code":%q,"username":"bob","password":"password123","email":"INVITEE@example.com"}`, code)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("matching registration: %d %s", w.Code, w.Body.String())
	}
	var reg map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &reg)
	if reg["email_verified"] != false || reg["email_verification_sent"] != false {
		t.Fatalf("registration response = %v", reg)
	}
	if errStr, _ := reg["email_verification_error"].(string); errStr == "" {
		t.Fatalf("expected email_verification_error when SMTP disabled: %v", reg)
	}
	bob, err := app.database.GetAdminUser("bob")
	if err != nil || bob == nil || bob.Email != "invitee@example.com" || bob.EmailVerified {
		t.Fatalf("registered bob = %+v, %v", bob, err)
	}
}

func TestRegisterWithInvite_VerificationFlow(t *testing.T) {
	app, r := setupTest(t)
	srv := startTestSMTPServer(t)
	configureTestSMTP(t, app, srv.host, srv.port, "https://synapse.example.com")
	adminSID := createTestSession(t, app)

	req := authRequest(t, "POST", "/api/invites", `{"note":"verify flow"}`, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create invite: %d %s", w.Code, w.Body.String())
	}
	var inv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &inv)
	code := inv["code"].(string)

	regBody := fmt.Sprintf(`{"code":%q,"username":"bob","password":"password123","email":"Bob@Example.COM"}`, code)
	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(regBody))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	var reg map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &reg)
	if reg["status"] != "ok" || reg["email_verified"] != false || reg["email_verification_sent"] != true {
		t.Fatalf("register response = %v", reg)
	}
	if _, hasErr := reg["email_verification_error"]; hasErr {
		t.Fatalf("unexpected email_verification_error: %v", reg)
	}
	sessionCookie := sessionCookieFromRecorder(t, w)

	user, err := app.database.GetAdminUser("bob")
	if err != nil || user == nil || user.Email != "bob@example.com" || user.EmailVerified {
		t.Fatalf("new user = %+v, %v", user, err)
	}

	verifyMsg := srv.nextMessage(t)
	if verifyMsg.To != "bob@example.com" {
		t.Fatalf("verification recipient = %q", verifyMsg.To)
	}
	if !strings.Contains(verifyMsg.Data, "Subject: Verify your Synapse email address") {
		t.Fatalf("verification subject missing:\n%s", verifyMsg.Data)
	}
	token := extractLinkToken(t, verifyMsg.Body(), "https://synapse.example.com/verify-email?token=")

	// /api/auth/me reports unverified for local accounts.
	meReq := authRequest(t, "GET", "/api/auth/me", "", sessionCookie)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, meReq)
	var me map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &me)
	if me["email_verified"] != false || me["email"] != "bob@example.com" {
		t.Fatalf("me before verify = %v", me)
	}

	// Admin user list exposes email_verified.
	req = authRequest(t, "GET", "/api/users", "", adminSID)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var users []map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &users)
	var bobEntry map[string]any
	for _, u := range users {
		if u["username"] == "bob" {
			bobEntry = u
		}
	}
	if bobEntry == nil || bobEntry["email_verified"] != false {
		t.Fatalf("admin user list bob = %v", bobEntry)
	}

	// Invalid token -> exact 400 error.
	req = httptest.NewRequest("POST", "/api/auth/verify-email", strings.NewReader(`{"token":"nope"}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid or expired verification token") {
		t.Fatalf("invalid token: %d %s", w.Code, w.Body.String())
	}

	// Valid token verifies and sends confirmation email.
	req = httptest.NewRequest("POST", "/api/auth/verify-email", strings.NewReader(fmt.Sprintf(`{"token":%q}`, token)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("verify email: %d %s", w.Code, w.Body.String())
	}
	var verifyResp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &verifyResp)
	if verifyResp["status"] != "verified" || verifyResp["email"] != "bob@example.com" || verifyResp["confirmation_email_sent"] != true {
		t.Fatalf("verify response = %v", verifyResp)
	}
	confMsg := srv.nextMessage(t)
	if confMsg.To != "bob@example.com" {
		t.Fatalf("confirmation recipient = %q", confMsg.To)
	}
	if !strings.Contains(confMsg.Data, "Subject: Your Synapse account is confirmed") {
		t.Fatalf("confirmation subject missing:\n%s", confMsg.Data)
	}
	if !strings.Contains(confMsg.Body(), "https://synapse.example.com") {
		t.Fatalf("confirmation missing public link:\n%s", confMsg.Body())
	}
	user, _ = app.database.GetAdminUser("bob")
	if user == nil || !user.EmailVerified {
		t.Fatalf("user not verified after verify: %+v", user)
	}

	// Token is single-use.
	req = httptest.NewRequest("POST", "/api/auth/verify-email", strings.NewReader(fmt.Sprintf(`{"token":%q}`, token)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("reused token: expected 400, got %d: %s", w.Code, w.Body.String())
	}

	// /api/auth/me now reflects verified local account.
	meReq = authRequest(t, "GET", "/api/auth/me", "", sessionCookie)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, meReq)
	me = map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &me)
	if me["email_verified"] != true {
		t.Fatalf("me after verify = %v", me)
	}
}

func TestVerifyEmail_ConfirmationFailureDoesNotRollback(t *testing.T) {
	app, r := setupTest(t)
	srv := startTestSMTPServer(t)
	configureTestSMTP(t, app, srv.host, srv.port, "https://synapse.example.com")
	adminSID := createTestSession(t, app)

	req := authRequest(t, "POST", "/api/invites", `{"note":"confirm failure"}`, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var inv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &inv)
	code := inv["code"].(string)

	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(
		`{"code":%q,"username":"bob","password":"password123","email":"bob@example.com"}`, code)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	msg := srv.nextMessage(t)
	token := extractLinkToken(t, msg.Body(), "https://synapse.example.com/verify-email?token=")

	// Disable SMTP before verification: verification still succeeds.
	if err := app.database.SaveSettingsMap(map[string]string{"smtp_enabled": "false"}); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("POST", "/api/auth/verify-email", strings.NewReader(fmt.Sprintf(`{"token":%q}`, token)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("verify with SMTP disabled: %d %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["status"] != "verified" || resp["confirmation_email_sent"] != false {
		t.Fatalf("verify response = %v", resp)
	}
	if errStr, _ := resp["confirmation_email_error"].(string); errStr == "" {
		t.Fatalf("expected confirmation_email_error: %v", resp)
	}
	user, _ := app.database.GetAdminUser("bob")
	if user == nil || !user.EmailVerified {
		t.Fatalf("verification was rolled back: %+v", user)
	}
}

func TestVerifyEmailResend(t *testing.T) {
	app, r := setupTest(t)
	srv := startTestSMTPServer(t)
	configureTestSMTP(t, app, srv.host, srv.port, "https://synapse.example.com")
	adminSID := createTestSession(t, app)

	req := authRequest(t, "POST", "/api/invites", `{"note":"resend flow"}`, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var inv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &inv)
	code := inv["code"].(string)

	req = httptest.NewRequest("POST", "/api/auth/register", strings.NewReader(fmt.Sprintf(
		`{"code":%q,"username":"bob","password":"password123","email":"bob@example.com"}`, code)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	regSession := sessionCookieFromRecorder(t, w)
	firstMsg := srv.nextMessage(t)
	firstToken := extractLinkToken(t, firstMsg.Body(), "https://synapse.example.com/verify-email?token=")

	// Resend works with a plain session cookie and no bearer token (route is
	// registered directly on the authenticated /api group, not the mutation
	// subgroup).
	req = authRequest(t, "POST", "/api/auth/verify-email/resend", "", regSession)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("resend: %d %s", w.Code, w.Body.String())
	}
	var resendResp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resendResp)
	if resendResp["status"] != "sent" {
		t.Fatalf("resend response = %v", resendResp)
	}
	secondMsg := srv.nextMessage(t)
	secondToken := extractLinkToken(t, secondMsg.Body(), "https://synapse.example.com/verify-email?token=")
	if secondToken == firstToken {
		t.Fatalf("resend returned the same token")
	}

	// Old token was invalidated by the resend.
	req = httptest.NewRequest("POST", "/api/auth/verify-email", strings.NewReader(fmt.Sprintf(`{"token":%q}`, firstToken)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("old token after resend: expected 400, got %d: %s", w.Code, w.Body.String())
	}
	// New token works.
	req = httptest.NewRequest("POST", "/api/auth/verify-email", strings.NewReader(fmt.Sprintf(`{"token":%q}`, secondToken)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("verify resent token: %d %s", w.Code, w.Body.String())
	}
	_ = srv.nextMessage(t) // confirmation

	// Already verified -> already_verified and no new email.
	req = authRequest(t, "POST", "/api/auth/verify-email/resend", "", regSession)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("resend already verified: %d %s", w.Code, w.Body.String())
	}
	resendResp = map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &resendResp)
	if resendResp["status"] != "already_verified" {
		t.Fatalf("resend already verified response = %v", resendResp)
	}
	select {
	case extra := <-srv.messages:
		t.Fatalf("unexpected email after already_verified: %+v", extra)
	case <-time.After(50 * time.Millisecond):
	}

	// Unverified user without email -> 400.
	noEmailSession, _ := createUnverifiedSession(t, app, "resend-noemail", "")
	req = authRequest(t, "POST", "/api/auth/verify-email/resend", "", noEmailSession)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("resend without email: expected 400, got %d: %s", w.Code, w.Body.String())
	}

	// SMTP disabled -> 400.
	disabledSession, _ := createUnverifiedSession(t, app, "resend-disabled", "disabled@example.com")
	if err := app.database.SaveSettingsMap(map[string]string{"smtp_enabled": "false"}); err != nil {
		t.Fatal(err)
	}
	req = authRequest(t, "POST", "/api/auth/verify-email/resend", "", disabledSession)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("resend with SMTP disabled: expected 400, got %d: %s", w.Code, w.Body.String())
	}

	// SMTP delivery failure -> 502.
	host, port := unusedTestPort(t)
	configureTestSMTP(t, app, host, port, "https://synapse.example.com")
	failSession, _ := createUnverifiedSession(t, app, "resend-fail", "fail@example.com")
	req = authRequest(t, "POST", "/api/auth/verify-email/resend", "", failSession)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("resend SMTP failure: expected 502, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAdminCreatedUsersRemainVerified(t *testing.T) {
	app, r := setupTest(t)
	adminSID := createTestSession(t, app)

	req := authRequest(t, "POST", "/api/users", `{"username":"carol","password":"password123","email":"carol@example.com"}`, adminSID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin create user: %d %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	user, _ := resp["user"].(map[string]any)
	if user == nil || user["email_verified"] != true {
		t.Fatalf("admin-created user = %v", user)
	}
	u, _ := app.database.GetAdminUser("carol")
	if u == nil || !u.EmailVerified {
		t.Fatalf("stored carol = %+v", u)
	}
}
