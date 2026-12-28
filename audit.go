package main

// Audit trail: append-only account and operation logging.
//
// Explicit, business-rich events are written by handlers via recordAudit.
// A global fallback middleware writes a generic row for any non-GET request
// that finishes without an explicit audit record, so no mutating route can be
// silently unaudited. Secrets are never passed to audit metadata and a
// defensive key filter strips credential-ish keys before persisting.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"synapse/internal/db"
)

const (
	auditActorCtxKey    = "audit_actor"
	auditRecordedCtxKey = "audit_recorded"
	auditMaxStringLen   = 1000
	auditMaxUserAgent   = 256
)

// auditActor is the resolved principal snapshot for a request.
type auditActor struct {
	ActorType     string
	ActorID       string
	ActorUsername string
	ActorRole     string
	AuthMethod    string
}

// auditParams describes one audit event. Zero fields are filled from the
// request (actor, IP, user agent, HTTP status, outcome).
type auditParams struct {
	Action     string
	EntityType string
	EntityID   string
	Summary    string
	Metadata   map[string]any
	Outcome    string
	HTTPStatus int
	Actor      *auditActor
}

func auditEntityID(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

// auditClientIP returns the TCP peer address. Synapse runs gin with
// SetTrustedProxies(nil), so X-Forwarded-For is never trusted here either.
func auditClientIP(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	addr := c.Request.RemoteAddr
	if addr == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

func truncateAuditString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func auditOutcomeForStatus(status int) string {
	switch {
	case status == 0 || (status >= 200 && status < 400):
		return "success"
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "denied"
	default:
		return "failure"
	}
}

// auditSensitiveKey reports whether a metadata key could carry a credential.
// Only key names are inspected; values of safe keys are kept.
func auditSensitiveKey(key string) bool {
	lk := strings.ToLower(strings.TrimSpace(key))
	switch lk {
	case "api_token_id", "token_id", "token_name", "auth_token_id", "invite_id", "id":
		return false
	}
	for _, needle := range []string{
		"password", "passwd", "secret", "token", "apikey", "api_key",
		"authorization", "cookie", "session", "private", "credential",
		"hash", "service_account", "serviceaccount", "vapid", "fcm",
		"bearer", "jwt", "code_verifier",
	} {
		if strings.Contains(lk, needle) {
			return true
		}
	}
	return false
}

// sanitizeAuditMetadata recursively copies safe metadata values, stripping
// credential-bearing keys and bounding string lengths.
func sanitizeAuditMetadata(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if auditSensitiveKey(k) {
				continue
			}
			out[k] = sanitizeAuditMetadata(val)
		}
		return out
	case map[string]string:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if auditSensitiveKey(k) {
				continue
			}
			out[k] = truncateAuditString(val, auditMaxStringLen)
		}
		return out
	case []any:
		out := make([]any, 0, len(t))
		for _, item := range t {
			out = append(out, sanitizeAuditMetadata(item))
		}
		return out
	case []string:
		out := make([]any, 0, len(t))
		for _, item := range t {
			out = append(out, truncateAuditString(item, auditMaxStringLen))
		}
		return out
	case string:
		return truncateAuditString(t, auditMaxStringLen)
	case time.Time:
		return t.UTC().Format(time.RFC3339)
	default:
		return t
	}
}

func (app *App) resolveAuditActor(c *gin.Context) auditActor {
	if c == nil {
		return auditActor{ActorType: "system", AuthMethod: "none"}
	}
	if v, ok := c.Get(auditActorCtxKey); ok {
		if a, ok := v.(auditActor); ok {
			return a
		}
	}

	authMethod := ""
	if v, ok := c.Get("auth_method"); ok {
		authMethod, _ = v.(string)
	}
	if authMethod == "" {
		if _, ok := c.Get("api_token_id"); ok {
			authMethod = "api_token"
		} else if _, err := c.Cookie("session"); err == nil {
			authMethod = "session"
		} else {
			authMethod = "none"
		}
	}

	var uid int64
	if v, ok := c.Get("user_id"); ok {
		uid, _ = v.(int64)
	}
	if uid == 0 {
		if v, ok := c.Get("api_token_owner_id"); ok {
			uid, _ = v.(int64)
		}
	}

	actor := auditActor{ActorType: "anonymous", AuthMethod: authMethod}
	if uid == 0 {
		return actor
	}
	actor.ActorID = strconv.FormatInt(uid, 10)
	actor.ActorType = "user"

	if v, ok := c.Get("audit_username"); ok {
		actor.ActorUsername, _ = v.(string)
	}
	if v, ok := c.Get("audit_role"); ok {
		actor.ActorRole, _ = v.(string)
	}
	if app != nil && app.database != nil && (actor.ActorUsername == "" || actor.ActorRole == "") {
		if u, err := app.database.GetAdminUserByID(uid); err == nil && u != nil {
			if actor.ActorUsername == "" {
				actor.ActorUsername = u.Username
			}
			if actor.ActorRole == "" {
				if u.IsAdmin {
					actor.ActorRole = "admin"
				} else {
					actor.ActorRole = "user"
				}
			}
		}
	}
	if actor.ActorRole == "admin" {
		actor.ActorType = "admin"
	}
	return actor
}

func auditActorLabel(a auditActor) string {
	if a.ActorUsername != "" {
		return a.ActorUsername
	}
	if a.ActorID != "" {
		return "account#" + a.ActorID
	}
	if a.ActorType != "" {
		return a.ActorType
	}
	return "anonymous"
}

