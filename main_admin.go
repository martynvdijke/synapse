package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"

	"synapse/internal/auth"
	"synapse/internal/authelia"
	"synapse/internal/db"
)

// isAdminRequest decides administrator access from the authenticated
// principal. Bearer tokens use their owner's role; OIDC sessions use the
// Authelia groups claim; local sessions use admin_users.is_admin.
func (app *App) isAdminRequest(c *gin.Context) bool {
	if ownerVal, ok := c.Get("api_token_owner_id"); ok {
		if _, hasToken := c.Get("api_token_id"); hasToken {
			ownerID, ok := ownerVal.(int64)
			if !ok {
				return false
			}
			u, err := app.database.GetAdminUserByID(ownerID)
			return err == nil && u != nil && u.IsAdmin
		}
	}
	if sid, err := c.Cookie("session"); err == nil && sid != "" {
		if s, err := app.database.GetSession(sid); err == nil && s != nil {
			if s.OIDC {
				return auth.IsAdminGroup(s.Groups)
			}
			u, err := app.database.GetAdminUserByID(s.UserID)
			return err == nil && u != nil && u.IsAdmin
		}
	}
	return false
}

// requireAdmin aborts with 403 unless the authenticated principal is an admin.
func (app *App) requireAdmin(c *gin.Context) {
	if !app.isAdminRequest(c) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin access required"})
		return
	}
	c.Next()
}

// ParseLooseDuration extends time.ParseDuration with day (d) and week (w)
// units, e.g. "7d", "2w", "1w2d", or ordinary Go durations like "24h".
func parseLooseDuration(input string) (time.Duration, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return 0, errors.New("empty duration")
	}
	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}
	// Parse a sequence of numbers + units such as 7d, 2w, 1w3d12h.
	var total time.Duration
	i := 0
	parsedAny := false
	for i < len(s) {
		start := i
		for i < len(s) && (unicode.IsDigit(rune(s[i])) || s[i] == '.') {
			i++
		}
		if start == i || i >= len(s) {
			return 0, fmt.Errorf("invalid duration %q", input)
		}
		num, err := strconv.ParseFloat(s[start:i], 64)
		if err != nil || num < 0 {
			return 0, fmt.Errorf("invalid duration %q", input)
		}
		unit := s[i]
		i++
		var mult time.Duration
		switch unit {
		case 's':
			mult = time.Second
		case 'm':
			mult = time.Minute
		case 'h':
			mult = time.Hour
		case 'd':
			mult = 24 * time.Hour
		case 'w':
			mult = 7 * 24 * time.Hour
		default:
			return 0, fmt.Errorf("invalid duration unit %q in %q", string(unit), input)
		}
		total += time.Duration(num * float64(mult))
		parsedAny = true
	}
	if !parsedAny || total <= 0 {
		return 0, fmt.Errorf("duration must be positive")
	}
	return total, nil
}

// parseExpiryInput accepts either an RFC3339/local timestamp or a loose
// duration. It returns nil for "never" when both inputs are empty.
func parseExpiryInput(expiresAt, duration string, now time.Time) (*time.Time, error) {
	expiresAt = strings.TrimSpace(expiresAt)
	duration = strings.TrimSpace(duration)
	if expiresAt != "" {
		layouts := []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02"}
		for _, layout := range layouts {
			var t time.Time
			var err error
			if layout == time.RFC3339Nano || layout == time.RFC3339 {
				t, err = time.Parse(layout, expiresAt)
			} else {
				t, err = time.ParseInLocation(layout, expiresAt, time.Local)
			}
			if err == nil {
				if !t.After(now) {
					return nil, errors.New("expiry must be in the future")
				}
				return &t, nil
			}
		}
		return nil, errors.New("invalid expires_at (use RFC3339)")
	}
	if duration != "" {
		if strings.EqualFold(duration, "forever") || strings.EqualFold(duration, "never") {
			return nil, nil
		}
		d, err := parseLooseDuration(duration)
		if err != nil {
			return nil, err
		}
		t := now.Add(d)
		return &t, nil
	}
	return nil, nil
}

func inviteStatus(inv *db.InviteCode, now time.Time) string {
	if inv.UsedAt != nil {
		return "used"
	}
	if inv.RevokedAt != nil {
		return "revoked"
	}
	if inv.ExpiresAt != nil && !inv.ExpiresAt.After(now) {
		return "expired"
	}
	return "active"
}

