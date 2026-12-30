package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	netmail "net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"synapse/internal/db"
	mailer "synapse/internal/mail"
)

// errEmailNotConfigured distinguishes missing/disabled SMTP configuration
// (a 400 client error) from an SMTP delivery failure (a 502).
var errEmailNotConfigured = errors.New("email delivery is not configured")

func normalizeEmail(v string) string {
	return strings.ToLower(strings.TrimSpace(v))
}

// isValidEmail performs a basic structural check. Callers should normalize
// (trim + lowercase) before calling.
func isValidEmail(v string) bool {
	if v == "" || len(v) > 254 || strings.ContainsAny(v, " \t\r\n<>") {
		return false
	}
	addr, err := netmail.ParseAddress(v)
	if err != nil || addr.Address != v {
		return false
	}
	at := strings.LastIndex(v, "@")
	if at <= 0 || at >= len(v)-1 {
		return false
	}
	local, domain := v[:at], v[at+1:]
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return false
	}
	if strings.HasPrefix(local, ".") || strings.HasSuffix(local, ".") || strings.Contains(local, "..") {
		return false
	}
	return true
}

// publicURL returns the configured public base URL with any trailing slash
// removed, falling back to the request scheme/host.
func (app *App) publicURL(c *gin.Context) string {
	base := strings.TrimSpace(app.settings().PublicURL)
	if base == "" && c != nil && c.Request != nil {
		scheme := "http"
		if c.Request.TLS != nil {
			scheme = "https"
		}
		if xf := strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")); xf != "" {
			if i := strings.Index(xf, ","); i >= 0 {
				xf = xf[:i]
			}
			xf = strings.ToLower(strings.TrimSpace(xf))
			if xf == "http" || xf == "https" {
				scheme = xf
			}
		}
		host := c.Request.Host
		if host == "" {
			host = c.Request.URL.Host
		}
		if host != "" {
			base = scheme + "://" + host
		}
	}
	return strings.TrimRight(base, "/")
}

func (app *App) newMailSender() (*mailer.Sender, error) {
	s := app.settings()
	if !s.SMTPEnabled {
		return nil, fmt.Errorf("%w: SMTP is not enabled", errEmailNotConfigured)
	}
	if strings.TrimSpace(s.SMTPHost) == "" {
		return nil, fmt.Errorf("%w: SMTP host is not configured", errEmailNotConfigured)
	}
	if strings.TrimSpace(s.SMTPFromEmail) == "" {
		return nil, fmt.Errorf("%w: SMTP from email is not configured", errEmailNotConfigured)
	}
	sender, err := mailer.NewSender(mailer.Config{
		Host:      s.SMTPHost,
		Port:      s.SMTPPort,
		Username:  s.SMTPUsername,
		Password:  s.SMTPPassword,
		FromEmail: s.SMTPFromEmail,
		FromName:  s.SMTPFromName,
		Security:  s.SMTPSecurity,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errEmailNotConfigured, err)
	}
	return sender, nil
}

func (app *App) deliverInviteEmail(ctx context.Context, sender *mailer.Sender, inv *db.InviteCode, baseURL string) error {
	link := baseURL + "/register?code=" + url.QueryEscape(inv.Code)
	expiry := "This invite does not expire."
	if inv.ExpiresAt != nil {
		expiry = "Expires: " + inv.ExpiresAt.UTC().Format(time.RFC3339)
	}
	var b strings.Builder
	b.WriteString("You have been invited to register for Synapse.\n\n")
	b.WriteString("Invite code: " + inv.Code + "\n")
	b.WriteString("Registration link: " + link + "\n")
	b.WriteString(expiry + "\n")
	if note := strings.TrimSpace(inv.Note); note != "" {
		b.WriteString("Note: " + note + "\n")
	}
	return sender.Send(ctx, inv.RecipientEmail, "You have been invited to Synapse", b.String())
}

func (app *App) deliverVerificationEmail(ctx context.Context, sender *mailer.Sender, baseURL, email, token string) error {
	link := baseURL + "/verify-email?token=" + url.QueryEscape(token)
	subject := "Verify your Synapse email address"
	body := fmt.Sprintf("Welcome to Synapse!\n\nPlease verify your email address by visiting:\n%s\n\nThis link expires in 7 days.\n", link)
	return sender.Send(ctx, email, subject, body)
}

