package db

import (
	"database/sql"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func TestOpenMigratesLegacyAdminAndTempAccessTables(t *testing.T) {
	path := t.TempDir() + "/legacy.db"
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE admin_users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		username TEXT NOT NULL UNIQUE,
		password TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create legacy admin_users: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO admin_users (username, password) VALUES ('legacy', 'hash')`); err != nil {
		t.Fatalf("seed legacy admin: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE temp_access (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ip TEXT NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		authelia_instance_id INTEGER DEFAULT 0,
		expires_at DATETIME NOT NULL,
		created_at DATETIME NOT NULL,
		status TEXT NOT NULL DEFAULT 'active'
	)`); err != nil {
		t.Fatalf("create legacy temp_access: %v", err)
	}
	if _, err := raw.Exec(
		`INSERT INTO temp_access (ip, reason, authelia_instance_id, expires_at, created_at, status) VALUES (?, ?, ?, ?, ?, ?)`,
		"10.0.0.1", "legacy", 0, time.Now().Add(time.Hour), time.Now(), "active",
	); err != nil {
		t.Fatalf("seed legacy temp access: %v", err)
	}
	raw.Close()

	database, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	t.Cleanup(func() { database.Close() })

	u, err := database.GetAdminUser("legacy")
	if err != nil || u == nil {
		t.Fatalf("legacy admin lookup: %v, %v", u, err)
	}
	if !u.IsAdmin || u.Email != "" {
		t.Fatalf("legacy admin should be admin with empty email: %+v", u)
	}
	if !u.EmailVerified {
		t.Fatalf("legacy admin should be email-verified: %+v", u)
	}
	users, err := database.ListAdminUsers()
	if err != nil || len(users) != 1 || !users[0].EmailVerified {
		t.Fatalf("ListAdminUsers legacy = %v, %v", users, err)
	}
	rules, err := database.GetTempAccessRules(0)
	if err != nil || len(rules) != 1 || rules[0].Applied {
		t.Fatalf("legacy temp access = %+v, %v", rules, err)
	}
}

func TestOpenMigratesLegacyInviteCodesAndCreatesVerifications(t *testing.T) {
	path := t.TempDir() + "/legacy-invites.db"
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE invite_codes (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		code TEXT NOT NULL UNIQUE,
		created_by INTEGER NOT NULL DEFAULT 0,
		expires_at DATETIME,
		used_at DATETIME,
		used_by INTEGER NOT NULL DEFAULT 0,
		revoked_at DATETIME,
		note TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL,
		authelia_instance_id INTEGER NOT NULL DEFAULT 0,
		authelia_groups_json TEXT NOT NULL DEFAULT '[]'
	)`); err != nil {
		t.Fatalf("create legacy invite_codes: %v", err)
	}
	if _, err := raw.Exec(
		`INSERT INTO invite_codes (code, note, created_at) VALUES ('legacy-code', 'old', ?)`,
		time.Now().UTC().Format(time.RFC3339),
	); err != nil {
		t.Fatalf("seed legacy invite: %v", err)
	}
	raw.Close()

	database, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy invite db: %v", err)
	}
	t.Cleanup(func() { database.Close() })

	inv, err := database.GetInviteCode("legacy-code")
	if err != nil || inv == nil {
		t.Fatalf("legacy invite lookup: %v, %v", inv, err)
	}
	if inv.RecipientEmail != "" || inv.EmailSentAt != nil {
		t.Fatalf("legacy invite unexpected email fields: %+v", inv)
	}
	sentAt := time.Now().UTC().Truncate(time.Second)
	if _, err := database.CreateInviteCode(&InviteCode{
		Code: "new-code", RecipientEmail: "new@example.com", EmailSentAt: &sentAt, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create invite after migration: %v", err)
	}
	got, _ := database.GetInviteCode("new-code")
	if got == nil || got.RecipientEmail != "new@example.com" || got.EmailSentAt == nil {
		t.Fatalf("migrated invite = %+v", got)
	}

	userID, err := database.CreateUnverifiedUser("migr", "hash", "migr@example.com", false)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, err := database.CreateEmailVerification(userID, "migr@example.com")
	if err != nil || token == "" {
		t.Fatalf("email_verifications table not usable: %q, %v", token, err)
	}
}