// setAuditActorSnapshot pins an explicit principal for the current request,
// used by auth middleware and for events (login/setup/OIDC/register) where
// the actor is known directly by the handler.
func setAuditActorSnapshot(c *gin.Context, a auditActor) {
	if c != nil {
		c.Set(auditActorCtxKey, a)
	}
}

// recordAudit writes one audit row from the request context and marks the
// request as explicitly audited so the fallback middleware stays quiet.
func (app *App) recordAudit(c *gin.Context, p auditParams) {
	if app == nil || app.database == nil || c == nil {
		return
	}
	actor := app.resolveAuditActor(c)
	if p.Actor != nil {
		actor = *p.Actor
	}
	if actor.ActorType == "" {
		actor.ActorType = "anonymous"
	}
	if actor.AuthMethod == "" {
		actor.AuthMethod = "none"
	}

	status := p.HTTPStatus
	if status == 0 {
		status = c.Writer.Status()
	}
	if status == 0 {
		status = http.StatusOK
	}
	outcome := p.Outcome
	if outcome == "" {
		outcome = auditOutcomeForStatus(status)
	}

	meta := make(map[string]any)
	if tokenID, ok := c.Get("api_token_id"); ok {
		meta["api_token_id"] = tokenID
	}
	for k, v := range p.Metadata {
		meta[k] = v
	}
	metaJSON, err := json.Marshal(sanitizeAuditMetadata(meta))
	if err != nil || !json.Valid(metaJSON) {
		metaJSON = []byte("{}")
	}

	summary := strings.TrimSpace(p.Summary)
	if summary == "" {
		summary = auditActorLabel(actor) + " " + p.Action
	}

	entry := &db.AuditEntry{
		CreatedAt:     db.FormatAuditTime(time.Now()),
		ActorType:     actor.ActorType,
		ActorID:       actor.ActorID,
		ActorUsername: actor.ActorUsername,
		ActorRole:     actor.ActorRole,
		AuthMethod:    actor.AuthMethod,
		IP:            auditClientIP(c),
		UserAgent:     truncateAuditString(c.Request.UserAgent(), auditMaxUserAgent),
		Action:        p.Action,
		EntityType:    p.EntityType,
		EntityID:      p.EntityID,
		Summary:       summary,
		Metadata:      string(metaJSON),
		Outcome:       outcome,
		HTTPStatus:    status,
	}
	if _, err := app.database.RecordAudit(entry); err != nil {
		slog.Warn("audit record failed", "action", p.Action, "error", err)
	}
	c.Set(auditRecordedCtxKey, true)
}

// auditMiddleware is the safe fallback: after any non-GET request that did not
// write an explicit audit record, it records the method, route template,
// status, resolved actor and client IP.
func (app *App) auditMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()

		method := strings.ToUpper(c.Request.Method)
		if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
			return
		}
		if _, done := c.Get(auditRecordedCtxKey); done {
			return
		}
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		// MCP logs its write tools (and auth failures) explicitly; skip the
		// generic row so read-only JSON-RPC traffic is not noise.
		if route == "/api/mcp" {
			return
		}

		status := c.Writer.Status()
		if status == 0 {
			status = http.StatusOK
		}
		outcome := auditOutcomeForStatus(status)
		actor := app.resolveAuditActor(c)
		action := "http." + strings.ToLower(method) + "." + route
		summary := auditActorLabel(actor) + " " + method + " " + route + " (" + strconv.Itoa(status) + ")"
		app.recordAudit(c, auditParams{
			Action:     action,
			EntityType: "route",
			EntityID:   route,
			Summary:    summary,
			Metadata:   map[string]any{"method": method, "route": route},
			Outcome:    outcome,
			HTTPStatus: status,
		})
	}
}

func parseAuditTimeParam(raw string, endOfDay bool) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	layouts := []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04"}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			utc := t.UTC()
			return &utc, nil
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", s, time.UTC); err == nil {
		if endOfDay {
			t = t.Add(24*time.Hour - time.Nanosecond)
		}
		return &t, nil
	}
	return nil, errInvalidAuditTime
}

var errInvalidAuditTime = &auditParamError{"invalid timestamp; use YYYY-MM-DD or RFC3339"}

type auditParamError struct{ msg string }

func (e *auditParamError) Error() string { return e.msg }

// AuditLogList is the admin-only audit query API. It returns newest-first
// rows with filters actor, action, entity_type, entity_id, ip, status/outcome,
// from, to plus limit/offset pagination.
func (app *App) AuditLogList(c *gin.Context) {
	f := db.AuditFilter{
		Actor:      c.Query("actor"),
		Action:     c.Query("action"),
		EntityType: c.Query("entity_type"),
		EntityID:   c.Query("entity_id"),
		IP:         c.Query("ip"),
		Outcome:    c.Query("status"),
	}
	if f.Outcome == "" {
		f.Outcome = c.Query("outcome")
	}

	from, err := parseAuditTimeParam(c.Query("from"), false)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid from: " + err.Error()})
		return
	}
	to, err := parseAuditTimeParam(c.Query("to"), true)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to: " + err.Error()})
		return
	}
	f.From = from
	f.To = to

	limit := 100
	if v := strings.TrimSpace(c.Query("limit")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid limit"})
			return
		}
		if n > 500 {
			n = 500
		}
		limit = n
	}
	offset := 0
	if v := strings.TrimSpace(c.Query("offset")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid offset"})
			return
		}
		offset = n
	}
	f.Limit = limit
	f.Offset = offset

	entries, total, err := app.database.ListAudit(f)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if entries == nil {
		entries = []db.AuditEntry{}
	}
	c.JSON(http.StatusOK, gin.H{
		"entries": entries,
		"total":   total,
		"limit":   limit,
		"offset":  offset,
	})
}