func (app *App) deliverConfirmationEmail(ctx context.Context, sender *mailer.Sender, baseURL, email string) error {
	subject := "Your Synapse account is confirmed"
	body := fmt.Sprintf("Your Synapse account email address (%s) has been confirmed.\n\nSign in at: %s\n", email, baseURL)
	return sender.Send(ctx, email, subject, body)
}

// issueVerificationEmail creates a fresh token and sends the verification
// email. Failures are reported to the caller instead of aborting account
// creation (email verification is soft).
func (app *App) issueVerificationEmail(ctx context.Context, userID int64, email, baseURL string) (bool, string) {
	token, err := app.database.CreateEmailVerification(userID, email)
	if err != nil {
		return false, "failed to create verification token: " + err.Error()
	}
	sender, err := app.newMailSender()
	if err != nil {
		return false, err.Error()
	}
	if err := app.deliverVerificationEmail(ctx, sender, baseURL, email, token); err != nil {
		return false, err.Error()
	}
	return true, ""
}

type principalInfo struct {
	User      *db.AdminUser
	UserID    int64
	OIDC      bool
	OIDCEmail string
}

func (app *App) principal(c *gin.Context) principalInfo {
	var p principalInfo
	if v, ok := c.Get("user_id"); ok {
		p.UserID, _ = v.(int64)
	}
	if v, ok := c.Get("api_token_owner_id"); ok && p.UserID == 0 {
		p.UserID, _ = v.(int64)
	}
	if sid, err := c.Cookie("session"); err == nil && sid != "" {
		if s, serr := app.database.GetSession(sid); serr == nil && s != nil {
			if p.UserID == 0 {
				p.UserID = s.UserID
			}
			if s.OIDC {
				p.OIDC = true
				p.OIDCEmail = strings.TrimSpace(s.Email)
			}
		}
	}
	if p.UserID != 0 {
		if u, err := app.database.GetAdminUserByID(p.UserID); err == nil {
			p.User = u
		}
	}
	return p
}

func (p principalInfo) email() string {
	if p.OIDC && p.OIDCEmail != "" {
		return p.OIDCEmail
	}
	if p.User != nil {
		return strings.TrimSpace(p.User.Email)
	}
	return p.OIDCEmail
}

func (p principalInfo) verified() bool {
	if p.OIDC {
		return true
	}
	return p.User != nil && p.User.EmailVerified
}

// SendTestEmail emails a plain test message to the current authenticated
// principal. The recipient is never user-supplied.
func (app *App) SendTestEmail(c *gin.Context) {
	p := app.principal(c)
	to := strings.TrimSpace(p.email())
	if to == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no email address associated with your account"})
		return
	}
	sender, err := app.newMailSender()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	baseURL := app.publicURL(c)
	body := fmt.Sprintf("This is a test email from Synapse.\n\nServer: %s\n", baseURL)
	if err := sender.Send(c.Request.Context(), to, "Synapse test email", body); err != nil {
		app.recordAudit(c, auditParams{
			Action:     "email.test",
			EntityType: "email",
			Summary:    "Test email delivery failed for " + to,
			Metadata:   map[string]any{"to": to, "error": err.Error()},
			Outcome:    "failure",
			HTTPStatus: http.StatusBadGateway,
		})
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	app.recordAudit(c, auditParams{
		Action:     "email.test",
		EntityType: "email",
		Summary:    "Sent test email to " + to,
		Metadata:   map[string]any{"to": to},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "sent", "to": to})
}

