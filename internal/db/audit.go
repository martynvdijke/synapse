package db

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// auditTimeLayout is a fixed-width UTC timestamp layout. Fixed width keeps
// lexicographic ordering in SQLite identical to chronological ordering.
const auditTimeLayout = "2006-01-02T15:04:05.000000000Z"

// AuditEntry is one append-only audit trail row. Actor fields are snapshots
// taken at write time so they survive account renames and deletions.
type AuditEntry struct {
	ID            int64  `json:"id"`
	CreatedAt     string `json:"created_at"`
	ActorType     string `json:"actor_type"`
	ActorID       string `json:"actor_id"`
	ActorUsername string `json:"actor_username"`
	ActorRole     string `json:"actor_role"`
	AuthMethod    string `json:"auth_method"`
	IP            string `json:"ip"`
	UserAgent     string `json:"user_agent"`
	Action        string `json:"action"`
	EntityType    string `json:"entity_type"`
	EntityID      string `json:"entity_id"`
	Summary       string `json:"summary"`
	Metadata      string `json:"metadata"`
	Outcome       string `json:"outcome"`
	HTTPStatus    int    `json:"http_status"`
}

// AuditFilter narrows ListAudit. Zero values mean "no filter".
type AuditFilter struct {
	Actor      string
	Action     string
	EntityType string
	EntityID   string
	IP         string
	Outcome    string
	From       *time.Time
	To         *time.Time
	Limit      int
	Offset     int
}

func (db *DB) createAuditTable() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS audit_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at TEXT NOT NULL,
			actor_type TEXT NOT NULL DEFAULT 'anonymous',
			actor_id TEXT NOT NULL DEFAULT '',
			actor_username TEXT NOT NULL DEFAULT '',
			actor_role TEXT NOT NULL DEFAULT '',
			auth_method TEXT NOT NULL DEFAULT 'none',
			ip TEXT NOT NULL DEFAULT '',
			user_agent TEXT NOT NULL DEFAULT '',
			action TEXT NOT NULL,
			entity_type TEXT NOT NULL DEFAULT '',
			entity_id TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			metadata TEXT NOT NULL DEFAULT '{}',
			outcome TEXT NOT NULL DEFAULT 'success',
			http_status INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_log_created_at ON audit_log(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_log_actor_username ON audit_log(actor_username)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_log_actor_id ON audit_log(actor_id)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_log_action ON audit_log(action)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_log_entity ON audit_log(entity_type, entity_id)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_log_ip ON audit_log(ip)`,
	}
	for _, stmt := range stmts {
		if _, err := db.rawDB.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// FormatAuditTime renders a timestamp for audit_log storage and filters.
func FormatAuditTime(t time.Time) string {
	return t.UTC().Format(auditTimeLayout)
}

func clampAuditField(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// RecordAudit appends an audit row. It is the only write path: rows are never
// updated or deleted by the application.
func (db *DB) RecordAudit(e *AuditEntry) (int64, error) {
	if e == nil {
		return 0, fmt.Errorf("nil audit entry")
	}
	if strings.TrimSpace(e.CreatedAt) == "" {
		e.CreatedAt = FormatAuditTime(time.Now())
	}
	if strings.TrimSpace(e.ActorType) == "" {
		e.ActorType = "anonymous"
	}
	if strings.TrimSpace(e.AuthMethod) == "" {
		e.AuthMethod = "none"
	}
	if strings.TrimSpace(e.Action) == "" {
		e.Action = "unknown"
	}
	if strings.TrimSpace(e.Outcome) == "" {
		e.Outcome = "success"
	}
	if strings.TrimSpace(e.Metadata) == "" || !json.Valid([]byte(e.Metadata)) {
		e.Metadata = "{}"
	}

	e.ActorType = clampAuditField(e.ActorType, 32)
	e.ActorID = clampAuditField(e.ActorID, 128)
	e.ActorUsername = clampAuditField(e.ActorUsername, 256)
	e.ActorRole = clampAuditField(e.ActorRole, 64)
	e.AuthMethod = clampAuditField(e.AuthMethod, 32)
	e.IP = clampAuditField(e.IP, 128)
	e.UserAgent = clampAuditField(e.UserAgent, 512)
	e.Action = clampAuditField(e.Action, 128)
	e.EntityType = clampAuditField(e.EntityType, 64)
	e.EntityID = clampAuditField(e.EntityID, 128)
	e.Summary = clampAuditField(e.Summary, 1000)
	e.Outcome = clampAuditField(e.Outcome, 32)

	res, err := db.rawDB.Exec(
		`INSERT INTO audit_log (
			created_at, actor_type, actor_id, actor_username, actor_role,
			auth_method, ip, user_agent, action, entity_type, entity_id,
			summary, metadata, outcome, http_status
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.CreatedAt, e.ActorType, e.ActorID, e.ActorUsername, e.ActorRole,
		e.AuthMethod, e.IP, e.UserAgent, e.Action, e.EntityType, e.EntityID,
		e.Summary, e.Metadata, e.Outcome, e.HTTPStatus,
	)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	e.ID = id
	return id, nil
}

func escapeAuditLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// ListAudit returns matching rows newest first plus the total match count.
func (db *DB) ListAudit(f AuditFilter) ([]AuditEntry, int, error) {
	var where []string
	var args []any

	if v := strings.TrimSpace(f.Actor); v != "" {
		where = append(where, `(actor_username LIKE ? ESCAPE '\' OR actor_id = ? OR actor_type = ?)`)
		args = append(args, "%"+escapeAuditLike(v)+"%", v, strings.ToLower(v))
	}
	if v := strings.TrimSpace(f.Action); v != "" {
		if strings.HasSuffix(v, "*") {
			where = append(where, `action LIKE ? ESCAPE '\'`)
			args = append(args, escapeAuditLike(strings.TrimSuffix(v, "*"))+"%")
		} else {
			where = append(where, `action = ?`)
			args = append(args, v)
		}
	}
	if v := strings.TrimSpace(f.EntityType); v != "" {
		where = append(where, `entity_type = ?`)
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.EntityID); v != "" {
		where = append(where, `entity_id = ?`)
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.IP); v != "" {
		where = append(where, `ip = ?`)
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Outcome); v != "" {
		where = append(where, `outcome = ?`)
		args = append(args, v)
	}
	if f.From != nil {
		where = append(where, `created_at >= ?`)
		args = append(args, FormatAuditTime(*f.From))
	}
	if f.To != nil {
		where = append(where, `created_at <= ?`)
		args = append(args, FormatAuditTime(*f.To))
	}

	clause := ""
	if len(where) > 0 {
		clause = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	if err := db.rawDB.QueryRow(`SELECT COUNT(*) FROM audit_log`+clause, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	rows, err := db.rawDB.Query(
		`SELECT id, created_at, actor_type, actor_id, actor_username, actor_role,
			auth_method, ip, user_agent, action, entity_type, entity_id,
			summary, metadata, outcome, http_status
		FROM audit_log`+clause+` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`,
		append(args, limit, offset)...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	entries := make([]AuditEntry, 0)
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(
			&e.ID, &e.CreatedAt, &e.ActorType, &e.ActorID, &e.ActorUsername, &e.ActorRole,
			&e.AuthMethod, &e.IP, &e.UserAgent, &e.Action, &e.EntityType, &e.EntityID,
			&e.Summary, &e.Metadata, &e.Outcome, &e.HTTPStatus,
		); err != nil {
			return nil, 0, err
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return entries, total, nil
}
