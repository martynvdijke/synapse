package db

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// EmailVerificationTTL is how long a verification link remains valid.
const EmailVerificationTTL = 7 * 24 * time.Hour

// ErrInvalidVerificationToken is returned when a verification token does not
// exist, was already used, or has expired.
var ErrInvalidVerificationToken = errors.New("invalid or expired verification token")

// EmailVerification is a single-use email verification token record. Only the
// SHA-256 hash of the token is stored.
type EmailVerification struct {
	ID         int64
	UserID     int64
	Email      string
	TokenHash  string
	ExpiresAt  time.Time
	CreatedAt  time.Time
	VerifiedAt *time.Time
}

func (db *DB) createEmailVerificationsTable() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS email_verifications (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			email TEXT NOT NULL DEFAULT '',
			token_hash TEXT NOT NULL UNIQUE,
			expires_at DATETIME NOT NULL,
			created_at DATETIME NOT NULL,
			verified_at DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS idx_email_verifications_user ON email_verifications(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_email_verifications_token ON email_verifications(token_hash)`,
	}
	for _, stmt := range stmts {
		if _, err := db.rawDB.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// CreateEmailVerification invalidates any previous unused tokens for the user
// and issues a fresh 7-day token. It returns the plaintext token; only its
// SHA-256 digest is persisted.
func (db *DB) CreateEmailVerification(userID int64, email string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)
	now := time.Now().UTC()
	expiresAt := now.Add(EmailVerificationTTL)

	tx, err := db.rawDB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		`DELETE FROM email_verifications WHERE user_id = ? AND verified_at IS NULL`,
		userID,
	); err != nil {
		return "", err
	}
	if _, err := tx.Exec(
		`INSERT INTO email_verifications (user_id, email, token_hash, expires_at, created_at)
		 VALUES (?, ?, ?, ?, ?)`,
		userID, strings.ToLower(strings.TrimSpace(email)), HashToken(token),
		expiresAt.Format(time.RFC3339), now.Format(time.RFC3339),
	); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return token, nil
}

func parseDBTime(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// ConsumeEmailVerification atomically marks a valid, unused, unexpired token
// as used and sets the owning user's email_verified flag. Consuming is
// single-use: a second call with the same token fails.
func (db *DB) ConsumeEmailVerification(token string) (*EmailVerification, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, ErrInvalidVerificationToken
	}
	tx, err := db.rawDB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var ev EmailVerification
	var expiresAt, createdAt string
	var verifiedAt sql.NullString
	err = tx.QueryRow(
		`SELECT id, user_id, email, token_hash, expires_at, created_at, verified_at
		 FROM email_verifications WHERE token_hash = ?`,
		HashToken(token),
	).Scan(&ev.ID, &ev.UserID, &ev.Email, &ev.TokenHash, &expiresAt, &createdAt, &verifiedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidVerificationToken
	}
	if err != nil {
		return nil, err
	}
	if verifiedAt.Valid {
		return nil, ErrInvalidVerificationToken
	}
	exp, ok := parseDBTime(expiresAt)
	if !ok || !exp.After(time.Now()) {
		return nil, ErrInvalidVerificationToken
	}
	created, ok := parseDBTime(createdAt)
	if !ok {
		created = time.Now()
	}
	ev.ExpiresAt = exp
	ev.CreatedAt = created

	now := time.Now().UTC()
	res, err := tx.Exec(
		`UPDATE email_verifications SET verified_at = ?
		 WHERE id = ? AND verified_at IS NULL`,
		now.Format(time.RFC3339), ev.ID,
	)
	if err != nil {
		return nil, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, ErrInvalidVerificationToken
	}
	if _, err := tx.Exec(`UPDATE admin_users SET email_verified = 1 WHERE id = ?`, ev.UserID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	ev.VerifiedAt = &now
	return &ev, nil
}