// SendInviteEmail sends or resends an invite email for an active invite that
// has a recipient email address.
func (app *App) SendInviteEmail(c *gin.Context) {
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
	if err := activeInvite(inv, time.Now()); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if strings.TrimSpace(inv.RecipientEmail) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invite has no recipient email"})
		return
	}
	sender, err := app.newMailSender()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	baseURL := app.publicURL(c)
	if err := app.deliverInviteEmail(c.Request.Context(), sender, inv, baseURL); err != nil {
		app.recordAudit(c, auditParams{
			Action:     "invite.send_email",
			EntityType: "invite",
			EntityID:   auditEntityID(inv.ID),
			Summary:    fmt.Sprintf("Failed to send invite email to %s", inv.RecipientEmail),
			Metadata:   map[string]any{"email": inv.RecipientEmail, "error": err.Error()},
			Outcome:    "failure",
			HTTPStatus: http.StatusBadGateway,
		})
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	now := time.Now()
	if err := app.database.SetInviteCodeEmailSentAt(inv.ID, now); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	inv.EmailSentAt = &now
	app.recordAudit(c, auditParams{
		Action:     "invite.send_email",
		EntityType: "invite",
		EntityID:   auditEntityID(inv.ID),
		Summary:    fmt.Sprintf("Sent invite email to %s for invite #%d", inv.RecipientEmail, inv.ID),
		Metadata:   map[string]any{"email": inv.RecipientEmail},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, toInviteResponse(*inv, now))
}

// VerifyEmailPage serves the public email verification page.
func (app *App) VerifyEmailPage(c *gin.Context) {
	c.Header("Cache-Control", "no-cache")
	c.HTML(http.StatusOK, "verify-email.html", nil)
}

// VerifyEmail consumes a verification token, marks the account verified and
// sends the final confirmation email. Confirmation failures do not roll back
// verification.
func (app *App) VerifyEmail(c *gin.Context) {
	var input struct {
		Token string `json:"token"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or expired verification token"})
		return
	}
	ev, err := app.database.ConsumeEmailVerification(input.Token)
	if err != nil {
		if errors.Is(err, db.ErrInvalidVerificationToken) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or expired verification token"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to verify email"})
		return
	}

	confSent := false
	confErr := ""
	if sender, serr := app.newMailSender(); serr != nil {
		confErr = serr.Error()
	} else if err := app.deliverConfirmationEmail(c.Request.Context(), sender, app.publicURL(c), ev.Email); err != nil {
		confErr = err.Error()
	} else {
		confSent = true
	}
	app.recordAudit(c, auditParams{
		Action:     "auth.email.verify",
		EntityType: "user",
		EntityID:   auditEntityID(ev.UserID),
		Summary:    fmt.Sprintf("Verified email for user #%d", ev.UserID),
		Metadata:   map[string]any{"email": ev.Email, "confirmation_email_sent": confSent, "confirmation_email_error": confErr},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
		Actor:      &auditActor{ActorType: "user", ActorID: auditEntityID(ev.UserID), ActorUsername: ev.Email, AuthMethod: "email_token"},
	})
	resp := gin.H{
		"status":                  "verified",
		"email":                   ev.Email,
		"confirmation_email_sent": confSent,
	}
	if confErr != "" {
		resp["confirmation_email_error"] = confErr
	}
	c.JSON(http.StatusOK, resp)
}

// ResendVerificationEmail resends the verification link for the current
// authenticated principal. Registered directly on the session-auth group (not
// the bearer-token mutation subgroup) so ordinary local sessions can use it.
func (app *App) ResendVerificationEmail(c *gin.Context) {
	p := app.principal(c)
	if p.verified() {
		c.JSON(http.StatusOK, gin.H{"status": "already_verified"})
		return
	}
	email := strings.TrimSpace(p.email())
	if email == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no email address associated with your account"})
		return
	}
	sender, err := app.newMailSender()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	token, err := app.database.CreateEmailVerification(p.UserID, email)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create verification token"})
		return
	}
	if err := app.deliverVerificationEmail(c.Request.Context(), sender, app.publicURL(c), email, token); err != nil {
		app.recordAudit(c, auditParams{
			Action:     "auth.email.verify_resend",
			EntityType: "user",
			EntityID:   auditEntityID(p.UserID),
			Summary:    "Failed to resend verification email for " + email,
			Metadata:   map[string]any{"email": email, "error": err.Error()},
			Outcome:    "failure",
			HTTPStatus: http.StatusBadGateway,
		})
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	app.recordAudit(c, auditParams{
		Action:     "auth.email.verify_resend",
		EntityType: "user",
		EntityID:   auditEntityID(p.UserID),
		Summary:    "Resent verification email to " + email,
		Metadata:   map[string]any{"email": email},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "sent"})
}
