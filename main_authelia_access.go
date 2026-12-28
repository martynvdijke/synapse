package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"synapse/internal/authelia"
	"synapse/internal/db"
	"synapse/internal/logging"
)

// cleanupExpiredTempAccess removes expired temporary IP rules from Authelia's
// config when Synapse applied them, then marks them expired in the database.
func (app *App) cleanupExpiredTempAccess() {
	active, err := app.database.GetActiveTempAccess(0)
	if err != nil {
		return
	}
	if err := app.database.CleanupExpiredTempAccess(); err != nil {
		return
	}
	now := time.Now()
	for i := range active {
		r := active[i]
		if r.ExpiresAt.After(now) || !r.Applied {
			continue
		}
		if err := app.removeTempAccessConfig(&r); err != nil {
			logging.LogError("authelia", "Failed to remove expired temp access from Authelia config",
				slog.Int64("rule_id", r.ID), slog.String("ip", r.IP), slog.String("error", err.Error()))
			continue
		}
		_ = app.database.MarkTempAccessApplied(r.ID, false)
	}
}

func (app *App) tempAccessConfigPath(instanceID int64) (string, error) {
	if instanceID > 0 {
		inst, err := app.database.GetAutheliaInstance(instanceID)
		if err != nil {
			return "", err
		}
		if inst == nil {
			return "", errNoAutheliaInstance
		}
		return inst.ConfigPath, nil
	}
	if s := app.settings(); s.AutheliaConfigPath != "" {
		return s.AutheliaConfigPath, nil
	}
	return "", errNoAutheliaInstance
}

var errNoAutheliaInstance = &simpleError{"no Authelia instance configured"}

type simpleError struct{ msg string }

func (e *simpleError) Error() string { return e.msg }

func (app *App) removeTempAccessConfig(rule *db.TempAccess) error {
	if rule == nil || !rule.Applied {
		return nil
	}
	count, err := app.database.CountActiveTempAccessForIP(rule.AutheliaInstanceID, rule.IP, rule.ID)
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	configPath, err := app.tempAccessConfigPath(rule.AutheliaInstanceID)
	if err != nil {
		return err
	}
	_, err = authelia.RemoveWhitelistIP(configPath, rule.IP)
	return err
}

// AutheliaListWhitelist lists permanent IP/CIDR entries in the target
// Authelia config's definitions.network.internal allow-list.
func (app *App) AutheliaListWhitelist(c *gin.Context) {
	instanceID, _ := strconv.ParseInt(c.Query("instance_id"), 10, 64)
	_, configPath, err := app.resolveAutheliaConfigPath(instanceID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	entries, err := authelia.ListWhitelistIPs(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"instance_id": instanceID, "entries": entries})
}

// AutheliaAddWhitelist adds a permanent IP/CIDR allow-list entry to Authelia.
func (app *App) AutheliaAddWhitelist(c *gin.Context) {
	var input struct {
		IP         string `json:"ip"`
		InstanceID int64  `json:"instance_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	ip := strings.TrimSpace(input.IP)
	if ip == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ip is required"})
		return
	}
	instanceID, configPath, err := app.resolveAutheliaConfigPath(input.InstanceID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	added, err := authelia.AddWhitelistIP(configPath, ip)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	status := "exists"
	if added {
		status = "added"
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "authelia_whitelist.add",
		EntityType: "authelia_whitelist",
		EntityID:   ip,
		Summary:    fmt.Sprintf("%s added %s to the Authelia allow-list (status=%s)", auditActorLabel(actor), ip, status),
		Metadata:   map[string]any{"ip": ip, "instance_id": instanceID, "status": status},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": status, "added": added, "ip": ip, "instance_id": instanceID})
}

// AutheliaRemoveWhitelist removes a permanent IP/CIDR allow-list entry.
func (app *App) AutheliaRemoveWhitelist(c *gin.Context) {
	var input struct {
		IP         string `json:"ip"`
		InstanceID int64  `json:"instance_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	ip := strings.TrimSpace(input.IP)
	if ip == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ip is required"})
		return
	}
	instanceID, configPath, err := app.resolveAutheliaConfigPath(input.InstanceID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	removed, err := authelia.RemoveWhitelistIP(configPath, ip)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	status := "not_found"
	if removed {
		status = "removed"
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "authelia_whitelist.remove",
		EntityType: "authelia_whitelist",
		EntityID:   ip,
		Summary:    fmt.Sprintf("%s removed %s from the Authelia allow-list (status=%s)", auditActorLabel(actor), ip, status),
		Metadata:   map[string]any{"ip": ip, "instance_id": instanceID, "status": status},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": status, "removed": removed, "ip": ip, "instance_id": instanceID})
}
