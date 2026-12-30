package db

import (
	"strings"
	"testing"
	"time"
)

func TestEmailVerificationLifecycle(t *testing.T) {
	database := setupTestDB(t)
	userID, err := database.CreateUnverifiedUser("verifyuser", "hash", "Verify@Example.com", false)
	if err != nil {
		t.Fatalf("create unverified user: %v", err)
	}

	first, err := database.CreateEmailVerification(userID, "Verify@Example.com")
	if err != nil {
		t.Fatalf("create first token: %v", err)
	}
	if len(first) < 32 {
		t.Fatalf("token too short: %q", first)
	}
	// Only the SHA-256 hash is stored.
	var storedHash, storedEmail string
	if err := database.rawDB.QueryRow(
		`SELECT token_hash, email FROM email_verifications WHERE user_id = ?`, userID,
	).Scan(&storedHash, &storedEmail); err != nil {
		t.Fatalf("read stored token: %v", err)
	}
	if storedHash == first || strings.Contains(first, storedHash) {
		t.Fatal("plaintext token stored in database")
	}
	if storedHash != HashToken(first) {
		t.Fatalf("stored hash = %q, want %q", storedHash, HashToken(first))
	}
	if storedEmail != "verify@example.com" {
		t.Fatalf("stored email = %q", storedEmail)
	}

	// A new token invalidates the previous unused token for the user.
	second, err := database.CreateEmailVerification(userID, "verify@example.com")
	if err != nil {
		t.Fatalf("create second token: %v", err)
	}
	if _, err := database.ConsumeEmailVerification(first); err != ErrInvalidVerificationToken {
		t.Fatalf("old token consume err = %v, want invalid", err)
	}
	var count int
	if err := database.rawDB.QueryRow(`SELECT COUNT(*) FROM email_verifications WHERE user_id = ?`, userID).Scan(&count); err != nil {
		t.Fatalf("count tokens: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected previous unused tokens deleted, count=%d", count)
	}

	// Consuming the current token verifies the user and is single-use.
	ev, err := database.ConsumeEmailVerification(second)
	if err != nil {
		t.Fatalf("consume valid token: %v", err)
	}
	if ev.UserID != userID || ev.Email != "verify@example.com" || ev.VerifiedAt == nil {
		t.Fatalf("verification = %+v", ev)
	}
	u, _ := database.GetAdminUserByID(userID)
	if u == nil || !u.EmailVerified {
		t.Fatalf("user not marked verified: %+v", u)
	}
	if _, err := database.ConsumeEmailVerification(second); err != ErrInvalidVerificationToken {
		t.Fatalf("reused token err = %v, want invalid", err)
	}
}

func TestEmailVerificationExpiredAndUnknown(t *testing.T) {
	database := setupTestDB(t)
	userID, err := database.CreateUnverifiedUser("expireduser", "hash", "expired@example.com", false)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token := "expired-token"
	now := time.Now().UTC()
	if _, err := database.rawDB.Exec(
		`INSERT INTO email_verifications (user_id, email, token_hash, expires_at, created_at, verified_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		userID, "expired@example.com", HashToken(token),
		now.Add(-time.Minute).Format(time.RFC3339), now.Add(-24*time.Hour).Format(time.RFC3339), nil,
	); err != nil {
		t.Fatalf("seed expired token: %v", err)
	}
	if _, err := database.ConsumeEmailVerification(token); err != ErrInvalidVerificationToken {
		t.Fatalf("expired token err = %v, want invalid", err)
	}
	u, _ := database.GetAdminUserByID(userID)
	if u == nil || u.EmailVerified {
		t.Fatalf("expired token must not verify user: %+v", u)
	}
	if _, err := database.ConsumeEmailVerification("does-not-exist"); err != ErrInvalidVerificationToken {
		t.Fatalf("unknown token err = %v, want invalid", err)
	}
	if _, err := database.ConsumeEmailVerification(""); err != ErrInvalidVerificationToken {
		t.Fatalf("empty token err = %v, want invalid", err)
	}
}