func generateInviteCode() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// defaultAutheliaInstanceID returns the first enabled Authelia instance, or 0
// when none is configured.
func (app *App) defaultAutheliaInstanceID() int64 {
	instances, err := app.database.GetEnabledAutheliaInstances()
	if err != nil || len(instances) == 0 {
		return 0
	}
	return instances[0].ID
}

// normalizeAutheliaGroups trims, drops empties and deduplicates the groups in
// order. An empty result falls back to the normal non-admin "users" group.
func normalizeAutheliaGroups(groups []string) []string {
	out := make([]string, 0, len(groups))
	seen := make(map[string]struct{}, len(groups))
	for _, group := range groups {
		g := strings.TrimSpace(group)
		if g == "" {
			continue
		}
		if _, ok := seen[g]; ok {
			continue
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	if len(out) == 0 {
		return []string{"users"}
	}
	return out
}

// resolveAutheliaConfigPath picks the target Authelia instance. An explicit
// instance id wins; otherwise the first enabled instance is used, then any
// instance, then the legacy settings path.
func (app *App) resolveAutheliaConfigPath(instanceID int64) (int64, string, error) {
	if instanceID > 0 {
		inst, err := app.database.GetAutheliaInstance(instanceID)
		if err != nil {
			return 0, "", err
		}
		if inst == nil {
			return 0, "", errors.New("authelia instance not found")
		}
		return inst.ID, inst.ConfigPath, nil
	}
	instances, err := app.database.GetEnabledAutheliaInstances()
	if err == nil && len(instances) > 0 {
		return instances[0].ID, instances[0].ConfigPath, nil
	}
	instances, err = app.database.GetAutheliaInstances()
	if err == nil && len(instances) > 0 {
		return instances[0].ID, instances[0].ConfigPath, nil
	}
	if s := app.settings(); s.AutheliaConfigPath != "" {
		return 0, s.AutheliaConfigPath, nil
	}
	return 0, "", errors.New("no Authelia instance configured")
}

type inviteResponse struct {
	db.InviteCode
	Status     string `json:"status"`
	EmailSent  bool   `json:"email_sent"`
	EmailError string `json:"email_error,omitempty"`
}

func toInviteResponse(inv db.InviteCode, now time.Time) inviteResponse {
	return inviteResponse{
		InviteCode: inv,
		Status:     inviteStatus(&inv, now),
		EmailSent:  inv.EmailSentAt != nil,
	}
}

// HandleMe reports the authenticated principal and whether it is an admin.
func (app *App) HandleMe(c *gin.Context) {
	var uid int64
	if v, ok := c.Get("user_id"); ok {
		uid, _ = v.(int64)
	}
	if uid == 0 {
		if v, ok := c.Get("api_token_owner_id"); ok {
			uid, _ = v.(int64)
		}
	}
	resp := gin.H{"id": uid, "is_admin": app.isAdminRequest(c), "oidc": false, "username": "", "email": "", "email_verified": false}
	if u, err := app.database.GetAdminUserByID(uid); err == nil && u != nil {
		resp["username"] = u.Username
		resp["email"] = u.Email
		resp["email_verified"] = u.EmailVerified
	}
	if sid, err := c.Cookie("session"); err == nil && sid != "" {
		if s, err := app.database.GetSession(sid); err == nil && s != nil {
			resp["oidc"] = s.OIDC
			if s.OIDC {
				resp["email"] = s.Email
				resp["email_verified"] = true
				resp["groups"] = s.Groups
				if resp["username"] == "" {
					resp["username"] = s.Email
				}
			}
		}
	}
	c.JSON(http.StatusOK, resp)
}

// RegisterPage serves the public invite-code registration page.
func (app *App) RegisterPage(c *gin.Context) {
	c.Header("Cache-Control", "no-cache")
	c.HTML(http.StatusOK, "register.html", nil)
}

// ListAdminUsers returns local accounts without password hashes.
func (app *App) ListAdminUsers(c *gin.Context) {
	users, err := app.database.ListAdminUsers()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, users)
}

// CreateAdminUser creates a local account (admin-only) and optionally the
// matching user in an Authelia users_database.yml.
func (app *App) CreateAdminUser(c *gin.Context) {
	var input struct {
		Username           string   `json:"username"`
		Password           string   `json:"password"`
		Email              string   `json:"email"`
		IsAdmin            bool     `json:"is_admin"`
		AutheliaInstanceID int64    `json:"authelia_instance_id"`
		AutheliaGroups     []string `json:"authelia_groups"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	username := strings.TrimSpace(input.Username)
	if username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "username is required"})
		return
	}
	if len(input.Password) < 8 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "password must be at least 8 characters"})
		return
	}
	if existing, err := app.database.GetAdminUser(username); err == nil && existing != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "username already exists"})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to hash password"})
		return
	}

	var targetInstanceID int64
	var configPath string
	if input.AutheliaInstanceID > 0 {
		targetInstanceID, configPath, err = app.resolveAutheliaConfigPath(input.AutheliaInstanceID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if exists, uerr := authelia.UserExists(configPath, username); uerr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "authelia users database: " + uerr.Error()})
			return
		} else if exists {
			c.JSON(http.StatusConflict, gin.H{"error": "user already exists in Authelia"})
			return
		}
	}

	userID, err := app.database.CreateUser(username, string(hash), strings.TrimSpace(input.Email), input.IsAdmin)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "username already exists"})
		return
	}

	if input.AutheliaInstanceID > 0 {
		email := strings.TrimSpace(input.Email)
		if email == "" {
			email = username
		}
		_, aerr := authelia.CreateAutheliaUser(configPath, authelia.AutheliaUser{
			Username:    username,
			DisplayName: username,
			Email:       email,
			Groups:      normalizeAutheliaGroups(input.AutheliaGroups),
		}, input.Password)
		if aerr != nil {
			_ = app.database.DeleteAdminUser(userID)
			status := http.StatusInternalServerError
			if errors.Is(aerr, authelia.ErrUserExists) {
				status = http.StatusConflict
			}
			c.JSON(status, gin.H{"error": "failed to create Authelia user: " + aerr.Error()})
			return
		}
	}

	u, _ := app.database.GetAdminUserByID(userID)
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "user.create",
		EntityType: "user",
		EntityID:   auditEntityID(userID),
		Summary:    fmt.Sprintf("%s created user %q (admin=%t)", auditActorLabel(actor), username, input.IsAdmin),
		Metadata: map[string]any{
			"username":             username,
			"email":                strings.TrimSpace(input.Email),
			"is_admin":             input.IsAdmin,
			"authelia_instance_id": targetInstanceID,
			"authelia_provisioned": input.AutheliaInstanceID > 0,
		},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{
		"user":                 u,
		"authelia_provisioned": input.AutheliaInstanceID > 0,
		"authelia_instance_id": targetInstanceID,
	})
}

// DeleteAdminUser removes a local account. Admins cannot delete themselves and
// the last administrator cannot be removed.
func (app *App) DeleteAdminUser(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if owner, ok := c.Get("api_token_owner_id"); ok {
		if oid, ok := owner.(int64); ok && oid == id {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cannot delete your own account"})
			return
		}
	}
	if sid, err := c.Cookie("session"); err == nil && sid != "" {
		if s, err := app.database.GetSession(sid); err == nil && s != nil && s.UserID == id {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cannot delete your own account"})
			return
		}
	}
	target, err := app.database.GetAdminUserByID(id)
	if err != nil || target == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}
	if target.IsAdmin {
		admins := 0
		if users, err := app.database.ListAdminUsers(); err == nil {
			for _, u := range users {
				if u.IsAdmin {
					admins++
				}
			}
		}
		if admins <= 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cannot delete the last administrator"})
			return
		}
	}
	if err := app.database.DeleteAdminUser(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "user.delete",
		EntityType: "user",
		EntityID:   auditEntityID(id),
		Summary:    fmt.Sprintf("%s deleted user %q (#%d)", auditActorLabel(actor), target.Username, id),
		Metadata:   map[string]any{"username": target.Username, "email": target.Email, "is_admin": target.IsAdmin},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}

// CreateInvite generates a single-use registration code. Empty expires_at and
// duration create a non-expiring invite; otherwise the expiry must be future.
func (app *App) CreateInvite(c *gin.Context) {
	var input struct {
		Note               string   `json:"note"`
		ExpiresAt          string   `json:"expires_at"`
		Duration           string   `json:"duration"`
		Email              string   `json:"email"`
		AutheliaInstanceID *int64   `json:"authelia_instance_id"`
		AutheliaGroups     []string `json:"authelia_groups"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	recipientEmail := normalizeEmail(input.Email)
	if recipientEmail != "" && !isValidEmail(recipientEmail) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid email address"})
		return
	}
	expiresAt, err := parseExpiryInput(input.ExpiresAt, input.Duration, time.Now())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var autheliaInstanceID int64
	if input.AutheliaInstanceID == nil {
		autheliaInstanceID = app.defaultAutheliaInstanceID()
	} else {
		autheliaInstanceID = *input.AutheliaInstanceID
	}
	if autheliaInstanceID > 0 {
		if _, _, err := app.resolveAutheliaConfigPath(autheliaInstanceID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	var createdBy int64
	if owner, ok := c.Get("api_token_owner_id"); ok {
		if id, ok := owner.(int64); ok {
			createdBy = id
		}
	}
	if createdBy == 0 {
		if sid, err := c.Cookie("session"); err == nil && sid != "" {
			if s, err := app.database.GetSession(sid); err == nil && s != nil {
				createdBy = s.UserID
			}
		}
	}
	var code string
	for attempt := 0; attempt < 5; attempt++ {
		code, err = generateInviteCode()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate invite code"})
			return
		}
		if existing, _ := app.database.GetInviteCode(code); existing == nil {
			break
		}
		code = ""
	}
	if code == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate unique invite code"})
		return
	}
	inv := &db.InviteCode{
		Code:               code,
		CreatedBy:          createdBy,
		ExpiresAt:          expiresAt,
		Note:               strings.TrimSpace(input.Note),
		CreatedAt:          time.Now(),
		AutheliaInstanceID: autheliaInstanceID,
		AutheliaGroups:     normalizeAutheliaGroups(input.AutheliaGroups),
		RecipientEmail:     recipientEmail,
	}
	if _, err := app.database.CreateInviteCode(inv); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	stored, _ := app.database.GetInviteCode(code)
	if stored == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "invite created but could not be loaded"})
		return
	}
	emailSent := false
	emailError := ""
	if stored.RecipientEmail != "" {
		if sender, serr := app.newMailSender(); serr != nil {
			emailError = serr.Error()
		} else if derr := app.deliverInviteEmail(c.Request.Context(), sender, stored, app.publicURL(c)); derr != nil {
			emailError = derr.Error()
		} else {
			now := time.Now()
			if uerr := app.database.SetInviteCodeEmailSentAt(stored.ID, now); uerr != nil {
				emailError = "failed to record email delivery: " + uerr.Error()
			} else {
				stored.EmailSentAt = &now
				emailSent = true
			}
		}
	}
	expiresLabel := ""
	if stored.ExpiresAt != nil {
		expiresLabel = stored.ExpiresAt.UTC().Format(time.RFC3339)
	}
	actor := app.resolveAuditActor(c)
	auditMeta := map[string]any{
		"note":                 stored.Note,
		"expires_at":           expiresLabel,
		"authelia_instance_id": stored.AutheliaInstanceID,
		"authelia_groups":      stored.AutheliaGroups,
		"recipient_email":      stored.RecipientEmail,
		"email_sent":           emailSent,
	}
	if emailError != "" {
		auditMeta["email_error"] = emailError
	}
	app.recordAudit(c, auditParams{
		Action:     "invite.create",
		EntityType: "invite",
		EntityID:   auditEntityID(stored.ID),
		Summary:    fmt.Sprintf("%s created invite code #%d", auditActorLabel(actor), stored.ID),
		Metadata:   auditMeta,
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	resp := toInviteResponse(*stored, time.Now())
	resp.EmailSent = emailSent
	resp.EmailError = emailError
	c.JSON(http.StatusOK, resp)
}

// ListInvites lists invite codes with derived status.
func (app *App) ListInvites(c *gin.Context) {
	invites, err := app.database.ListInviteCodes()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	now := time.Now()
	out := make([]inviteResponse, 0, len(invites))
	for _, inv := range invites {
		out = append(out, toInviteResponse(inv, now))
	}
	c.JSON(http.StatusOK, out)
}

// RevokeInvite invalidates an unused invite code.
func (app *App) RevokeInvite(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	inv, err := app.database.GetInviteCodeByID(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if inv == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "invite not found"})
		return
	}
	if inv.UsedAt != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invite already used"})
		return
	}
	if err := app.database.RevokeInviteCode(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "invite.revoke",
		EntityType: "invite",
		EntityID:   auditEntityID(id),
		Summary:    fmt.Sprintf("%s revoked invite code #%d", auditActorLabel(actor), id),
		Metadata:   map[string]any{"note": inv.Note},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "revoked"})
}

