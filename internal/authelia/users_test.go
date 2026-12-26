package authelia

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/argon2"
	"gopkg.in/yaml.v3"
)

const testUsersConfig = `authentication_backend:
  file:
    path: %USERS%
    password:
      algorithm: argon2id
      iterations: 1
      salt_length: 16
      parallelism: 1
      memory: 4

access_control:
  default_policy: deny
  rules:
    - domain: "*.example.com"
      policy: one_factor
`

const testUsersDB = `users:
  existing:
    password: "$argon2id$v=19$m=4096,t=1,p=1$c2FsdA$aGFzaA"
    displayname: Existing User
    email: existing@example.com
    groups:
      - admins
    custom_field: keep-me
`

func writeUsersFixture(t *testing.T) (configPath, usersPath string) {
	t.Helper()
	dir := t.TempDir()
	usersPath = filepath.Join(dir, "users_database.yml")
	if err := os.WriteFile(usersPath, []byte(testUsersDB), 0644); err != nil {
		t.Fatalf("write users db: %v", err)
	}
	configPath = filepath.Join(dir, "configuration.yml")
	cfg := strings.ReplaceAll(testUsersConfig, "%USERS%", usersPath)
	if err := os.WriteFile(configPath, []byte(cfg), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return configPath, usersPath
}

func parseUsersDB(t *testing.T, usersPath string) map[string]map[string]any {
	t.Helper()
	data, err := os.ReadFile(usersPath)
	if err != nil {
		t.Fatalf("read users db: %v", err)
	}
	var parsed struct {
		Users map[string]map[string]any `yaml:"users"`
	}
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parse users db: %v", err)
	}
	return parsed.Users
}

func TestCreateAutheliaUser_HashesAndPreservesExisting(t *testing.T) {
	configPath, usersPath := writeUsersFixture(t)

	user, err := CreateAutheliaUser(configPath, AutheliaUser{
		Username: "alice",
		Email:    "alice@example.com",
		Groups:   []string{"users", "media"},
	}, "correct-horse-battery")
	if err != nil {
		t.Fatalf("CreateAutheliaUser: %v", err)
	}
	if !strings.HasPrefix(user.Password, "$argon2id$v=19$m=4096,t=1,p=1$") {
		t.Fatalf("unexpected hash format: %s", user.Password)
	}

	users := parseUsersDB(t, usersPath)
	if _, ok := users["existing"]; !ok {
		t.Fatal("existing user was removed")
	}
	if users["existing"]["custom_field"] != "keep-me" {
		t.Fatalf("unknown existing field lost: %v", users["existing"])
	}
	alice, ok := users["alice"]
	if !ok {
		t.Fatal("new user missing")
	}
	if alice["email"] != "alice@example.com" || alice["displayname"] != "alice" {
		t.Fatalf("unexpected fields: %v", alice)
	}

	parts := strings.Split(user.Password, "$")
	if len(parts) != 6 {
		t.Fatalf("expected 6 hash sections, got %d", len(parts))
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		t.Fatalf("decode salt: %v", err)
	}
	wantHash, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		t.Fatalf("decode hash: %v", err)
	}
	gotHash := argon2.IDKey([]byte("correct-horse-battery"), salt, 1, 4*1024, 1, uint32(len(wantHash)))
	if string(gotHash) != string(wantHash) {
		t.Fatal("argon2id hash does not verify")
	}

	if exists, err := UserExists(configPath, "alice"); err != nil || !exists {
		t.Fatalf("UserExists(alice) = %v, %v", exists, err)
	}
	if exists, err := UserExists(configPath, "nobody"); err != nil || exists {
		t.Fatalf("UserExists(nobody) = %v, %v", exists, err)
	}
	names, err := ListUsers(configPath)
	if err != nil || len(names) != 2 {
		t.Fatalf("ListUsers = %v, %v", names, err)
	}
}

func TestCreateAutheliaUser_DuplicateRejected(t *testing.T) {
	configPath, _ := writeUsersFixture(t)
	if _, err := CreateAutheliaUser(configPath, AutheliaUser{Username: "existing"}, "password123"); !errors.Is(err, ErrUserExists) {
		t.Fatalf("expected ErrUserExists, got %v", err)
	}
}

func TestResolveUsersPath_SiblingMountFallback(t *testing.T) {
	dir := t.TempDir()
	usersPath := filepath.Join(dir, "users_database.yml")
	if err := os.WriteFile(usersPath, []byte(testUsersDB), 0644); err != nil {
		t.Fatalf("write users db: %v", err)
	}
	configPath := filepath.Join(dir, "configuration.yml")
	cfg := strings.ReplaceAll(testUsersConfig, "%USERS%", "/config/users_database.yml")
	if err := os.WriteFile(configPath, []byte(cfg), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	got, err := ResolveUsersPath(configPath)
	if err != nil {
		t.Fatalf("ResolveUsersPath: %v", err)
	}
	if got != usersPath {
		t.Fatalf("resolved %q, want sibling %q", got, usersPath)
	}
}

func TestHashPasswordRejectsUnsupportedAlgorithm(t *testing.T) {
	_, err := HashPassword("password", PasswordPolicy{Algorithm: "sha1"})
	if err == nil {
		t.Fatal("expected unsupported algorithm error")
	}
}