func activeInvite(inv *db.InviteCode, now time.Time) error {
	if inv == nil {
		return errors.New("invite not found")
	}
	switch inviteStatus(inv, now) {
	case "used":
		return errors.New("invite has already been used")
	case "revoked":
		return errors.New("invite has been revoked")
	case "expired":
		return errors.New("invite has expired")
	}
	return nil
}

// GetInviteInfo validates an invite code for the registration page.
func (app *App) GetInviteInfo(c *gin.Context) {
	code := strings.TrimSpace(c.Param("code"))
	inv, err := app.database.GetInviteCode(code)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := activeInvite(inv, time.Now()); err != nil {
		status := http.StatusBadRequest
		if inv == nil {
			status = http.StatusNotFound
		}
		c.JSON(status, gin.H{"valid": false, "error": err.Error()})
		return
	}
	resp := gin.H{
		"valid":                true,
		"expires_at":           inv.ExpiresAt,
		"authelia_instance_id": inv.AutheliaInstanceID,
		"authelia_groups":      inv.AutheliaGroups,
	}
	if inv.RecipientEmail != "" {
		resp["recipient_email"] = inv.RecipientEmail
	}
	c.JSON(http.StatusOK, resp)
}

// RegisterWithInvite is the public invite-code registration endpoint. It
// creates a non-admin local user, optionally provisions the same account in
// Authelia, marks the invite used, and signs the new user in.
func (app *App) RegisterWithInvite(c *gin.Context) {
	var input struct {
		Code     string `json:"code"`
		Username string `json:"username"`
		Password string `json:"password"`
		Email    string `json:"email"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	code := strings.TrimSpace(input.Code)
	username := strings.TrimSpace(input.Username)
	if code == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invite code is required"})
		return
	}
	if username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "username is required"})
		return
	}
	if len(input.Password) < 8 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "password must be at least 8 characters"})
		return
	}
	email := normalizeEmail(input.Email)
	if email == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "email is required"})
		return
	}
	if !isValidEmail(email) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid email address"})
		return
	}
	inv, err := app.database.GetInviteCode(code)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := activeInvite(inv, time.Now()); err != nil {
		status := http.StatusBadRequest
		if inv == nil {
			status = http.StatusNotFound
		}
		app.recordAudit(c, auditParams{
			Action:     "auth.register.failure",
			EntityType: "user",
			Summary:    fmt.Sprintf("registration for %q rejected: %s", username, err.Error()),
			Metadata:   map[string]any{"reason": err.Error(), "username": username},
			Outcome:    "failure",
			HTTPStatus: status,
			Actor:      &auditActor{ActorType: "anonymous", ActorUsername: username, AuthMethod: "password"},
		})
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	if inv.RecipientEmail != "" && !strings.EqualFold(strings.TrimSpace(inv.RecipientEmail), email) {
		app.recordAudit(c, auditParams{
			Action:     "auth.register.failure",
			EntityType: "user",
			Summary:    fmt.Sprintf("registration for %q rejected: email does not match invite recipient", username),
			Metadata:   map[string]any{"reason": "email_mismatch", "username": username, "invite_id": inv.ID},
			Outcome:    "failure",
			HTTPStatus: http.StatusBadRequest,
			Actor:      &auditActor{ActorType: "anonymous", ActorUsername: username, AuthMethod: "password"},
		})
		c.JSON(http.StatusBadRequest, gin.H{"error": "email does not match invite recipient"})
		return
	}
	if existing, err := app.database.GetAdminUser(username); err == nil && existing != nil {
		app.recordAudit(c, auditParams{
			Action:     "auth.register.failure",
			EntityType: "user",
			Summary:    fmt.Sprintf("registration for %q rejected: username already exists", username),
			Metadata:   map[string]any{"reason": "username_exists", "username": username},
			Outcome:    "failure",
			HTTPStatus: http.StatusConflict,
			Actor:      &auditActor{ActorType: "anonymous", ActorUsername: username, AuthMethod: "password"},
		})
		c.JSON(http.StatusConflict, gin.H{"error": "username already exists"})
		return
	}

	var configPath string
	if inv.AutheliaInstanceID > 0 {
		_, configPath, err = app.resolveAutheliaConfigPath(inv.AutheliaInstanceID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if exists, uerr := authelia.UserExists(configPath, username); uerr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "authelia users database: " + uerr.Error()})
			return
		} else if exists {
			c.JSON(http.StatusConflict, gin.H{"error": "user already exists in Authelia"})
			return
		}
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to hash password"})
		return
	}
	// Claim the single-use invite before provisioning anything. If provisioning
	// fails the claim is released so the invite remains usable.
	claimed, err := app.database.MarkInviteCodeUsed(inv.ID, 0)
	if err != nil || !claimed {
		c.JSON(http.StatusConflict, gin.H{"error": "invite is no longer valid"})
		return
	}

	userID, err := app.database.CreateUnverifiedUser(username, string(hash), email, false)
	if err != nil {
		_ = app.database.ReleaseInviteCode(inv.ID)
		c.JSON(http.StatusConflict, gin.H{"error": "username already exists"})
		return
	}

	if inv.AutheliaInstanceID > 0 {
		_, aerr := authelia.CreateAutheliaUser(configPath, authelia.AutheliaUser{
			Username:    username,
			DisplayName: username,
			Email:       email,
			Groups:      normalizeAutheliaGroups(inv.AutheliaGroups),
		}, input.Password)
		if aerr != nil {
			_ = app.database.DeleteAdminUser(userID)
			_ = app.database.ReleaseInviteCode(inv.ID)
			status := http.StatusInternalServerError
			if errors.Is(aerr, authelia.ErrUserExists) {
				status = http.StatusConflict
			}
			c.JSON(status, gin.H{"error": "failed to create Authelia user: " + aerr.Error()})
			return
		}
	}
	_ = app.database.SetInviteCodeUsedBy(inv.ID, userID)

	if !app.createSession(c, userID, false, "", nil) {
		app.recordAudit(c, auditParams{
			Action:     "auth.register.failure",
			EntityType: "user",
			EntityID:   auditEntityID(userID),
			Summary:    fmt.Sprintf("account %q was created but session creation failed", username),
			Metadata:   map[string]any{"reason": "session_failed", "username": username, "invite_id": inv.ID},
			Outcome:    "failure",
			HTTPStatus: http.StatusInternalServerError,
			Actor:      &auditActor{ActorType: "user", ActorID: auditEntityID(userID), ActorUsername: username, ActorRole: "user", AuthMethod: "password"},
		})
		c.JSON(http.StatusInternalServerError, gin.H{"error": "account created but failed to create session"})
		return
	}
	verSent, verErr := app.issueVerificationEmail(c.Request.Context(), userID, email, app.publicURL(c))
	verMeta := map[string]any{
		"username":                username,
		"email":                   email,
		"invite_id":               inv.ID,
		"is_admin":                false,
		"email_verified":          false,
		"email_verification_sent": verSent,
	}
	if verErr != "" {
		verMeta["email_verification_error"] = verErr
	}
	app.recordAudit(c, auditParams{
		Action:     "auth.register.success",
		EntityType: "user",
		EntityID:   auditEntityID(userID),
		Summary:    fmt.Sprintf("%s registered an account via invite", username),
		Metadata:   verMeta,
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
		Actor:      &auditActor{ActorType: "user", ActorID: auditEntityID(userID), ActorUsername: username, ActorRole: "user", AuthMethod: "password"},
	})
	resp := gin.H{
		"status":                  "ok",
		"user_id":                 userID,
		"email_verified":          false,
		"email_verification_sent": verSent,
	}
	if verErr != "" {
		resp["email_verification_error"] = verErr
	}
	c.JSON(http.StatusOK, resp)
}
