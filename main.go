package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/oauth2"

	"log/slog"
	"synapse/internal/alerts"
	"synapse/internal/auth"
	"synapse/internal/authelia"
	"synapse/internal/db"
	"synapse/internal/docker"
	"synapse/internal/kuma"
	"synapse/internal/logging"
	"synapse/internal/notify"
	"synapse/internal/notify/channels"
	"synapse/internal/npm"
	"synapse/internal/push"
	synclib "synapse/internal/sync"
	"synapse/internal/telemetry"
)

var version = "1.44.0"

func generateSessionID() string {
	id, err := db.GenerateSessionToken()
	if err != nil {
		return ""
	}
	return id
}

// secureCookie decides whether cookies carry the Secure flag. It honours an
// explicit COOKIE_SECURE override, direct TLS, and the common reverse-proxy
// header so HTTPS deployments get Secure cookies without extra config.
func secureCookie(c *gin.Context) bool {
	if v := strings.TrimSpace(os.Getenv("COOKIE_SECURE")); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	if c.Request.TLS != nil {
		return true
	}
	return strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https")
}

func setSessionCookie(c *gin.Context, id string) {
	c.SetSameSite(http.SameSiteStrictMode)
	c.SetCookie("session", id, int(db.SessionTTL.Seconds()), "/", "", secureCookie(c), true)
}

// createSession persists a server-side session and sets the cookie.
func (app *App) createSession(c *gin.Context, userID int64, oidc bool, email string, groups []string) bool {
	id := generateSessionID()
	if id == "" {
		return false
	}
	if _, err := app.database.CreateSession(id, userID, oidc, email, groups, db.SessionTTL); err != nil {
		slog.Error("failed to persist session", "error", err)
		return false
	}
	setSessionCookie(c, id)
	return true
}

func (app *App) authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if sessionID, err := c.Cookie("session"); err == nil && sessionID != "" {
			s, err := app.database.GetSession(sessionID)
			if err == nil && s != nil {
				c.Set("user_id", s.UserID)
				if s.OIDC {
					c.Set("auth_method", "oidc")
					c.Set("audit_username", s.Email)
					role := "user"
					if auth.IsAdminGroup(s.Groups) {
						role = "admin"
					}
					c.Set("audit_role", role)
				} else {
					c.Set("auth_method", "session")
				}
				c.Next()
				return
			}
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "session expired"})
			return
		}
		// OIDC on: a valid service-account bearer also satisfies the outer
		// group (automation + NPM forward-auth bypass without a session).
		// Reads stay session-or-token; mutations enforce their own OR rule.
		// OIDC off: behavior unchanged (session required).
		if app.oidcEnabled() {
			if auth := c.GetHeader("Authorization"); strings.HasPrefix(auth, "Bearer ") {
				if secret := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")); secret != "" {
					if token, err := app.database.GetAPITokenByHash(hashToken(secret)); err == nil && token != nil &&
						token.RevokedAt == nil && (token.ExpiresAt == nil || time.Now().Before(*token.ExpiresAt)) {
						c.Set("api_token_id", token.ID)
						c.Set("api_token_owner_id", token.OwnerID)
						c.Set("user_id", token.OwnerID)
						c.Set("auth_method", "api_token")
						_ = app.database.TouchAPIToken(token.ID)
						c.Next()
						return
					}
				}
			}
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
	}
}

// generateAPIToken returns a new 64-character hex bearer secret (32 random
// bytes). Only its SHA-256 hash is persisted; the plaintext is returned to the
// caller exactly once.
func generateAPIToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

func hashToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// oidcEnabled reports whether Authelia OIDC login is configured.
func (app *App) oidcEnabled() bool {
	return app.oidcCfg.Enabled()
}

// initOIDC loads the OIDC_* env config and attempts a first Authelia
// discovery. Returns nil (disabled) when OIDC_CLIENT_ID is unset — local auth
// is then unchanged. Discovery failure returns an error but must not crash
// startup; main retries via oidcDiscoveryRetry and callers gate on oidcRuntime.
func (app *App) initOIDC(ctx context.Context) error {
	app.oidcCfg = auth.LoadFromEnv()
	if !app.oidcCfg.Enabled() {
		slog.Info("oidc disabled (OIDC_CLIENT_ID unset) — local auth only")
		return nil
	}
	return app.discoverOIDC(ctx)
}

// discoverOIDC runs Authelia OIDC discovery and installs the provider pieces.
// Safe to call more than once (idempotent on success); the latest successful
// discovery wins.
func (app *App) discoverOIDC(ctx context.Context) error {
	provider, err := oidc.NewProvider(ctx, app.oidcCfg.Issuer)
	if err != nil {
		return fmt.Errorf("oidc discovery %s: %w", app.oidcCfg.Issuer, err)
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: app.oidcCfg.ClientID})
	oauthCfg := &oauth2.Config{
		ClientID:     app.oidcCfg.ClientID,
		ClientSecret: app.oidcCfg.ClientSecret,
		RedirectURL:  app.oidcCfg.RedirectURL,
		Scopes:       app.oidcCfg.Scopes,
		Endpoint:     provider.Endpoint(),
	}
	app.oidcMu.Lock()
	app.oidcProvider = provider
	app.oidcVerifier = verifier
	app.oauth2Cfg = oauthCfg
	app.oidcMu.Unlock()
	slog.Info("oidc enabled", "issuer", app.oidcCfg.Issuer)
	return nil
}

// oidcDiscoveryRetry keeps retrying discovery in the background while the
// provider is unreachable. Authelia sits behind NPM, so at container start it
// may not answer yet; without this, OIDC login would 404 until a restart.
// Runs until the first success or ctx cancellation.
func (app *App) oidcDiscoveryRetry(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := app.discoverOIDC(ctx); err != nil {
					slog.Warn("oidc discovery retry failed", "error", err)
					continue
				}
				return
			}
		}
	}()
}

// oidcRuntime returns the request-time OIDC pieces. Discovery may complete
// after startup, so handlers must not read the App fields directly.
func (app *App) oidcRuntime() (*oauth2.Config, *oidc.IDTokenVerifier) {
	app.oidcMu.RLock()
	defer app.oidcMu.RUnlock()
	return app.oauth2Cfg, app.oidcVerifier
}

// mutationAuthMiddleware enforces the OIDC OR rule for state-changing routes:
// a valid OIDC session alone suffices, and a valid service-account bearer
// token alone suffices (automation + NPM forward-auth bypass). A valid local
// (password) session alone is NOT sufficient — it still needs a bearer token,
// preserving the pre-OIDC secure-api-mutations behavior.
// Only registered when OIDC is enabled; otherwise the legacy
// authMiddleware()+bearerTokenMiddleware() chain applies.
func (app *App) mutationAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Outer authMiddleware already validated a bearer (set when OIDC is
		// on and the request carried a valid token without a session).
		if _, ok := c.Get("api_token_id"); ok {
			if _, set := c.Get("auth_method"); !set {
				c.Set("auth_method", "api_token")
			}
			c.Next()
			return
		}
		var sessionUser int64
		if sid, err := c.Cookie("session"); err == nil && sid != "" {
			s, err := app.database.GetSession(sid)
			if err == nil && s != nil {
				sessionUser = s.UserID
				c.Set("user_id", s.UserID)
				if s.OIDC {
					c.Set("auth_method", "oidc")
					c.Set("audit_username", s.Email)
					role := "user"
					if auth.IsAdminGroup(s.Groups) {
						role = "admin"
					}
					c.Set("audit_role", role)
					c.Next()
					return
				}
				if _, set := c.Get("auth_method"); !set {
					c.Set("auth_method", "session")
				}
			}
		}
		auth := c.GetHeader("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			if secret := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")); secret != "" {
				if token, err := app.database.GetAPITokenByHash(hashToken(secret)); err == nil && token != nil &&
					token.RevokedAt == nil && (token.ExpiresAt == nil || time.Now().Before(*token.ExpiresAt)) {
					c.Set("api_token_id", token.ID)
					c.Set("api_token_owner_id", token.OwnerID)
					if sessionUser == 0 {
						c.Set("user_id", token.OwnerID)
						c.Set("auth_method", "api_token")
					}
					_ = app.database.TouchAPIToken(token.ID)
					c.Next()
					return
				}
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid bearer token"})
				return
			}
		}
		if sessionUser != 0 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing bearer token"})
			return
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
	}
}

// useMutationAuth attaches mutation protection: legacy session+bearer chain
// when OIDC is off, OR middleware when on. Call for the mut subgroup.
func (app *App) useMutationAuth(mut *gin.RouterGroup) {
	if app.oidcEnabled() {
		mut.Use(app.mutationAuthMiddleware())
		return
	}
	mut.Use(app.bearerTokenMiddleware())
}

// registerOIDCRoutes adds login/callback/status. Safe to call when disabled —
// handlers return 404/503 then. Shared by main router and test router.
func (app *App) registerOIDCRoutes(r *gin.Engine) {
	r.GET("/api/auth/oidc/login", app.HandleOIDCLogin)
	r.GET("/api/auth/oidc/callback", app.HandleOIDCCallback)
	r.GET("/api/auth/oidc/status", app.HandleOIDCStatus)
}

// token on top of the session authentication applied by authMiddleware. It
// stores the token id and owner id in the gin context for handlers that need
// them. Failure aborts with 401 before any handler runs, so no write can occur.
func (app *App) bearerTokenMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		auth := c.GetHeader("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing bearer token"})
			return
		}
		secret := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if secret == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing bearer token"})
			return
		}
		token, err := app.database.GetAPITokenByHash(hashToken(secret))
		if err != nil || token == nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid bearer token"})
			return
		}
		if token.RevokedAt != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "token revoked"})
			return
		}
		if token.ExpiresAt != nil && time.Now().After(*token.ExpiresAt) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "token expired"})
			return
		}
		c.Set("api_token_id", token.ID)
		c.Set("api_token_owner_id", token.OwnerID)
		if _, set := c.Get("auth_method"); !set {
			c.Set("auth_method", "api_token")
		}
		// Best-effort last-used tracking; never fail the request on a write error.
		_ = app.database.TouchAPIToken(token.ID)
		c.Next()
	}
}

type App struct {
	database     *db.DB
	kumaRegistry *kuma.Registry
	npmRegistry  *npm.Registry
	dockerClient *docker.Client

	// OIDC (Authelia) login. Zero value = disabled; local auth unchanged.
	// discoverOIDC installs the provider pieces (startup or background retry),
	// so request handlers read them via oidcRuntime, never directly.
	oidcCfg      auth.Config
	oidcMu       sync.RWMutex
	oidcProvider *oidc.Provider
	oidcVerifier *oidc.IDTokenVerifier
	oauth2Cfg    *oauth2.Config

	mu            sync.Mutex
	running       bool
	reconciling   bool
	progressChans []chan synclib.Progress

	snapshot          atomic.Pointer[DashboardSnapshot]
	snapshotMu        sync.Mutex
	snapshotRefreshCh chan struct{}
	snapshotVersion   uint64

	// pushOnce guards the lazily created push notifier (and its SSE hub).
	pushOnce sync.Once
	push     *push.Notifier
}

// pushNotifier returns the process-wide push notifier. Created on first use so
// tests that never touch push do not allocate its hub.
func (app *App) pushNotifier() *push.Notifier {
	app.pushOnce.Do(func() {
		app.push = push.NewNotifier(app.database, app.settings)
	})
	return app.push
}

func (app *App) settings() db.Settings {
	return app.database.GetSettings(db.Settings{
		ComposePath:               getEnv("COMPOSE_PATH", "docker-compose.yml"),
		NPMHost:                   getEnv("NPM_HOST", "http://nginx:81"),
		NPMUser:                   getEnv("NPM_USER", "admin"),
		NPMPass:                   getEnv("NPM_PASS", ""),
		KumaURL:                   getEnv("KUMA_URL", "http://uptime-kuma:3001"),
		KumaUser:                  getEnv("KUMA_USER", "admin"),
		KumaPass:                  getEnv("KUMA_PASS", ""),
		AutheliaConfigPath:        getEnv("AUTHELIA_CONFIG_PATH", ""),
		AutheliaDBPath:            getEnv("AUTHELIA_DB_PATH", ""),
		AutheliaSyncEnabled:       getEnv("AUTHELIA_SYNC_ENABLED", "") == "true",
		AutheliaDefaultPolicy:     getEnv("AUTHELIA_DEFAULT_POLICY", authelia.DefaultPolicy),
		OTelEndpoint:              getEnv("OTEL_ENDPOINT", ""),
		OTelEnabled:               getEnv("OTEL_ENABLED", "") == "true",
		EinkEnabled:               getEnv("EINK_ENABLED", "") == "true",
		TrmnlApiToken:             getEnv("TRMNL_API_TOKEN", ""),
		NotifyEnabled:             getEnv("NOTIFY_ENABLED", "") == "true",
		NotifyIntervalMinutes:     getEnvInt("NOTIFY_INTERVAL_MINUTES", 60),
		GotifyURL:                 getEnv("GOTIFY_URL", ""),
		GotifyToken:               getEnv("GOTIFY_TOKEN", ""),
		GotifyPriority:            getEnvInt("GOTIFY_PRIORITY", 5),
		DockerSocket:              getEnv("DOCKER_SOCKET", ""),
		DockerEventsEnabled:       getEnv("DOCKER_EVENTS_ENABLED", "") == "true",
		DockerEventsRetentionDays: getEnvInt("DOCKER_EVENTS_RETENTION_DAYS", 30),
		ReconcileEnabled:          getEnv("RECONCILE_ENABLED", "") == "true",
		ReconcileIntervalMinutes:  getEnvInt("RECONCILE_INTERVAL_MINUTES", 60),
		ReconcileDryRunDefault:    getEnv("RECONCILE_DRY_RUN_DEFAULT", "true") == "true",
		NotifyDockerDie:           getEnv("NOTIFY_DOCKER_DIE", "") == "true",
		NotifyDockerHealth:        getEnv("NOTIFY_DOCKER_HEALTH", "") == "true",
		NotifyDockerImage:         getEnv("NOTIFY_DOCKER_IMAGE", "") == "true",
		NotifyReconcile:           getEnv("NOTIFY_RECONCILE", "") == "true",
		NotifyAlerts:              getEnv("NOTIFY_ALERTS", "") == "true",
		NotifySync:                getEnv("NOTIFY_SYNC", "") == "true",
		NotifyCooldownMinutes:     getEnvInt("NOTIFY_COOLDOWN_MINUTES", 5),
		NotifyPersistent:          getEnv("NOTIFY_PERSISTENT", "") == "true",
		AlertsEnabled:             getEnv("ALERTS_ENABLED", "") == "true",
		AlertEvalIntervalSeconds:  getEnvInt("ALERT_EVAL_INTERVAL_SECONDS", 60),
		AlertReminderMinutes:      getEnvInt("ALERT_REMINDER_MINUTES", 0),
		KumaDefaultTags:           getEnv("KUMA_DEFAULT_TAGS", ""),
		PushEnabled:               getEnv("PUSH_ENABLED", "") == "true",
		NotifyNewItem:             getEnv("NOTIFY_NEW_ITEM", "true") == "true",
		WebPushEnabled:            getEnv("WEB_PUSH_ENABLED", "") == "true",
		WebPushVAPIDPublicKey:     getEnv("WEB_PUSH_VAPID_PUBLIC_KEY", ""),
		WebPushVAPIDPrivateKey:    getEnv("WEB_PUSH_VAPID_PRIVATE_KEY", ""),
		WebPushSubject:            getEnv("WEB_PUSH_SUBJECT", "mailto:admin@localhost"),
		FCMEnabled:                getEnv("FCM_ENABLED", "") == "true",
		FCMProjectID:              getEnv("FCM_PROJECT_ID", ""),
		FCMServiceAccountJSON:     getEnv("FCM_SERVICE_ACCOUNT_JSON", ""),
		FCMAndroidChannelID:       getEnv("FCM_ANDROID_CHANNEL_ID", "synapse_general"),
		SMTPEnabled:               getEnv("SMTP_ENABLED", "") == "true",
		SMTPHost:                  getEnv("SMTP_HOST", ""),
		SMTPPort:                  getEnvInt("SMTP_PORT", 587),
		SMTPSecurity:              getEnv("SMTP_SECURITY", "starttls"),
		SMTPUsername:              getEnv("SMTP_USERNAME", ""),
		SMTPPassword:              getEnv("SMTP_PASSWORD", ""),
		SMTPFromEmail:             getEnv("SMTP_FROM_EMAIL", ""),
		SMTPFromName:              getEnv("SMTP_FROM_NAME", ""),
		PublicURL:                 getEnv("PUBLIC_URL", ""),
	})
}

// connectDocker initializes the Docker Engine client from the persisted
// docker_socket setting (the DOCKER_SOCKET env var seeds that setting's
// default — see settings()). Connection failures are non-fatal: event
// tracking and container state enrichment stay disabled.
func (app *App) connectDocker() {
	sock := app.settings().DockerSocket
	if sock == "" {
		slog.Info("docker integration disabled — no docker_socket configured")
		return
	}
	dc, err := docker.New(sock)
	if err == nil {
		pingCtx, pingCancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = dc.Ping(pingCtx)
		pingCancel()
		if err != nil {
			dc = nil
		}
	}
	if dc == nil {
		slog.Warn("docker engine unreachable — event tracking and container state disabled", "socket", sock, "error", err)
		return
	}
	app.dockerClient = dc
	slog.Info("docker engine connected", "socket", sock)
}

func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func getEnvInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func getEnvDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func mask(s string) string {
	if s == "" {
		return ""
	}
	return "****"
}

// maskChannelsDoc masks per-channel tokens in a notify_channels JSON document
// before it is returned to the settings page. Invalid documents pass through
// unchanged (the save path rejects them anyway).
func maskChannelsDoc(doc string) string {
	doc = strings.TrimSpace(doc)
	if doc == "" {
		return ""
	}
	cfgs, err := channels.ParseChannels(doc)
	if err != nil {
		return doc
	}
	for i := range cfgs {
		if cfgs[i].Token != "" {
			cfgs[i].Token = "****"
		}
	}
	out, err := json.Marshal(cfgs)
	if err != nil {
		return doc
	}
	return string(out)
}

func main() {
	logging.Init()

	dbPath := getEnv("DB_PATH", "/db/synapse.db")
	addr := getEnv("LISTEN_ADDR", ":6270")

	database, err := db.Open(dbPath)
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}
	defer database.Close()

	// Migrate legacy single-instance kuma_* settings into KumaInstance rows.
	legacySettings := db.Settings{
		KumaURL:  getEnv("KUMA_URL", "http://uptime-kuma:3001"),
		KumaUser: getEnv("KUMA_USER", "admin"),
		KumaPass: getEnv("KUMA_PASS", ""),
	}
	// Read persisted legacy settings (override env defaults if present).
	persisted := database.GetSettings(legacySettings)
	legacySettings.KumaURL = persisted.KumaURL
	legacySettings.KumaUser = persisted.KumaUser
	legacySettings.KumaPass = persisted.KumaPass
	if err := database.MigrateKumaInstances(legacySettings); err != nil {
		slog.Warn("kuma instance migration failed", "error", err)
	}
	if err := database.MigrateNPMInstances(legacySettings); err != nil {
		slog.Warn("npm instance migration failed", "error", err)
	}
	// Migrate the legacy TRMNL placeholder token into the API token store.
	if err := database.MigrateTrmnlToken(); err != nil {
		slog.Warn("trmnl token migration failed", "error", err)
	}

	app := &App{
		database:          database,
		kumaRegistry:      kuma.NewRegistry(database),
		npmRegistry:       npm.NewRegistry(database),
		snapshotRefreshCh: make(chan struct{}, 1),
	}

	// Connect to the Docker Engine (graceful when the socket is unavailable —
	// event tracking and container state enrichment degrade to disabled).
	app.connectDocker()

	// Read OTel endpoint from database settings, fall back to env var
	otelSettings := app.settings()
	otelEndpoint := ""
	if otelSettings.OTelEnabled {
		otelEndpoint = otelSettings.OTelEndpoint
	}

	providers, err := telemetry.InitTelemetry(otelEndpoint, version, slog.Default().Handler())
	if err != nil {
		slog.Warn("telemetry initialization failed, continuing without tracing", "error", err)
		providers = nil
	}
	defer telemetry.Shutdown(providers)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Authelia OIDC discovery (disabled when OIDC_CLIENT_ID is unset).
	// Discovery failure warns but does not crash; OIDC routes then 404/503
	// until the background retry reaches Authelia (e.g. it/NPM still booting).
	if err := app.initOIDC(ctx); err != nil {
		slog.Warn("oidc init failed — retrying in background", "error", err)
		app.oidcDiscoveryRetry(ctx, 30*time.Second)
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()
	r.SetTrustedProxies(nil)

	r.Use(otelgin.Middleware("synapse"))
	r.Use(telemetry.MetricsMiddleware())

	// Compress responses (HTML, JS, CSS, JSON) on the fly. The SSE progress
	// stream is excluded — compressing it breaks streaming proxies.
	r.Use(gzip.Gzip(gzip.DefaultCompression, gzip.WithExcludedPaths([]string{"/api/sync/progress"})))
	// Audit fallback: written after any non-GET request without an explicit
	// handler audit record (must wrap the auth middleware chain).
	r.Use(app.auditMiddleware())

	// HTML and UI assets must revalidate so a normal refresh picks up a new
	// deployment instead of serving stale JS/CSS for up to an hour. Conditional
	// requests still return 304 via Last-Modified/ETag from the file server.
	r.Use(func(c *gin.Context) {
		p := c.Request.URL.Path
		if strings.HasPrefix(p, "/dist/") || strings.HasPrefix(p, "/static/") {
			c.Header("Cache-Control", "no-cache")
		}
		c.Next()
	})

	r.LoadHTMLGlob("static/*.html")
	r.Static("/dist", "./static/dist")

	r.GET("/", app.DashboardPage)
	r.GET("/setup", func(c *gin.Context) {
		count, _ := app.database.CountAdminUsers()
		if count > 0 {
			c.Redirect(http.StatusFound, "/login")
			return
		}
		c.HTML(http.StatusOK, "setup.html", nil)
	})
	r.GET("/login", func(c *gin.Context) {
		sessionID, err := c.Cookie("session")
		if err == nil && sessionID != "" {
			if s, serr := app.database.GetSession(sessionID); serr == nil && s != nil {
				c.Redirect(http.StatusFound, "/")
				return
			}
		}
		count, _ := app.database.CountAdminUsers()
		if count == 0 {
			c.Redirect(http.StatusFound, "/setup")
			return
		}
		c.HTML(http.StatusOK, "login.html", nil)
	})
	r.GET("/register", app.RegisterPage)
	r.GET("/verify-email", app.VerifyEmailPage)
	r.GET("/static/*filepath", func(c *gin.Context) {
		c.File("static/" + c.Param("filepath"))
	})
	// Service worker must be served from the origin root to control the app
	// scope. Unauthenticated by design (browsers fetch it without cookies).
	r.StaticFile("/sw.js", "./static/sw.js")

	// Public board — Homer-like overview of all running services (no auth)
	r.GET("/overview", app.OverviewPage)
	r.GET("/board", app.OverviewPage)
	r.GET("/api/public/overview", app.PublicOverview)

	r.GET("/api/check-setup", app.HandleCheckSetup)
	r.POST("/api/login", app.HandleLogin)
	r.GET("/api/auth/invites/:code", app.GetInviteInfo)
	r.POST("/api/auth/register", app.RegisterWithInvite)
	r.POST("/api/auth/verify-email", app.VerifyEmail)
	app.registerOIDCRoutes(r)

	// Read-only MCP server (Streamable HTTP, JSON-RPC 2.0). Bearer-token
	// only and deliberately outside the session/OIDC/CSRF middleware chain.
	app.registerMCPRoute(r)

	// Public v1 API group. TRMNL devices poll /trmnl/stats without a session;
	// the handler performs its own token verification.
	apiV1 := r.Group("/api/v1")
	{
		// Public read-only integration endpoint for TRMNL devices. Per spec
		// (api-authentication), this stays fully unauthenticated.
		apiV1.GET("/trmnl/stats", app.TrmnlStats)
	}

	api := r.Group("/api")
	api.Use(app.authMiddleware())
	{
		// Session-only routes: reads, logout, and token lifecycle. Token
		// lifecycle is the bootstrap path — a token cannot be required to
		// create the first token — and is owner-scoped to the session user.
		api.POST("/logout", app.HandleLogout)
		api.GET("/auth/me", app.HandleMe)
		api.POST("/auth/verify-email/resend", app.ResendVerificationEmail)
		api.GET("/settings", app.GetSettings)
		api.GET("/status", app.Status)
		api.GET("/sync/progress", app.ProgressSSE)
		api.GET("/sync/history", app.SyncHistory)
		api.GET("/reconcile/runs", app.ReconcileRuns)
		api.GET("/docker/events", app.DockerEvents)
		api.GET("/events", app.EventsFeed)
		api.GET("/services", app.Services)
		api.GET("/proxies", app.Proxies)
		api.GET("/monitors", app.KumaMonitors)
		api.GET("/monitors/:id/stats", app.KumaMonitorStats)
		api.GET("/npm/proxy-hosts", app.NPMProxyHosts)
		api.GET("/service-links", app.ServiceLinks)
		api.GET("/notify/missing", app.NotifyMissing)
		api.GET("/logs", app.LogsHandler)
		api.GET("/logs/stream", app.LogsStreamSSE)
		api.GET("/dashboard", app.Dashboard)
		api.GET("/authelia/status", app.AutheliaStatus)
		api.GET("/authelia/coverage", app.AutheliaCoverage)
		api.GET("/authelia/alerts", app.AutheliaAlerts)
		api.GET("/authelia/temp-access", app.AutheliaTempAccess)
		api.GET("/authelia/whitelist", app.AutheliaListWhitelist)
		api.GET("/authelia-instances", app.ListAutheliaInstances)
		api.GET("/kuma-instances", app.ListKumaInstances)
		api.GET("/npm-instances", app.ListNPMInstances)
		api.GET("/alert-rules", app.AlertRules)
		api.GET("/incidents", app.Incidents)
		api.GET("/notifications", app.ListNotifications)
		api.GET("/notifications/stream", app.NotificationsStream)

		// Admin-only user/invite reads.
		api.GET("/users", app.requireAdmin, app.ListAdminUsers)
		api.GET("/invites", app.requireAdmin, app.ListInvites)
		api.GET("/audit", app.requireAdmin, app.AuditLogList)

		// Token lifecycle (session-only, owner-scoped)
		api.POST("/tokens", app.CreateToken)
		api.GET("/tokens", app.ListTokens)
		api.POST("/tokens/:id/revoke", app.RevokeToken)
		api.POST("/tokens/:id/rotate", app.RotateToken)

		// Mutation subgroup: every state-changing route below requires auth.
		// OIDC off: session AND bearer token (secure-api-mutations).
		// OIDC on: valid OIDC session OR valid bearer token (automation +
		// NPM forward-auth bypass for Bearer calls). Future mutation routes
		// MUST be registered here so the protection cannot be omitted.
		mut := api.Group("")
		app.useMutationAuth(mut)
		{
			mut.POST("/settings", app.SaveSettings)
			mut.POST("/test/npm", app.TestNPM)
			mut.POST("/kuma-instances", app.CreateKumaInstance)
			mut.PUT("/kuma-instances/:id", app.UpdateKumaInstance)
			mut.DELETE("/kuma-instances/:id", app.DeleteKumaInstance)
			mut.POST("/kuma-instances/:id/test", app.TestKumaInstance)
			mut.POST("/npm-instances", app.CreateNPMInstance)
			mut.PUT("/npm-instances/:id", app.UpdateNPMInstance)
			mut.DELETE("/npm-instances/:id", app.DeleteNPMInstance)
			mut.POST("/npm-instances/:id/test", app.TestNPMInstance)
			mut.POST("/sync/docker", app.DockerSync)
			mut.POST("/sync/npm", app.NPMSync)
			mut.POST("/reconcile", app.Reconcile)
			mut.POST("/monitors", app.CreateKumaMonitor)
			mut.PUT("/monitors/:kumaId", app.UpdateKumaMonitor)
			mut.DELETE("/monitors/:kumaId", app.DeleteKumaMonitor)
			mut.POST("/monitors/:kumaId/pause", app.PauseKumaMonitor)
			mut.POST("/monitors/:kumaId/resume", app.ResumeKumaMonitor)
			mut.PUT("/monitors/:kumaId/tags", app.SetMonitorTags)
			mut.POST("/npm/proxy-hosts", app.CreateNPMProxyHost)
			mut.PUT("/npm/proxy-hosts/:id", app.UpdateNPMProxyHost)
			mut.POST("/service-links", app.CreateServiceLink)
			mut.PUT("/service-links/:id", app.UpdateServiceLink)
			mut.DELETE("/service-links/:id", app.DeleteServiceLink)
			mut.POST("/service-links/:id/refresh", app.RefreshServiceLink)
			mut.POST("/notify/test", app.NotifyTest)
			mut.POST("/alert-rules", app.CreateAlertRule)
			mut.PUT("/alert-rules/:id", app.UpdateAlertRule)
			mut.DELETE("/alert-rules/:id", app.DeleteAlertRule)
			mut.POST("/incidents/:id/ack", app.AckIncident)
			mut.POST("/incidents/:id/resolve", app.ResolveIncident)
			mut.POST("/authelia/alerts/:id/resolve", app.AutheliaResolveAlert)
			mut.POST("/authelia/temp-access", app.requireAdmin, app.AutheliaAddTempAccess)
			mut.POST("/authelia/temp-access/:id/revoke", app.requireAdmin, app.AutheliaRevokeTempAccess)
			mut.POST("/authelia/whitelist", app.requireAdmin, app.AutheliaAddWhitelist)
			mut.POST("/authelia/whitelist/remove", app.requireAdmin, app.AutheliaRemoveWhitelist)
			mut.POST("/authelia/sync", app.AutheliaSync)
			mut.POST("/users", app.requireAdmin, app.CreateAdminUser)
			mut.DELETE("/users/:id", app.requireAdmin, app.DeleteAdminUser)
			mut.POST("/invites", app.requireAdmin, app.CreateInvite)
			mut.POST("/invites/:id/revoke", app.requireAdmin, app.RevokeInvite)
			mut.POST("/invites/:id/send-email", app.requireAdmin, app.SendInviteEmail)
			mut.POST("/email/test", app.SendTestEmail)
			mut.POST("/authelia-instances", app.CreateAutheliaInstance)
			mut.PUT("/authelia-instances/:id", app.UpdateAutheliaInstance)
			mut.DELETE("/authelia-instances/:id", app.DeleteAutheliaInstance)
			mut.POST("/authelia-instances/:id/test", app.TestAutheliaInstance)
			mut.PUT("/notifications/preferences", app.UpdateNotificationPreferences)
			mut.POST("/notifications/subscriptions", app.CreatePushSubscription)
			mut.DELETE("/notifications/subscriptions", app.DeletePushSubscription)
			mut.POST("/notifications/devices", app.RegisterPushDevice)
			mut.DELETE("/notifications/devices/:id", app.DeletePushDevice)
			mut.POST("/notifications/test", app.TestPushNotification)
			mut.POST("/notifications/vapid", app.GenerateVAPIDKeysHandler)
		}
	}

	// Start periodic sync scheduler (if SYNC_INTERVAL > 0)
	syncInterval := getEnvInt("SYNC_INTERVAL", 0)
	if syncInterval > 0 {
		go app.startSyncScheduler(ctx, syncInterval)
	}

	// Start recurrent missing-items notification scheduler (if enabled & configured)
	startupSettings := app.settings()
	if startupSettings.NotifyEnabled && startupSettings.GotifyURL != "" && startupSettings.GotifyToken != "" {
		go app.startNotifyScheduler(ctx)
	}

	// Start docker event watcher + retention purge (if the engine is reachable)
	if app.dockerClient != nil {
		go app.startDockerWatcher(ctx)
		go app.runDockerEventPurge(ctx)
	}

	// Start periodic reconcile scheduler (if enabled)
	if startupSettings.ReconcileEnabled && startupSettings.ReconcileIntervalMinutes > 0 {
		go app.startReconcileScheduler(ctx)
	}

	go app.startSnapshotRefresher(ctx)

	// Start alert rule evaluation scheduler. The loop idles when the master
	// switch is off, so enabling alerts at runtime needs no restart.
	go app.startAlertScheduler(ctx)

	// Session cleanup goroutine
	go func() {
		for {
			time.Sleep(15 * time.Minute)
			if n, err := app.database.CleanupSessions(); err != nil {
				logging.LogError("app", "failed to clean up expired sessions", slog.String("error", err.Error()))
			} else if n > 0 {
				logging.LogDebug("app", "removed expired sessions", slog.Int64("count", n))
			}
		}
	}()

	fmt.Printf("synapse v%s listening on %s\n", version, addr)

	srv := &http.Server{Addr: addr, Handler: r}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			// Don't os.Exit here — that would skip the deferred telemetry
			// shutdown and lose buffered spans. Cancel ctx so main() unwinds
			// through the normal shutdown path.
			log.Printf("server error: %v", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Println("shutting down server...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("server shutdown error: %v", err)
	}
}

func (app *App) HandleCheckSetup(c *gin.Context) {
	count, err := app.database.CountAdminUsersCtx(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"setup": count > 0})
}

func (app *App) HandleLogin(c *gin.Context) {
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Setup    bool   `json:"setup"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}

	count, _ := app.database.CountAdminUsersCtx(c.Request.Context())

	if input.Setup && count > 0 {
		app.recordAudit(c, auditParams{
			Action:     "auth.setup.denied",
			EntityType: "user",
			Summary:    fmt.Sprintf("rejected setup attempt after initial administrator already exists (%q)", input.Username),
			Metadata:   map[string]any{"reason": "setup_already_completed"},
			Outcome:    "denied",
			HTTPStatus: http.StatusForbidden,
			Actor:      &auditActor{ActorType: "anonymous", ActorUsername: strings.TrimSpace(input.Username), AuthMethod: "password"},
		})
		c.JSON(http.StatusForbidden, gin.H{"error": "Setup already completed"})
		return
	}

	if count == 0 {
		if len(input.Password) < 8 {
			app.recordAudit(c, auditParams{
				Action:     "auth.setup.failure",
				EntityType: "user",
				Summary:    fmt.Sprintf("failed initial administrator setup for %q: password too short", strings.TrimSpace(input.Username)),
				Metadata:   map[string]any{"reason": "password_too_short"},
				Outcome:    "failure",
				HTTPStatus: http.StatusBadRequest,
				Actor:      &auditActor{ActorType: "anonymous", ActorUsername: strings.TrimSpace(input.Username), AuthMethod: "password"},
			})
			c.JSON(http.StatusBadRequest, gin.H{"error": "Password must be at least 8 characters"})
			return
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
		if err != nil {
			app.recordAudit(c, auditParams{
				Action:     "auth.setup.failure",
				EntityType: "user",
				Summary:    "initial administrator setup failed while hashing password",
				Metadata:   map[string]any{"reason": "hash_failed"},
				Outcome:    "failure",
				HTTPStatus: http.StatusInternalServerError,
				Actor:      &auditActor{ActorType: "anonymous", ActorUsername: strings.TrimSpace(input.Username), AuthMethod: "password"},
			})
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to hash password"})
			return
		}
		userID, err := app.database.CreateAdminUser(input.Username, string(hash))
		if err != nil {
			app.recordAudit(c, auditParams{
				Action:     "auth.setup.failure",
				EntityType: "user",
				Summary:    fmt.Sprintf("initial administrator setup failed for %q: username unavailable", strings.TrimSpace(input.Username)),
				Metadata:   map[string]any{"reason": "username_exists"},
				Outcome:    "failure",
				HTTPStatus: http.StatusConflict,
				Actor:      &auditActor{ActorType: "anonymous", ActorUsername: strings.TrimSpace(input.Username), AuthMethod: "password"},
			})
			c.JSON(http.StatusConflict, gin.H{"error": "username already exists"})
			return
		}
		if !app.createSession(c, userID, false, "", nil) {
			app.recordAudit(c, auditParams{
				Action:     "auth.setup.failure",
				EntityType: "user",
				EntityID:   auditEntityID(userID),
				Summary:    fmt.Sprintf("initial administrator %q created but session creation failed", input.Username),
				Metadata:   map[string]any{"reason": "session_failed"},
				Outcome:    "failure",
				HTTPStatus: http.StatusInternalServerError,
				Actor:      &auditActor{ActorType: "admin", ActorID: auditEntityID(userID), ActorUsername: input.Username, ActorRole: "admin", AuthMethod: "password"},
			})
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create session"})
			return
		}
		app.recordAudit(c, auditParams{
			Action:     "auth.setup.success",
			EntityType: "user",
			EntityID:   auditEntityID(userID),
			Summary:    fmt.Sprintf("%s created the initial administrator account", input.Username),
			Metadata:   map[string]any{"username": input.Username, "is_admin": true},
			Outcome:    "success",
			HTTPStatus: http.StatusOK,
			Actor:      &auditActor{ActorType: "admin", ActorID: auditEntityID(userID), ActorUsername: input.Username, ActorRole: "admin", AuthMethod: "password"},
		})
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}

	user, err := app.database.GetAdminUserCtx(c.Request.Context(), input.Username)
	if err != nil {
		app.recordAudit(c, auditParams{
			Action:     "auth.login.failure",
			EntityType: "user",
			Summary:    fmt.Sprintf("failed sign-in for %q: invalid credentials", strings.TrimSpace(input.Username)),
			Metadata:   map[string]any{"reason": "invalid_credentials"},
			Outcome:    "failure",
			HTTPStatus: http.StatusUnauthorized,
			Actor:      &auditActor{ActorType: "anonymous", ActorUsername: strings.TrimSpace(input.Username), AuthMethod: "password"},
		})
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(input.Password)); err != nil {
		app.recordAudit(c, auditParams{
			Action:     "auth.login.failure",
			EntityType: "user",
			EntityID:   auditEntityID(user.ID),
			Summary:    fmt.Sprintf("failed sign-in for %q: invalid credentials", user.Username),
			Metadata:   map[string]any{"reason": "invalid_credentials"},
			Outcome:    "failure",
			HTTPStatus: http.StatusUnauthorized,
			Actor:      &auditActor{ActorType: "anonymous", ActorUsername: user.Username, ActorID: auditEntityID(user.ID), AuthMethod: "password"},
		})
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
		return
	}

	if !app.createSession(c, user.ID, false, "", nil) {
		app.recordAudit(c, auditParams{
			Action:     "auth.login.failure",
			EntityType: "user",
			EntityID:   auditEntityID(user.ID),
			Summary:    fmt.Sprintf("sign-in for %q failed: could not create session", user.Username),
			Metadata:   map[string]any{"reason": "session_failed"},
			Outcome:    "failure",
			HTTPStatus: http.StatusInternalServerError,
			Actor:      &auditActor{ActorType: "anonymous", ActorUsername: user.Username, ActorID: auditEntityID(user.ID), AuthMethod: "password"},
		})
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create session"})
		return
	}
	role := "user"
	actorType := "user"
	if user.IsAdmin {
		role = "admin"
		actorType = "admin"
	}
	app.recordAudit(c, auditParams{
		Action:     "auth.login.success",
		EntityType: "user",
		EntityID:   auditEntityID(user.ID),
		Summary:    fmt.Sprintf("%s signed in", user.Username),
		Metadata:   map[string]any{"is_admin": user.IsAdmin, "auth_method": "password"},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
		Actor:      &auditActor{ActorType: actorType, ActorID: auditEntityID(user.ID), ActorUsername: user.Username, ActorRole: role, AuthMethod: "password"},
	})
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (app *App) HandleLogout(c *gin.Context) {
	actor := app.resolveAuditActor(c)
	sessionID, err := c.Cookie("session")
	if err == nil && sessionID != "" {
		_ = app.database.DeleteSession(sessionID)
	}
	c.SetSameSite(http.SameSiteStrictMode)
	c.SetCookie("session", "", -1, "/", "", secureCookie(c), true)
	for _, n := range []string{"oidc_state", "oidc_nonce", "oidc_verifier"} {
		c.SetCookie(n, "", -1, "/", "", false, true)
	}
	app.recordAudit(c, auditParams{
		Action:     "auth.logout",
		EntityType: "user",
		EntityID:   actor.ActorID,
		Summary:    fmt.Sprintf("%s signed out", auditActorLabel(actor)),
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// HandleOIDCStatus reports whether OIDC login is configured (no secrets).
func (app *App) HandleOIDCStatus(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"enabled": app.oidcEnabled(), "issuer": app.oidcCfg.Issuer})
}

// HandleOIDCLogin starts Authorization Code + PKCE S256 against Authelia.
func (app *App) HandleOIDCLogin(c *gin.Context) {
	oauthCfg, _ := app.oidcRuntime()
	if !app.oidcEnabled() || oauthCfg == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "oidc not configured"})
		return
	}
	state, err := auth.GenerateStateNonce()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state"})
		return
	}
	nonce, err := auth.GenerateStateNonce()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate nonce"})
		return
	}
	verifier, err := auth.GenerateVerifier()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate verifier"})
		return
	}
	c.SetCookie("oidc_state", state, 300, "/", "", false, true)
	c.SetCookie("oidc_nonce", nonce, 300, "/", "", false, true)
	c.SetCookie("oidc_verifier", verifier, 300, "/", "", false, true)
	url := oauthCfg.AuthCodeURL(state,
		oauth2.SetAuthURLParam("nonce", nonce),
		oauth2.SetAuthURLParam("code_challenge", auth.ChallengeS256(verifier)),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"))
	c.Redirect(http.StatusFound, url)
}

// HandleOIDCCallback validates state/nonce, exchanges the code, verifies the
// ID token, enforces email_verified, links/provisions the user by email, and
// creates an OIDC session.
func (app *App) HandleOIDCCallback(c *gin.Context) {
	// fail records the OIDC failure (never state/nonce/code/tokens) and writes
	// the same error response the handler returned before audit logging.
	fail := func(status int, message, reason string) {
		app.recordAudit(c, auditParams{
			Action:     "auth.oidc.failure",
			EntityType: "user",
			Summary:    "OIDC sign-in failed: " + reason,
			Metadata:   map[string]any{"reason": reason},
			Outcome:    "failure",
			HTTPStatus: status,
			Actor:      &auditActor{ActorType: "anonymous", AuthMethod: "oidc"},
		})
		c.JSON(status, gin.H{"error": message})
	}

	oauthCfg, oidcVerifier := app.oidcRuntime()
	if !app.oidcEnabled() || oauthCfg == nil || oidcVerifier == nil {
		fail(http.StatusNotFound, "oidc not configured", "not_configured")
		return
	}
	state, err := c.Cookie("oidc_state")
	if err != nil || state == "" || c.Query("state") != state {
		fail(http.StatusUnauthorized, "invalid state", "invalid_state")
		return
	}
	nonce, err := c.Cookie("oidc_nonce")
	if err != nil || nonce == "" {
		fail(http.StatusUnauthorized, "invalid nonce", "missing_nonce")
		return
	}
	verifier, err := c.Cookie("oidc_verifier")
	if err != nil || verifier == "" {
		fail(http.StatusUnauthorized, "invalid verifier", "missing_verifier")
		return
	}
	if ec := c.Query("error"); ec != "" {
		fail(http.StatusUnauthorized, "oidc: "+ec, "provider_error")
		return
	}
	code := c.Query("code")
	if code == "" {
		fail(http.StatusBadRequest, "missing code", "missing_code")
		return
	}
	ctx := c.Request.Context()
	token, err := oauthCfg.Exchange(ctx, code, oauth2.SetAuthURLParam("code_verifier", verifier))
	if err != nil {
		fail(http.StatusUnauthorized, "code exchange failed", "code_exchange_failed")
		return
	}
	rawID, ok := token.Extra("id_token").(string)
	if !ok || rawID == "" {
		fail(http.StatusUnauthorized, "missing id_token", "missing_id_token")
		return
	}
	idToken, err := oidcVerifier.Verify(ctx, rawID)
	if err != nil {
		fail(http.StatusUnauthorized, "invalid id_token", "invalid_id_token")
		return
	}
	var nonceClaims struct {
		Nonce string `json:"nonce"`
	}
	if err := idToken.Claims(&nonceClaims); err != nil || nonceClaims.Nonce != nonce {
		fail(http.StatusUnauthorized, "invalid nonce", "nonce_mismatch")
		return
	}
	var claims auth.Claims
	if err := idToken.Claims(&claims); err != nil {
		fail(http.StatusUnauthorized, "invalid claims", "invalid_claims")
		return
	}
	if err := claims.Validate(); err != nil {
		fail(http.StatusUnauthorized, err.Error(), "claims_rejected")
		return
	}
	userID, err := auth.LinkOrProvisionWithGroups(app.database, claims.Email, claims.Sub, claims.Groups)
	if err != nil {
		fail(http.StatusInternalServerError, "failed to provision user", "provision_failed")
		return
	}
	if !app.createSession(c, userID, true, claims.Email, claims.Groups) {
		fail(http.StatusInternalServerError, "failed to create session", "session_failed")
		return
	}
	for _, n := range []string{"oidc_state", "oidc_nonce", "oidc_verifier"} {
		c.SetCookie(n, "", -1, "/", "", false, true)
	}
	role := "user"
	actorType := "user"
	if auth.IsAdminGroup(claims.Groups) {
		role = "admin"
		actorType = "admin"
	}
	app.recordAudit(c, auditParams{
		Action:     "auth.oidc.login.success",
		EntityType: "user",
		EntityID:   auditEntityID(userID),
		Summary:    fmt.Sprintf("%s signed in via OIDC", claims.Email),
		Metadata:   map[string]any{"email": claims.Email, "groups": claims.Groups, "is_admin": role == "admin"},
		Outcome:    "success",
		HTTPStatus: http.StatusFound,
		Actor:      &auditActor{ActorType: actorType, ActorID: auditEntityID(userID), ActorUsername: claims.Email, ActorRole: role, AuthMethod: "oidc"},
	})
	c.Redirect(http.StatusFound, "/")
}

// sessionUserID returns the authenticated user id set by authMiddleware.
func sessionUserID(c *gin.Context) (int64, bool) {
	v, ok := c.Get("user_id")
	if !ok {
		return 0, false
	}
	id, ok := v.(int64)
	return id, ok
}

// CreateToken provisions a new bearer API token owned by the session user.
// The plaintext secret is returned exactly once; only its hash is stored.
func (app *App) CreateToken(c *gin.Context) {
	userID, ok := sessionUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
		return
	}
	var input struct {
		Name          string `json:"name"`
		ExpiresInDays int    `json:"expires_in_days"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if strings.TrimSpace(input.Name) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	var expiresAt *time.Time
	if input.ExpiresInDays > 0 {
		t := time.Now().Add(time.Duration(input.ExpiresInDays) * 24 * time.Hour)
		expiresAt = &t
	}
	secret := generateAPIToken()
	if secret == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate token"})
		return
	}
	id, err := app.database.CreateAPIToken(userID, input.Name, hashToken(secret), expiresAt)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create token"})
		return
	}
	expiresLabel := ""
	if expiresAt != nil {
		expiresLabel = expiresAt.UTC().Format(time.RFC3339)
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "auth.token.create",
		EntityType: "token",
		EntityID:   auditEntityID(id),
		Summary:    fmt.Sprintf("%s created API token %q (#%d)", auditActorLabel(actor), input.Name, id),
		Metadata:   map[string]any{"name": input.Name, "expires_at": expiresLabel, "owner_id": userID},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{
		"id":         id,
		"name":       input.Name,
		"token":      secret, // one-time display
		"created_at": time.Now(),
		"expires_at": expiresAt,
	})
}

// ListTokens returns metadata for the session user's tokens. Secrets are never
// included; only the hash is stored and it is not exposed.
func (app *App) ListTokens(c *gin.Context) {
	userID, ok := sessionUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
		return
	}
	tokens, err := app.database.ListAPITokens(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list tokens"})
		return
	}
	c.JSON(http.StatusOK, tokens)
}

// getOwnedToken loads a token by id and verifies it belongs to the session
// user. Writes the error response and returns nil when access is denied.
func (app *App) getOwnedToken(c *gin.Context) *db.APIToken {
	userID, ok := sessionUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
		return nil
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid token id"})
		return nil
	}
	token, err := app.database.GetAPITokenByID(id)
	if err != nil || token == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "token not found"})
		return nil
	}
	if token.OwnerID != userID {
		c.JSON(http.StatusForbidden, gin.H{"error": "token belongs to another user"})
		return nil
	}
	return token
}

// RevokeToken revokes an owned token. Revoked tokens fail bearer validation
// immediately, so no mutation can be performed with them.
func (app *App) RevokeToken(c *gin.Context) {
	token := app.getOwnedToken(c)
	if token == nil {
		return
	}
	if err := app.database.RevokeAPIToken(token.ID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to revoke token"})
		return
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "auth.token.revoke",
		EntityType: "token",
		EntityID:   auditEntityID(token.ID),
		Summary:    fmt.Sprintf("%s revoked API token %q (#%d)", auditActorLabel(actor), token.Name, token.ID),
		Metadata:   map[string]any{"name": token.Name, "owner_id": token.OwnerID},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "revoked", "id": token.ID})
}

// RotateToken replaces an owned token's secret with a fresh one. The previous
// secret stops working immediately; the new secret is returned once.
func (app *App) RotateToken(c *gin.Context) {
	token := app.getOwnedToken(c)
	if token == nil {
		return
	}
	secret := generateAPIToken()
	if secret == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate token"})
		return
	}
	if err := app.database.RotateAPIToken(token.ID, hashToken(secret)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to rotate token"})
		return
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "auth.token.rotate",
		EntityType: "token",
		EntityID:   auditEntityID(token.ID),
		Summary:    fmt.Sprintf("%s rotated API token %q (#%d)", auditActorLabel(actor), token.Name, token.ID),
		Metadata:   map[string]any{"name": token.Name, "owner_id": token.OwnerID},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{
		"id":    token.ID,
		"token": secret, // one-time display
	})
}

func (app *App) DashboardPage(c *gin.Context) {
	c.Header("Cache-Control", "no-cache")
	c.HTML(http.StatusOK, "index.html", gin.H{
		"Version": version,
	})
}

func (app *App) GetSettings(c *gin.Context) {
	s := app.settings()
	// Check if NPM/Authelia instances have been migrated
	npmInstances, _ := app.database.GetNPMInstances()
	npmMigrated := len(npmInstances) > 0
	autheliaInstances, _ := app.database.GetAutheliaInstances()
	autheliaMigrated := len(autheliaInstances) > 0
	c.JSON(http.StatusOK, gin.H{
		"compose_path":                   s.ComposePath,
		"npm_host":                       s.NPMHost,
		"npm_user":                       s.NPMUser,
		"npm_pass":                       mask(s.NPMPass),
		"npm_migrated":                   npmMigrated,
		"authelia_config_path":           s.AutheliaConfigPath,
		"authelia_db_path":               s.AutheliaDBPath,
		"authelia_sync_enabled":          s.AutheliaSyncEnabled,
		"authelia_default_policy":        s.AutheliaDefaultPolicy,
		"authelia_sync_overrides":        s.AutheliaSyncOverrides,
		"authelia_migrated":              autheliaMigrated,
		"otel_endpoint":                  s.OTelEndpoint,
		"otel_enabled":                   s.OTelEnabled,
		"eink_enabled":                   s.EinkEnabled,
		"trmnl_api_token":                mask(s.TrmnlApiToken),
		"notify_enabled":                 s.NotifyEnabled,
		"notify_interval_minutes":        s.NotifyIntervalMinutes,
		"gotify_url":                     s.GotifyURL,
		"gotify_token":                   mask(s.GotifyToken),
		"gotify_priority":                s.GotifyPriority,
		"notify_channels":                maskChannelsDoc(s.NotifyChannels),
		"docker_socket":                  s.DockerSocket,
		"docker_events_enabled":          s.DockerEventsEnabled,
		"docker_events_retention_days":   s.DockerEventsRetentionDays,
		"reconcile_enabled":              s.ReconcileEnabled,
		"reconcile_interval_minutes":     s.ReconcileIntervalMinutes,
		"reconcile_dry_run_default":      s.ReconcileDryRunDefault,
		"notify_docker_die":              s.NotifyDockerDie,
		"notify_docker_health":           s.NotifyDockerHealth,
		"notify_docker_image":            s.NotifyDockerImage,
		"notify_reconcile":               s.NotifyReconcile,
		"notify_alerts":                  s.NotifyAlerts,
		"notify_sync":                    s.NotifySync,
		"notify_cooldown_minutes":        s.NotifyCooldownMinutes,
		"notify_persistent":              s.NotifyPersistent,
		"alerts_enabled":                 s.AlertsEnabled,
		"alert_eval_interval_seconds":    s.AlertEvalIntervalSeconds,
		"alert_reminder_minutes":         s.AlertReminderMinutes,
		"kuma_default_tags":              s.KumaDefaultTags,
		"push_enabled":                   s.PushEnabled,
		"notify_new_item":                s.NotifyNewItem,
		"web_push_enabled":               s.WebPushEnabled,
		"web_push_vapid_public_key":      s.WebPushVAPIDPublicKey,
		"web_push_vapid_private_key":     mask(s.WebPushVAPIDPrivateKey),
		"web_push_vapid_private_key_set": s.WebPushVAPIDPrivateKey != "",
		"web_push_subject":               s.WebPushSubject,
		"fcm_enabled":                    s.FCMEnabled,
		"fcm_project_id":                 s.FCMProjectID,
		"fcm_service_account_json":       mask(s.FCMServiceAccountJSON),
		"fcm_service_account_json_set":   s.FCMServiceAccountJSON != "",
		"fcm_android_channel_id":         s.FCMAndroidChannelID,
		"smtp_enabled":                   s.SMTPEnabled,
		"smtp_host":                      s.SMTPHost,
		"smtp_port":                      s.SMTPPort,
		"smtp_security":                  s.SMTPSecurity,
		"smtp_username":                  s.SMTPUsername,
		"smtp_password":                  mask(s.SMTPPassword),
		"smtp_password_set":              s.SMTPPassword != "",
		"smtp_from_email":                s.SMTPFromEmail,
		"smtp_from_name":                 s.SMTPFromName,
		"public_url":                     s.PublicURL,
	})
}

func (app *App) SaveSettings(c *gin.Context) {
	// Parse raw JSON to detect which fields were explicitly sent
	var raw map[string]json.RawMessage
	if err := c.ShouldBindJSON(&raw); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Only save fields that were explicitly sent in the request body
	pairs := make(map[string]string)

	// Legacy npm_host/user/pass are deprecated — log warning if sent, ignore.
	if _, ok := raw["npm_host"]; ok {
		logging.LogWarn("app", "Legacy npm_host setting is deprecated, use NPM API instead")
	}
	if _, ok := raw["npm_user"]; ok {
		logging.LogWarn("app", "Legacy npm_user setting is deprecated, use NPM API instead")
	}
	if _, ok := raw["npm_pass"]; ok {
		logging.LogWarn("app", "Legacy npm_pass setting is deprecated, use NPM API instead")
	}
	// Legacy authelia_* settings are deprecated — warn if sent, ignore.
	if _, ok := raw["authelia_config_path"]; ok {
		logging.LogWarn("app", "Legacy authelia_config_path setting is deprecated, use Authelia API instead")
	}
	if _, ok := raw["authelia_db_path"]; ok {
		logging.LogWarn("app", "Legacy authelia_db_path setting is deprecated, use Authelia API instead")
	}
	if _, ok := raw["authelia_sync_enabled"]; ok {
		logging.LogWarn("app", "Legacy authelia_sync_enabled setting is deprecated, use Authelia API instead")
	}
	if _, ok := raw["authelia_default_policy"]; ok {
		logging.LogWarn("app", "Legacy authelia_default_policy setting is deprecated, use Authelia API instead")
	}
	if _, ok := raw["authelia_sync_overrides"]; ok {
		logging.LogWarn("app", "Legacy authelia_sync_overrides setting is deprecated, use Authelia API instead")
	}
	if v, ok := raw["compose_path"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["compose_path"] = val
	}
	if v, ok := raw["otel_endpoint"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["otel_endpoint"] = val
	}
	if v, ok := raw["otel_enabled"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["otel_enabled"] = strconv.FormatBool(val)
	}
	if v, ok := raw["eink_enabled"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["eink_enabled"] = strconv.FormatBool(val)
	}
	if v, ok := raw["trmnl_api_token"]; ok {
		var val string
		json.Unmarshal(v, &val)
		// Blank or masked input means "keep current"; the token is write-only
		// from the settings API and never returned in clear text.
		if val != "" && val != "****" {
			pairs["trmnl_api_token"] = val
		}
	}
	if v, ok := raw["notify_enabled"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["notify_enabled"] = strconv.FormatBool(val)
	}
	if v, ok := raw["notify_interval_minutes"]; ok {
		var val int
		json.Unmarshal(v, &val)
		if val < 1 {
			val = 1
		}
		pairs["notify_interval_minutes"] = strconv.Itoa(val)
	}
	if v, ok := raw["gotify_url"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["gotify_url"] = val
	}
	if v, ok := raw["gotify_token"]; ok {
		var val string
		json.Unmarshal(v, &val)
		// Masked token means "keep current" — skip writing so the stored
		// value is preserved. An explicit empty string clears the token.
		if val != "****" {
			pairs["gotify_token"] = val
		}
	}
	if v, ok := raw["notify_channels"]; ok {
		var val string
		if err := json.Unmarshal(v, &val); err == nil && strings.TrimSpace(val) != "" {
			cfgs, perr := channels.ParseChannels(val)
			if perr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": perr.Error()})
				return
			}
			// Masked per-channel tokens mean "keep current": merge tokens
			// from the stored document back in before persisting.
			if cur, cerr := channels.ParseChannels(app.settings().NotifyChannels); cerr == nil {
				for i := range cfgs {
					if cfgs[i].Token == "****" {
						cfgs[i].Token = ""
						for _, c := range cur {
							if c.Type == cfgs[i].Type && c.URL == cfgs[i].URL {
								cfgs[i].Token = c.Token
								break
							}
						}
					}
				}
			}
			if out, merr := json.Marshal(cfgs); merr == nil {
				val = string(out)
			}
			pairs["notify_channels"] = val
		} else if err == nil {
			pairs["notify_channels"] = ""
		}
	}
	if v, ok := raw["gotify_priority"]; ok {
		var val int
		json.Unmarshal(v, &val)
		if val < 0 {
			val = 0
		}
		if val > 10 {
			val = 10
		}
		pairs["gotify_priority"] = strconv.Itoa(val)
	}

	// Docker event tracking + reconcile settings
	if v, ok := raw["docker_socket"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["docker_socket"] = val
	}
	if v, ok := raw["docker_events_enabled"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["docker_events_enabled"] = strconv.FormatBool(val)
	}
	if v, ok := raw["docker_events_retention_days"]; ok {
		var val int
		json.Unmarshal(v, &val)
		if val < 1 {
			val = 1
		}
		if val > 3650 {
			val = 3650
		}
		pairs["docker_events_retention_days"] = strconv.Itoa(val)
	}
	if v, ok := raw["reconcile_enabled"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["reconcile_enabled"] = strconv.FormatBool(val)
	}
	if v, ok := raw["reconcile_interval_minutes"]; ok {
		var val int
		json.Unmarshal(v, &val)
		if val < 1 {
			val = 1
		}
		pairs["reconcile_interval_minutes"] = strconv.Itoa(val)
	}
	if v, ok := raw["reconcile_dry_run_default"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["reconcile_dry_run_default"] = strconv.FormatBool(val)
	}
	if v, ok := raw["notify_docker_die"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["notify_docker_die"] = strconv.FormatBool(val)
	}
	if v, ok := raw["notify_docker_health"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["notify_docker_health"] = strconv.FormatBool(val)
	}
	if v, ok := raw["notify_docker_image"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["notify_docker_image"] = strconv.FormatBool(val)
	}
	if v, ok := raw["notify_reconcile"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["notify_reconcile"] = strconv.FormatBool(val)
	}
	if v, ok := raw["notify_alerts"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["notify_alerts"] = strconv.FormatBool(val)
	}
	if v, ok := raw["notify_sync"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["notify_sync"] = strconv.FormatBool(val)
	}
	if v, ok := raw["alerts_enabled"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["alerts_enabled"] = strconv.FormatBool(val)
	}
	if v, ok := raw["alert_eval_interval_seconds"]; ok {
		var val int
		json.Unmarshal(v, &val)
		if val < 10 {
			val = 10
		}
		if val > 3600 {
			val = 3600
		}
		pairs["alert_eval_interval_seconds"] = strconv.Itoa(val)
	}
	if v, ok := raw["alert_reminder_minutes"]; ok {
		var val int
		json.Unmarshal(v, &val)
		if val < 0 {
			val = 0
		}
		if val > 1440 {
			val = 1440
		}
		pairs["alert_reminder_minutes"] = strconv.Itoa(val)
	}
	if v, ok := raw["notify_cooldown_minutes"]; ok {
		var val int
		json.Unmarshal(v, &val)
		if val < 1 {
			val = 1
		}
		if val > 1440 {
			val = 1440
		}
		pairs["notify_cooldown_minutes"] = strconv.Itoa(val)
	}
	if v, ok := raw["notify_persistent"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["notify_persistent"] = strconv.FormatBool(val)
	}
	if v, ok := raw["kuma_default_tags"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["kuma_default_tags"] = val
	}

	// Push notifications (Web Push + FCM). Secrets follow the existing
	// write-only contract: "****" or blank means "keep the stored value".
	if v, ok := raw["push_enabled"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["push_enabled"] = strconv.FormatBool(val)
	}
	if v, ok := raw["notify_new_item"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["notify_new_item"] = strconv.FormatBool(val)
	}
	if v, ok := raw["web_push_enabled"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["web_push_enabled"] = strconv.FormatBool(val)
	}
	if v, ok := raw["web_push_vapid_public_key"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["web_push_vapid_public_key"] = val
	}
	if v, ok := raw["web_push_vapid_private_key"]; ok {
		var val string
		json.Unmarshal(v, &val)
		if val != "" && val != "****" {
			pairs["web_push_vapid_private_key"] = val
		}
	}
	if v, ok := raw["web_push_subject"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["web_push_subject"] = val
	}
	if v, ok := raw["fcm_enabled"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["fcm_enabled"] = strconv.FormatBool(val)
	}
	if v, ok := raw["fcm_project_id"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["fcm_project_id"] = val
	}
	if v, ok := raw["fcm_service_account_json"]; ok {
		var val string
		json.Unmarshal(v, &val)
		if val != "" && val != "****" {
			pairs["fcm_service_account_json"] = val
		}
	}
	if v, ok := raw["fcm_android_channel_id"]; ok {
		var val string
		json.Unmarshal(v, &val)
		if strings.TrimSpace(val) == "" {
			val = "synapse_general"
		}
		pairs["fcm_android_channel_id"] = val
	}

	// Email / SMTP delivery settings.
	if v, ok := raw["smtp_enabled"]; ok {
		var val bool
		json.Unmarshal(v, &val)
		pairs["smtp_enabled"] = strconv.FormatBool(val)
	}
	if v, ok := raw["smtp_host"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["smtp_host"] = strings.TrimSpace(val)
	}
	if v, ok := raw["smtp_port"]; ok {
		var val int
		json.Unmarshal(v, &val)
		if val < 1 {
			val = 587
		}
		if val > 65535 {
			val = 65535
		}
		pairs["smtp_port"] = strconv.Itoa(val)
	}
	if v, ok := raw["smtp_security"]; ok {
		var val string
		json.Unmarshal(v, &val)
		val = strings.ToLower(strings.TrimSpace(val))
		if val == "" {
			val = "starttls"
		}
		switch val {
		case "starttls", "tls", "none":
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid smtp_security (use starttls, tls, or none)"})
			return
		}
		pairs["smtp_security"] = val
	}
	if v, ok := raw["smtp_username"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["smtp_username"] = strings.TrimSpace(val)
	}
	if v, ok := raw["smtp_password"]; ok {
		var val string
		json.Unmarshal(v, &val)
		// "****" keeps the stored secret; an explicit empty string clears it.
		if val != "****" {
			pairs["smtp_password"] = val
		}
	}
	if v, ok := raw["smtp_from_email"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["smtp_from_email"] = strings.TrimSpace(val)
	}
	if v, ok := raw["smtp_from_name"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["smtp_from_name"] = strings.TrimSpace(val)
	}
	if v, ok := raw["public_url"]; ok {
		var val string
		json.Unmarshal(v, &val)
		pairs["public_url"] = strings.TrimSpace(val)
	}

	if err := app.database.SaveSettingsMap(pairs); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	changed := make([]string, 0, len(pairs))
	for k := range pairs {
		changed = append(changed, k)
	}
	sort.Strings(changed)
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "settings.update",
		EntityType: "settings",
		EntityID:   "global",
		Summary:    fmt.Sprintf("%s updated %d setting(s)", auditActorLabel(actor), len(changed)),
		Metadata:   map[string]any{"changed_fields": changed},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "saved"})
}

func (app *App) TestNPM(c *gin.Context) {
	start := time.Now()
	logging.LogDebug("app", "Testing NPM connection")

	s := app.settings()
	var input db.Settings
	if err := c.ShouldBindJSON(&input); err == nil {
		if input.NPMHost != "" {
			s.NPMHost = input.NPMHost
		}
		if input.NPMUser != "" {
			s.NPMUser = input.NPMUser
		}
		if input.NPMPass != "" && input.NPMPass != "****" {
			s.NPMPass = input.NPMPass
		}
	}
	instances := app.kumaSnapshot(c.Request.Context())
	npmClients, _ := app.npmRegistry.All()
	proxies, err := synclib.GetNPMProxiesWithStatus(c.Request.Context(), npmClients, instances)
	if err != nil && len(proxies) == 0 {
		logging.LogError("app", "NPM connection test failed",
			slog.String("npm_host", s.NPMHost),
			slog.String("error", err.Error()),
			slog.Duration("duration", time.Since(start)),
		)
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": err.Error()})
		return
	}
	if err != nil {
		logging.LogError("app", "Partial NPM fetch failure during connection test",
			slog.String("npm_host", s.NPMHost),
			slog.String("error", err.Error()),
		)
	}
	logging.LogInfo("app", "NPM connection test successful",
		slog.String("npm_host", s.NPMHost),
		slog.Duration("duration", time.Since(start)),
	)
	c.JSON(http.StatusOK, gin.H{"ok": true, "message": "NPM connection successful"})
}

// ─── Kuma Instance Handlers ──────────────────────────────────────────────────

// kumaInstanceJSON is the JSON representation of a Kuma instance, with the
// password masked in responses.
type kumaInstanceJSON struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"created_at"`
}

func toKumaInstanceJSON(k *db.KumaInstance) kumaInstanceJSON {
	return kumaInstanceJSON{
		ID:        k.ID,
		Name:      k.Name,
		URL:       k.URL,
		Username:  k.Username,
		Password:  mask(k.Password),
		Enabled:   k.Enabled,
		CreatedAt: k.CreatedAt.Format(time.RFC3339),
	}
}

type npmInstanceJSON struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"created_at"`
}

func toNPMInstanceJSON(n *db.NPMInstance) npmInstanceJSON {
	return npmInstanceJSON{
		ID:        n.ID,
		Name:      n.Name,
		URL:       n.URL,
		Username:  n.Username,
		Password:  mask(n.Password),
		Enabled:   n.Enabled,
		CreatedAt: n.CreatedAt.Format(time.RFC3339),
	}
}

func (app *App) ListKumaInstances(c *gin.Context) {
	instances, err := app.database.GetKumaInstances()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	result := make([]kumaInstanceJSON, 0, len(instances))
	for i := range instances {
		result = append(result, toKumaInstanceJSON(&instances[i]))
	}
	c.JSON(http.StatusOK, result)
}

func (app *App) CreateKumaInstance(c *gin.Context) {
	var input struct {
		Name     string `json:"name"`
		URL      string `json:"url"`
		Username string `json:"username"`
		Password string `json:"password"`
		Enabled  *bool  `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if input.Name == "" || input.URL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name and url are required"})
		return
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	created, err := app.database.CreateKumaInstance(&db.KumaInstance{
		Name:     input.Name,
		URL:      input.URL,
		Username: input.Username,
		Password: input.Password,
		Enabled:  enabled,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "kuma_instance.create",
		EntityType: "kuma_instance",
		EntityID:   auditEntityID(created.ID),
		Summary:    fmt.Sprintf("%s created Kuma instance %q (#%d)", auditActorLabel(actor), created.Name, created.ID),
		Metadata:   map[string]any{"name": created.Name, "url": created.URL, "username": created.Username, "enabled": created.Enabled},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, toKumaInstanceJSON(created))
}

func (app *App) UpdateKumaInstance(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var input struct {
		Name     string `json:"name"`
		URL      string `json:"url"`
		Username string `json:"username"`
		Password string `json:"password"`
		Enabled  *bool  `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	existing, err := app.database.GetKumaInstance(id)
	if err != nil || existing == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "instance not found"})
		return
	}
	enabled := existing.Enabled
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	if err := app.database.UpdateKumaInstance(id, &db.KumaInstance{
		Name:     input.Name,
		URL:      input.URL,
		Username: input.Username,
		Password: input.Password, // empty = keep existing
		Enabled:  enabled,
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	app.kumaRegistry.Invalidate(int(id))
	updated, _ := app.database.GetKumaInstance(id)
	actor := app.resolveAuditActor(c)
	name := input.Name
	if updated != nil && updated.Name != "" {
		name = updated.Name
	}
	app.recordAudit(c, auditParams{
		Action:     "kuma_instance.update",
		EntityType: "kuma_instance",
		EntityID:   auditEntityID(id),
		Summary:    fmt.Sprintf("%s updated Kuma instance %q (#%d)", auditActorLabel(actor), name, id),
		Metadata:   map[string]any{"name": name, "url": input.URL, "username": input.Username, "enabled": enabled},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, toKumaInstanceJSON(updated))
}

func (app *App) DeleteKumaInstance(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	app.kumaRegistry.Invalidate(int(id))
	if err := app.database.DeleteKumaInstance(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "kuma_instance.delete",
		EntityType: "kuma_instance",
		EntityID:   auditEntityID(id),
		Summary:    fmt.Sprintf("%s deleted Kuma instance #%d", auditActorLabel(actor), id),
		Metadata:   map[string]any{"id": id},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}

func (app *App) TestKumaInstance(c *gin.Context) {
	start := time.Now()
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	inst, err := app.database.GetKumaInstance(id)
	if err != nil || inst == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "instance not found"})
		return
	}
	logging.LogDebug("app", "Testing Kuma instance connection",
		slog.String("instance", inst.Name),
		slog.String("kuma_url", inst.URL),
	)

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	api, err := app.kumaAPIFor(ctx, int(id))
	if err != nil {
		logging.LogError("app", "Kuma instance connection test failed",
			slog.String("instance", inst.Name),
			slog.String("kuma_url", inst.URL),
			slog.String("error", err.Error()),
			slog.Duration("duration", time.Since(start)),
		)
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": err.Error()})
		return
	}
	if err := api.Ping(ctx); err != nil {
		logging.LogError("app", "Kuma instance connection test failed",
			slog.String("instance", inst.Name),
			slog.String("kuma_url", inst.URL),
			slog.String("error", err.Error()),
			slog.Duration("duration", time.Since(start)),
		)
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": err.Error()})
		return
	}
	logging.LogInfo("app", "Kuma instance connection test successful",
		slog.String("instance", inst.Name),
		slog.String("kuma_url", inst.URL),
		slog.Duration("duration", time.Since(start)),
	)
	c.JSON(http.StatusOK, gin.H{"ok": true, "message": "Connected (login verified)"})
}

// --- NPM instance handlers ---

func (app *App) ListNPMInstances(c *gin.Context) {
	instances, err := app.database.GetNPMInstances()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	result := make([]npmInstanceJSON, 0, len(instances))
	for i := range instances {
		result = append(result, toNPMInstanceJSON(&instances[i]))
	}
	c.JSON(http.StatusOK, result)
}

func (app *App) CreateNPMInstance(c *gin.Context) {
	var input struct {
		Name     string `json:"name"`
		URL      string `json:"url"`
		Username string `json:"username"`
		Password string `json:"password"`
		Enabled  *bool  `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if input.Name == "" || input.URL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name and url are required"})
		return
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	created, err := app.database.CreateNPMInstance(&db.NPMInstance{
		Name:     input.Name,
		URL:      input.URL,
		Username: input.Username,
		Password: input.Password,
		Enabled:  enabled,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "npm_instance.create",
		EntityType: "npm_instance",
		EntityID:   auditEntityID(created.ID),
		Summary:    fmt.Sprintf("%s created NPM instance %q (#%d)", auditActorLabel(actor), created.Name, created.ID),
		Metadata:   map[string]any{"name": created.Name, "url": created.URL, "username": created.Username, "enabled": created.Enabled},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, toNPMInstanceJSON(created))
}

func (app *App) UpdateNPMInstance(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var input struct {
		Name     string `json:"name"`
		URL      string `json:"url"`
		Username string `json:"username"`
		Password string `json:"password"`
		Enabled  *bool  `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	existing, err := app.database.GetNPMInstance(id)
	if err != nil || existing == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "instance not found"})
		return
	}
	enabled := existing.Enabled
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	if err := app.database.UpdateNPMInstance(id, &db.NPMInstance{
		Name:     input.Name,
		URL:      input.URL,
		Username: input.Username,
		Password: input.Password,
		Enabled:  enabled,
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	app.npmRegistry.Invalidate(int(id))
	updated, _ := app.database.GetNPMInstance(id)
	actor := app.resolveAuditActor(c)
	name := input.Name
	if updated != nil && updated.Name != "" {
		name = updated.Name
	}
	app.recordAudit(c, auditParams{
		Action:     "npm_instance.update",
		EntityType: "npm_instance",
		EntityID:   auditEntityID(id),
		Summary:    fmt.Sprintf("%s updated NPM instance %q (#%d)", auditActorLabel(actor), name, id),
		Metadata:   map[string]any{"name": name, "url": input.URL, "username": input.Username, "enabled": enabled},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, toNPMInstanceJSON(updated))
}

func (app *App) DeleteNPMInstance(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	app.npmRegistry.Invalidate(int(id))
	if err := app.database.DeleteNPMInstance(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "npm_instance.delete",
		EntityType: "npm_instance",
		EntityID:   auditEntityID(id),
		Summary:    fmt.Sprintf("%s deleted NPM instance #%d", auditActorLabel(actor), id),
		Metadata:   map[string]any{"id": id},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}

func (app *App) TestNPMInstance(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	inst, err := app.database.GetNPMInstance(id)
	if err != nil || inst == nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "message": "instance not found"})
		return
	}
	client := npm.NewClient(inst.URL, inst.Username, inst.Password)
	proxies, err := client.GetProxyHosts(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "message": fmt.Sprintf("Connected, %d proxy hosts found", len(proxies))})
}

// --- Authelia instance handlers ---

type autheliaInstanceJSON struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	ConfigPath     string `json:"config_path"`
	DBPath         string `json:"db_path"`
	DefaultPolicy  string `json:"default_policy"`
	Overrides      string `json:"overrides"`
	AutoSync       bool   `json:"auto_sync"`
	Enabled        bool   `json:"enabled"`
	NPMInstanceIDs string `json:"npm_instance_ids"`
	CreatedAt      string `json:"created_at"`
}

func toAutheliaInstanceJSON(a *db.AutheliaInstance) autheliaInstanceJSON {
	return autheliaInstanceJSON{
		ID:             a.ID,
		Name:           a.Name,
		ConfigPath:     a.ConfigPath,
		DBPath:         a.DBPath,
		DefaultPolicy:  a.DefaultPolicy,
		Overrides:      a.Overrides,
		AutoSync:       a.AutoSync,
		Enabled:        a.Enabled,
		NPMInstanceIDs: a.NPMInstanceIDs,
		CreatedAt:      a.CreatedAt.Format(time.RFC3339),
	}
}

func (app *App) ListAutheliaInstances(c *gin.Context) {
	instances, err := app.database.GetAutheliaInstances()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	result := make([]autheliaInstanceJSON, 0, len(instances))
	for i := range instances {
		result = append(result, toAutheliaInstanceJSON(&instances[i]))
	}
	c.JSON(http.StatusOK, result)
}

func (app *App) CreateAutheliaInstance(c *gin.Context) {
	var input struct {
		Name           string `json:"name"`
		ConfigPath     string `json:"config_path"`
		DBPath         string `json:"db_path"`
		DefaultPolicy  string `json:"default_policy"`
		Overrides      string `json:"overrides"`
		AutoSync       bool   `json:"auto_sync"`
		Enabled        *bool  `json:"enabled"`
		NPMInstanceIDs string `json:"npm_instance_ids"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	if input.Name == "" || input.ConfigPath == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name and config_path are required"})
		return
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	if input.DefaultPolicy == "" {
		input.DefaultPolicy = "one_factor"
	}
	if input.Overrides == "" {
		input.Overrides = "{}"
	}
	if input.NPMInstanceIDs == "" {
		input.NPMInstanceIDs = "[]"
	}
	created, err := app.database.CreateAutheliaInstance(&db.AutheliaInstance{
		Name:           input.Name,
		ConfigPath:     input.ConfigPath,
		DBPath:         input.DBPath,
		DefaultPolicy:  input.DefaultPolicy,
		Overrides:      input.Overrides,
		AutoSync:       input.AutoSync,
		Enabled:        enabled,
		NPMInstanceIDs: input.NPMInstanceIDs,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "authelia_instance.create",
		EntityType: "authelia_instance",
		EntityID:   auditEntityID(created.ID),
		Summary:    fmt.Sprintf("%s created Authelia instance %q (#%d)", auditActorLabel(actor), created.Name, created.ID),
		Metadata:   map[string]any{"name": created.Name, "config_path": created.ConfigPath, "enabled": created.Enabled, "default_policy": created.DefaultPolicy, "auto_sync": created.AutoSync},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, toAutheliaInstanceJSON(created))
}

func (app *App) UpdateAutheliaInstance(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var input struct {
		Name           string `json:"name"`
		ConfigPath     string `json:"config_path"`
		DBPath         string `json:"db_path"`
		DefaultPolicy  string `json:"default_policy"`
		Overrides      string `json:"overrides"`
		AutoSync       *bool  `json:"auto_sync"`
		Enabled        *bool  `json:"enabled"`
		NPMInstanceIDs string `json:"npm_instance_ids"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	existing, err := app.database.GetAutheliaInstance(id)
	if err != nil || existing == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "instance not found"})
		return
	}
	// Preserve existing fields if not sent
	name := input.Name
	if name == "" {
		name = existing.Name
	}
	configPath := input.ConfigPath
	if configPath == "" {
		configPath = existing.ConfigPath
	}
	dbPath := input.DBPath
	if dbPath == "" {
		dbPath = existing.DBPath
	}
	defaultPolicy := input.DefaultPolicy
	if defaultPolicy == "" {
		defaultPolicy = existing.DefaultPolicy
	}
	overrides := input.Overrides
	if overrides == "" {
		overrides = existing.Overrides
	}
	npmInstanceIDs := input.NPMInstanceIDs
	if npmInstanceIDs == "" {
		npmInstanceIDs = existing.NPMInstanceIDs
	}
	autoSync := existing.AutoSync
	if input.AutoSync != nil {
		autoSync = *input.AutoSync
	}
	enabled := existing.Enabled
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	if err := app.database.UpdateAutheliaInstance(id, &db.AutheliaInstance{
		Name:           name,
		ConfigPath:     configPath,
		DBPath:         dbPath,
		DefaultPolicy:  defaultPolicy,
		Overrides:      overrides,
		AutoSync:       autoSync,
		Enabled:        enabled,
		NPMInstanceIDs: npmInstanceIDs,
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	updated, _ := app.database.GetAutheliaInstance(id)
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "authelia_instance.update",
		EntityType: "authelia_instance",
		EntityID:   auditEntityID(id),
		Summary:    fmt.Sprintf("%s updated Authelia instance %q (#%d)", auditActorLabel(actor), name, id),
		Metadata:   map[string]any{"name": name, "config_path": configPath, "enabled": enabled, "default_policy": defaultPolicy, "auto_sync": autoSync},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, toAutheliaInstanceJSON(updated))
}

func (app *App) DeleteAutheliaInstance(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if err := app.database.DeleteAutheliaInstance(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "authelia_instance.delete",
		EntityType: "authelia_instance",
		EntityID:   auditEntityID(id),
		Summary:    fmt.Sprintf("%s deleted Authelia instance #%d", auditActorLabel(actor), id),
		Metadata:   map[string]any{"id": id},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}

func (app *App) TestAutheliaInstance(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	inst, err := app.database.GetAutheliaInstance(id)
	if err != nil || inst == nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "message": "instance not found"})
		return
	}
	// Test config file readability
	if _, err := os.ReadFile(inst.ConfigPath); err != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": "config file not readable: " + err.Error()})
		return
	}
	// Test config file parse
	ac, err := authelia.ParseConfig(inst.ConfigPath)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "message": "config parse error: " + err.Error()})
		return
	}
	// Test DB path accessibility
	if inst.DBPath != "" {
		if _, err := os.Stat(inst.DBPath); err != nil {
			c.JSON(http.StatusOK, gin.H{"ok": false, "message": "db path not accessible: " + err.Error()})
			return
		}
	}
	domains := authelia.GetDomains(ac)
	c.JSON(http.StatusOK, gin.H{"ok": true, "message": fmt.Sprintf("Config readable, %d domains found", len(domains))})
}

func (app *App) Status(c *gin.Context) {
	if snap := app.getSnapshot(); snap != nil {
		c.JSON(http.StatusOK, app.statusPayload(snap))
		return
	}
	s := app.settings()
	readDeadline := getEnvDuration("UPSTREAM_READ_DEADLINE", 2*time.Second)
	ctx, cancel := context.WithTimeout(c.Request.Context(), readDeadline)
	defer cancel()

	// Docker health
	var dockerErr string
	services, err := synclib.LoadServices(s.ComposePath)
	dockerCount := 0
	if err == nil {
		dockerCount = len(services)
	} else {
		dockerErr = err.Error()
	}

	// Kuma instances (used for NPM status + kuma health + monitor count).
	instances := app.kumaSnapshot(ctx)
	npmClients, _ := app.npmRegistry.All()

	kumaInstances, _ := app.database.GetEnabledKumaInstances()
	npmInstances, _ := app.database.GetEnabledNPMInstances()

	// The four upstream-dependent sections below run concurrently. Each used
	// to run sequentially, so the response time was the SUM of every NPM and
	// Kuma instance round trip (up to 30s per unreachable instance); with
	// parallelism it is the MAX. The npm/kuma clients cache results for 15s,
	// so the burst of dashboard requests shares a single upstream fetch.
	var (
		wg             sync.WaitGroup
		mu             sync.Mutex
		npmCount       int
		npmErr         string
		kumaErr        string
		monitorCount   int
		npmHealthList  []gin.H
		kumaHealthList []gin.H
	)

	// NPM proxy hosts + Kuma "in kuma" status. Partial results are still
	// served when only some instances fail.
	wg.Add(1)
	go func() {
		defer wg.Done()
		npmProxies, npmFetchErr := synclib.GetNPMProxiesWithStatus(ctx, npmClients, instances)
		mu.Lock()
		npmCount = len(npmProxies)
		if npmFetchErr != nil {
			npmErr = npmFetchErr.Error()
		}
		mu.Unlock()
	}()

	// Kuma health — check each enabled instance. Health is ok only if ALL
	// enabled instances are reachable.
	wg.Add(1)
	go func() {
		defer wg.Done()
		byID := make(map[int]kuma.InstanceResult, len(instances))
		for _, res := range instances {
			byID[res.InstanceID] = res
		}
		list := make([]gin.H, 0, len(kumaInstances))
		errStr := ""
		for _, inst := range kumaInstances {
			instErr := ""
			if res, ok := byID[int(inst.ID)]; ok {
				if res.Err != nil {
					instErr = res.Err.Error()
				} else if res.Client == nil {
					instErr = "no API handle"
				}
			} else {
				instErr = "not connected"
			}
			list = append(list, gin.H{
				"id":         inst.ID,
				"name":       inst.Name,
				"ok":         instErr == "",
				"last_error": instErr,
			})
			if instErr != "" {
				if errStr == "" {
					errStr = instErr
				} else {
					errStr = inst.Name + ": " + instErr
				}
			}
		}
		if len(kumaInstances) == 0 {
			errStr = "no Kuma instances configured"
		}
		mu.Lock()
		kumaHealthList = list
		kumaErr = errStr
		mu.Unlock()
	}()

	// Live monitor total across all connected Kuma instances.
	wg.Add(1)
	go func() {
		defer wg.Done()
		total, _ := app.kumaMonitorCountWithContext(ctx, instances)
		mu.Lock()
		monitorCount = total
		mu.Unlock()
	}()

	// NPM per-instance health. Uses the registry's cached clients (JWT +
	// 15s result cache) instead of a fresh client per request.
	wg.Add(1)
	go func() {
		defer wg.Done()
		list := make([]gin.H, 0, len(npmInstances))
		for _, inst := range npmInstances {
			errMsg := ""
			cl, err := app.npmRegistry.Get(int(inst.ID))
			if err != nil {
				errMsg = err.Error()
			} else if _, err := cl.GetProxyHosts(ctx); err != nil {
				errMsg = err.Error()
			}
			list = append(list, gin.H{
				"id":         inst.ID,
				"name":       inst.Name,
				"ok":         errMsg == "",
				"last_error": errMsg,
			})
		}
		mu.Lock()
		npmHealthList = list
		mu.Unlock()
	}()

	wg.Wait()

	lastDocker, _ := app.database.GetLatestSyncRun("docker")
	lastNPM, _ := app.database.GetLatestSyncRun("npm")

	connectionHealth := gin.H{
		"docker": gin.H{
			"ok":         dockerErr == "",
			"last_error": dockerErr,
		},
		"npm": gin.H{
			"ok":         npmErr == "",
			"last_error": npmErr,
			"instances":  npmHealthList,
		},
		"kuma": gin.H{
			"ok":         kumaErr == "",
			"last_error": kumaErr,
			"instances":  kumaHealthList,
		},
	}

	openIncidents := 0
	if n, err := app.database.CountOpenIncidents(); err == nil {
		openIncidents = n
	}

	c.JSON(http.StatusOK, gin.H{
		"docker_count":      dockerCount,
		"npm_count":         npmCount,
		"npm_error":         npmErr,
		"kuma_error":        kumaErr,
		"docker_error":      dockerErr,
		"monitor_count":     monitorCount,
		"last_docker":       lastDocker,
		"last_npm":          lastNPM,
		"running":           app.running,
		"open_incidents":    openIncidents,
		"connection_health": connectionHealth,
	})
}

// TrmnlStats returns a flat, TRMNL-template-friendly stats payload for
// kumaMonitorCount returns the live monitor total (and how many are up)
// across all connected Kuma instances — matching what the Kuma tab shows.
// The local monitors table only holds monitors Synapse itself synced, so
// using it here would show 0 even when Kuma has dozens of monitors.
// When no instance can be reached it falls back to the sync table count
// so the dashboard never shows a bogus 0.
func (app *App) kumaMonitorCount(instances []kuma.InstanceResult) (total, up int) {
	return app.kumaMonitorCountWithContext(context.Background(), instances)
}

func (app *App) kumaMonitorCountWithContext(ctx context.Context, instances []kuma.InstanceResult) (total, up int) {
	live := false
	for _, res := range instances {
		if res.Err != nil || res.Client == nil {
			continue
		}
		monitors, err := res.Client.Monitors(ctx)
		if err != nil {
			continue
		}
		live = true
		total += len(monitors)
		for _, m := range monitors {
			if m.StatusKnown && m.Status == 1 {
				up++
			}
		}
	}
	if !live {
		if n, err := app.database.GetMonitorCount(); err == nil {
			total = n
			up = n // degrade: per-monitor status unknown, report all up
		}
	}
	return total, up
}

// e-ink wall displays. It reuses the Status computation path but flattens
// the response so Liquid templates can read IDX_0.<field> directly.
func (app *App) TrmnlStats(c *gin.Context) {
	s := app.settings()

	// Keep the wall-display endpoint responsive even when Docker, NPM or Kuma
	// upstreams are slow. Every live call below shares this short deadline and
	// the response degrades to partial counts on timeout.
	readDeadline := getEnvDuration("UPSTREAM_READ_DEADLINE", 2*time.Second)
	ctx, cancel := context.WithTimeout(c.Request.Context(), readDeadline)
	defer cancel()

	instances := app.kumaSnapshot(ctx)

	// Docker health
	var dockerErr string
	services, err := synclib.GetDockerServicesWithStatus(ctx, s.ComposePath, instances)
	dockerCount := 0
	if err == nil {
		dockerCount = len(services)
	} else {
		dockerErr = err.Error()
	}

	// NPM health
	npmClients, _ := app.npmRegistry.All()
	npmCount := 0
	npmErr := ""
	npmProxies, npmFetchErr := synclib.GetNPMProxiesWithStatus(ctx, npmClients, instances)
	// Partial results are still served when only some instances fail.
	npmCount = len(npmProxies)
	if npmFetchErr != nil {
		npmErr = npmFetchErr.Error()
	}

	// Kuma health — ok only if ALL enabled instances are reachable.
	kumaErr := ""
	byID := make(map[int]kuma.InstanceResult, len(instances))
	for _, res := range instances {
		byID[res.InstanceID] = res
	}
	kumaInstances, _ := app.database.GetEnabledKumaInstances()
	if len(kumaInstances) == 0 {
		kumaErr = "no Kuma instances configured"
	} else {
		for _, inst := range kumaInstances {
			res, ok := byID[int(inst.ID)]
			switch {
			case !ok:
				if kumaErr == "" {
					kumaErr = "not connected"
				}
			case res.Err != nil:
				if kumaErr == "" {
					kumaErr = res.Err.Error()
				} else {
					kumaErr = inst.Name + ": " + res.Err.Error()
				}
			}
		}
	}

	monitorCount, up := app.kumaMonitorCountWithContext(ctx, instances)

	lastDocker, _ := app.database.GetLatestSyncRun("docker")
	lastNPM, _ := app.database.GetLatestSyncRun("npm")

	// Up/down degrade gracefully to counts when detail stats are unavailable.
	down := monitorCount - up

	c.JSON(http.StatusOK, gin.H{
		"docker_count":  dockerCount,
		"npm_count":     npmCount,
		"monitor_count": monitorCount,
		"running":       app.running,
		"last_docker":   lastDocker,
		"last_npm":      lastNPM,
		"docker_ok":     dockerErr == "",
		"npm_ok":        npmErr == "",
		"kuma_ok":       kumaErr == "",
		"up":            up,
		"down":          down,
	})
}

func (app *App) Services(c *gin.Context) {
	if snap := app.getSnapshot(); snap != nil {
		setSnapshotHeaders(c, snap)
		if snap.Services == nil {
			c.JSON(http.StatusOK, []synclib.ServiceInfo{})
			return
		}
		c.JSON(http.StatusOK, snap.Services)
		return
	}
	s := app.settings()
	readDeadline := getEnvDuration("UPSTREAM_READ_DEADLINE", 2*time.Second)
	ctx, cancel := context.WithTimeout(c.Request.Context(), readDeadline)
	defer cancel()
	instances := app.kumaSnapshot(ctx)
	result, err := synclib.GetDockerServicesWithStatus(ctx, s.ComposePath, instances)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if result == nil {
		result = []synclib.ServiceInfo{}
	}
	app.enrichWithContainerState(ctx, result)
	c.JSON(http.StatusOK, result)
}

// enrichWithContainerState fills ContainerState/ContainerStatus on each
// ServiceInfo from the Docker Engine (matched by compose container name).
func (app *App) enrichWithContainerState(ctx context.Context, services []synclib.ServiceInfo) {
	if app.dockerClient == nil {
		return
	}
	containers, err := app.dockerClient.ListContainers(ctx)
	if err != nil {
		logging.LogWarn("app", "Docker container list failed during services enrichment",
			slog.String("error", err.Error()),
		)
		return
	}
	stateByContainer := make(map[string]docker.ContainerSummary, len(containers))
	for _, ct := range containers {
		name := ""
		if len(ct.Names) > 0 {
			name = strings.TrimPrefix(ct.Names[0], "/")
		}
		if name != "" {
			stateByContainer[name] = ct
		}
	}
	for i := range services {
		if ct, ok := stateByContainer[services[i].ContainerName]; ok {
			services[i].ContainerState = ct.State
			services[i].ContainerStatus = ct.Status
		}
	}
}

func (app *App) Proxies(c *gin.Context) {
	if snap := app.getSnapshot(); snap != nil {
		setSnapshotHeaders(c, snap)
		if snap.Proxies == nil {
			c.JSON(http.StatusOK, []synclib.ProxyInfo{})
			return
		}
		c.JSON(http.StatusOK, snap.Proxies)
		return
	}
	instances := app.kumaSnapshot(c.Request.Context())
	npmClients, _ := app.npmRegistry.All()
	readDeadline := getEnvDuration("UPSTREAM_READ_DEADLINE", 2*time.Second)
	ctx, cancel := context.WithTimeout(c.Request.Context(), readDeadline)
	defer cancel()
	result, err := synclib.GetNPMProxiesWithStatus(ctx, npmClients, instances)
	if err != nil && len(result) == 0 {
		// All instances failed — no partial results to serve.
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		// Partial failure: serve the results we have, log the aggregate error.
		logging.LogError("app", "Partial NPM proxy fetch failure",
			slog.String("error", err.Error()),
		)
	}
	if result == nil {
		result = []synclib.ProxyInfo{}
	}
	c.JSON(http.StatusOK, result)
}

type KumaMonitorSummary struct {
	ID              int               `json:"id"`
	Name            string            `json:"name"`
	Type            string            `json:"type"`
	URL             string            `json:"url,omitempty"`
	DockerContainer string            `json:"docker_container,omitempty"`
	Status          int               `json:"status,omitempty"`
	Uptime24h       float64           `json:"uptime_24h,omitempty"`
	Uptime7d        float64           `json:"uptime_7d,omitempty"`
	Uptime1y        float64           `json:"uptime_1y,omitempty"`
	AvgPing         float64           `json:"ping,omitempty"`
	LastMsg         string            `json:"last_msg,omitempty"`
	Interval        int               `json:"interval,omitempty"`
	RetryInterval   int               `json:"retry_interval,omitempty"`
	MaxRetries      int               `json:"maxretries,omitempty"`
	Active          bool              `json:"active"`
	Tags            []kuma.MonitorTag `json:"tags,omitempty"`
	InstanceID      int               `json:"instance_id"`
	InstanceName    string            `json:"instance_name"`
}

func (app *App) KumaMonitors(c *gin.Context) {
	// ?fresh=1 bypasses the dashboard snapshot and queries Kuma live. The link
	// editor uses it after creating a monitor so the new monitor is
	// immediately selectable rather than waiting for the next snapshot rebuild.
	if c.Query("fresh") != "1" {
		if snap := app.getSnapshot(); snap != nil {
			setSnapshotHeaders(c, snap)
			if snap.Monitors == nil {
				c.JSON(http.StatusOK, []KumaMonitorSummary{})
				return
			}
			c.JSON(http.StatusOK, snap.Monitors)
			return
		}
	}
	instances := app.kumaSnapshot(c.Request.Context())
	readDeadline := getEnvDuration("UPSTREAM_READ_DEADLINE", 2*time.Second)
	ctx, cancel := context.WithTimeout(c.Request.Context(), readDeadline)
	defer cancel()

	// Build instance name map from DB (lightweight — ent caches internally).
	instancesDB, _ := app.database.GetKumaInstances()
	nameMap := make(map[int]string)
	for _, inst := range instancesDB {
		nameMap[int(inst.ID)] = inst.Name
	}

	result := make([]KumaMonitorSummary, 0, len(instances)*10)
	for _, res := range instances {
		if res.Err != nil || res.Client == nil {
			logging.LogWarn("app", "Failed to fetch monitors from Kuma instance",
				slog.Int("instance_id", res.InstanceID),
				slog.Any("error", res.Err),
			)
			continue
		}
		monitors, err := res.Client.Monitors(ctx)
		if err != nil {
			logging.LogWarn("app", "Failed to fetch monitors from Kuma instance",
				slog.Int("instance_id", res.InstanceID),
				slog.String("error", err.Error()),
			)
			continue
		}
		instanceName, _ := nameMap[res.InstanceID]
		for _, m := range monitors {
			result = append(result, KumaMonitorSummary{
				ID:              m.ID,
				Name:            m.Name,
				Type:            m.Type,
				URL:             m.URL,
				DockerContainer: m.DockerContainer,
				Status:          m.Status,
				Uptime24h:       m.Uptime24h,
				Uptime7d:        m.Uptime7d,
				Uptime1y:        m.Uptime1y,
				AvgPing:         m.Ping,
				LastMsg:         m.LastMsg,
				Interval:        m.Interval,
				RetryInterval:   m.RetryInterval,
				MaxRetries:      m.MaxRetries,
				Active:          m.Active,
				Tags:            m.Tags,
				InstanceID:      res.InstanceID,
				InstanceName:    instanceName,
			})
		}
	}

	if result == nil {
		result = []KumaMonitorSummary{}
	}

	c.JSON(http.StatusOK, result)
}

func (app *App) KumaMonitorStats(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid monitor id"})
		return
	}
	instanceID, err := strconv.Atoi(c.Query("instance"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or missing instance query param"})
		return
	}

	client, err := app.kumaRegistry.Get(instanceID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("instance %d not found or unreachable", instanceID)})
		return
	}

	stats, err := kuma.GetMonitorStats(client, id)
	if err != nil {
		logging.LogWarn("app", "Socket.IO monitor stats failed",
			slog.Int("monitor_id", id),
			slog.Int("instance_id", instanceID),
			slog.String("error", err.Error()),
		)
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, stats)
}

func (app *App) PauseKumaMonitor(c *gin.Context) {
	kumaID, err := strconv.Atoi(c.Param("kumaId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid monitor id"})
		return
	}
	instanceID, err := strconv.Atoi(c.Query("instance"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or missing instance query param"})
		return
	}
	api, err := app.kumaAPIFor(c.Request.Context(), instanceID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("instance %d not found or unreachable", instanceID)})
		return
	}
	if err := api.PauseMonitor(c.Request.Context(), kumaID); err != nil {
		logging.LogWarn("app", "Pause monitor failed", slog.Int("monitor_id", kumaID), slog.Int("instance_id", instanceID), slog.String("error", err.Error()))
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	app.requestSnapshotRefresh()
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "monitor.pause",
		EntityType: "monitor",
		EntityID:   strconv.Itoa(kumaID),
		Summary:    fmt.Sprintf("%s paused monitor #%d on Kuma instance #%d", auditActorLabel(actor), kumaID, instanceID),
		Metadata:   map[string]any{"instance_id": instanceID, "monitor_id": kumaID},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (app *App) ResumeKumaMonitor(c *gin.Context) {
	kumaID, err := strconv.Atoi(c.Param("kumaId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid monitor id"})
		return
	}
	instanceID, err := strconv.Atoi(c.Query("instance"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or missing instance query param"})
		return
	}
	api, err := app.kumaAPIFor(c.Request.Context(), instanceID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("instance %d not found or unreachable", instanceID)})
		return
	}
	if err := api.ResumeMonitor(c.Request.Context(), kumaID); err != nil {
		logging.LogWarn("app", "Resume monitor failed", slog.Int("monitor_id", kumaID), slog.Int("instance_id", instanceID), slog.String("error", err.Error()))
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	app.requestSnapshotRefresh()
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "monitor.resume",
		EntityType: "monitor",
		EntityID:   strconv.Itoa(kumaID),
		Summary:    fmt.Sprintf("%s resumed monitor #%d on Kuma instance #%d", auditActorLabel(actor), kumaID, instanceID),
		Metadata:   map[string]any{"instance_id": instanceID, "monitor_id": kumaID},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (app *App) SetMonitorTags(c *gin.Context) {
	kumaID, err := strconv.Atoi(c.Param("kumaId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid monitor id"})
		return
	}
	instanceID, err := strconv.Atoi(c.Query("instance"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or missing instance query param"})
		return
	}
	// The legacy client remains the only path for tag-id commands; monitor
	// reads go through the registry's API seam below.
	client, err := app.kumaRegistry.Get(instanceID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("instance %d not found or unreachable", instanceID)})
		return
	}
	var rawBody json.RawMessage
	if err := c.ShouldBindJSON(&rawBody); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	desiredIDs := []int{}
	// Try wrapper object {tags: [...]}
	var wrapper struct {
		Tags json.RawMessage `json:"tags"`
	}
	if err := json.Unmarshal(rawBody, &wrapper); err == nil && len(wrapper.Tags) != 0 {
		rawBody = wrapper.Tags
	}
	// Try []int
	var asInts []int
	if err := json.Unmarshal(rawBody, &asInts); err == nil {
		desiredIDs = asInts
	} else {
		// Try []MonitorTag / []{id,name}
		var asTags []kuma.MonitorTag
		if err := json.Unmarshal(rawBody, &asTags); err == nil {
			for _, t := range asTags {
				if t.ID != 0 {
					desiredIDs = append(desiredIDs, t.ID)
				}
			}
		} else {
			// Try []string (names) — ignore, no ID mapping
			c.JSON(http.StatusBadRequest, gin.H{"error": "tags must be array of ids or tag objects with id"})
			return
		}
	}
	api, aerr := app.kumaAPIFor(c.Request.Context(), instanceID)
	if aerr != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": aerr.Error()})
		return
	}
	monitors, err := api.Monitors(c.Request.Context())
	if err != nil {
		logging.LogWarn("app", "Failed to fetch monitors for tag diff", slog.Int("instance_id", instanceID), slog.String("error", err.Error()))
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	var cur *kuma.KumaMonitor
	for i := range monitors {
		if monitors[i].ID == kumaID {
			cur = &monitors[i]
			break
		}
	}
	if cur == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("monitor %d not found", kumaID)})
		return
	}
	currentSet := make(map[int]bool)
	for _, t := range cur.Tags {
		currentSet[t.ID] = true
	}
	desiredSet := make(map[int]bool)
	for _, id := range desiredIDs {
		desiredSet[id] = true
	}
	var toAdd, toRemove []int
	for id := range desiredSet {
		if !currentSet[id] {
			toAdd = append(toAdd, id)
		}
	}
	for id := range currentSet {
		if !desiredSet[id] {
			toRemove = append(toRemove, id)
		}
	}
	type tagResult struct {
		Added   []int    `json:"added"`
		Removed []int    `json:"removed"`
		Errors  []string `json:"errors,omitempty"`
	}
	res := tagResult{Added: []int{}, Removed: []int{}}
	var errs []string
	for _, id := range toAdd {
		if err := client.AddMonitorTagViaSocketIO(kumaID, id); err != nil {
			msg := err.Error()
			errs = append(errs, fmt.Sprintf("add %d: %s", id, msg))
			logging.LogWarn("app", "Add monitor tag failed", slog.Int("monitor_id", kumaID), slog.Int("tag_id", id), slog.String("error", msg))
		} else {
			res.Added = append(res.Added, id)
		}
	}
	for _, id := range toRemove {
		if err := client.DeleteMonitorTagViaSocketIO(kumaID, id); err != nil {
			msg := err.Error()
			errs = append(errs, fmt.Sprintf("delete %d: %s", id, msg))
			logging.LogWarn("app", "Delete monitor tag failed", slog.Int("monitor_id", kumaID), slog.Int("tag_id", id), slog.String("error", msg))
		} else {
			res.Removed = append(res.Removed, id)
		}
	}
	res.Errors = errs
	app.requestSnapshotRefresh()
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "monitor.tags.set",
		EntityType: "monitor",
		EntityID:   strconv.Itoa(kumaID),
		Summary:    fmt.Sprintf("%s updated tags on monitor #%d (Kuma instance #%d): +%d/-%d", auditActorLabel(actor), kumaID, instanceID, len(res.Added), len(res.Removed)),
		Metadata:   map[string]any{"instance_id": instanceID, "monitor_id": kumaID, "tags": desiredIDs, "added": res.Added, "removed": res.Removed, "errors": len(errs)},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, res)
}

func (app *App) SyncHistory(c *gin.Context) {
	source := c.Query("source")
	runs, err := app.database.GetSyncRuns(100)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if runs == nil {
		runs = []db.SyncRun{}
	}

	if source != "" {
		filtered := []db.SyncRun{}
		for _, r := range runs {
			if r.Source == source {
				filtered = append(filtered, r)
			}
		}
		runs = filtered
	}

	c.JSON(http.StatusOK, runs)
}

// Reconcile runs the reconciliation engine over service links. With
// dry_run=true (the default, from settings) it reports intended changes
// without applying them.
func (app *App) Reconcile(c *gin.Context) {
	var input struct {
		DryRun  *bool  `json:"dry_run"`
		Service string `json:"service"`
	}
	if err := c.ShouldBindJSON(&input); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if !app.beginExclusiveRun(true) {
		app.recordAudit(c, auditParams{
			Action:     "reconcile.run",
			EntityType: "reconcile",
			Summary:    "Reconcile request rejected: a sync or reconcile is already running",
			Metadata:   map[string]any{"reason": "already_running"},
			Outcome:    "failure",
			HTTPStatus: http.StatusConflict,
		})
		c.JSON(http.StatusConflict, gin.H{"error": "sync or reconcile already running"})
		return
	}
	defer app.endExclusiveRun(true, false)

	s := app.settings()
	dryRun := s.ReconcileDryRunDefault
	if input.DryRun != nil {
		dryRun = *input.DryRun
	}

	ctx := context.WithoutCancel(c.Request.Context())
	npmClients, _ := app.npmRegistry.All()
	instances := app.kumaSnapshot(ctx)
	result := synclib.RunReconcile(ctx,
		s.ComposePath, npmClients, instances, app.database,
		synclib.ReconcileOptions{DryRun: dryRun, OnlyService: input.Service},
		nil,
	)

	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "reconcile.run",
		EntityType: "reconcile",
		EntityID:   input.Service,
		Summary:    fmt.Sprintf("%s ran reconcile (dry_run=%t, %d change(s))", auditActorLabel(actor), dryRun, len(result.Changes)),
		Metadata:   map[string]any{"dry_run": dryRun, "service": input.Service, "changes": len(result.Changes)},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, result)
}

// ReconcileRuns lists persisted reconcile runs (newest first).
func (app *App) ReconcileRuns(c *gin.Context) {
	runs, err := app.database.GetSyncRuns(100)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	filtered := []db.SyncRun{}
	for _, r := range runs {
		if r.Source == "reconcile" {
			filtered = append(filtered, r)
		}
	}
	c.JSON(http.StatusOK, filtered)
}

// DockerEvents lists persisted docker events with optional filters.
func (app *App) DockerEvents(c *gin.Context) {
	f := db.DockerEventFilter{
		EventType: c.Query("type"),
		Action:    c.Query("action"),
		Container: c.Query("container"),
	}
	if since := c.Query("since"); since != "" {
		t, err := time.Parse(time.RFC3339, since)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid since: expected RFC3339 timestamp"})
			return
		}
		f.Since = &t
	}
	if limit := c.Query("limit"); limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil || n < 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid limit"})
			return
		}
		if n > 500 {
			n = 500
		}
		f.Limit = n
	}
	events, err := app.database.ListDockerEvents(f)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if events == nil {
		events = []db.DockerEvent{}
	}
	c.JSON(http.StatusOK, events)
}

// FeedItem is a single entry in the unified events feed.
type FeedItem struct {
	Time   time.Time `json:"time"`
	Kind   string    `json:"kind"` // "docker" | "reconcile"
	Title  string    `json:"title"`
	Detail string    `json:"detail,omitempty"`
	Status string    `json:"status,omitempty"`
}

// EventsFeed returns a unified, time-descending feed of docker events and
// reconcile runs.
func (app *App) EventsFeed(c *gin.Context) {
	events, err := app.database.ListDockerEvents(db.DockerEventFilter{Limit: 50})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	runs, err := app.database.GetSyncRuns(50)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	items := make([]FeedItem, 0, len(events)+len(runs))
	for _, e := range events {
		title := e.Action
		if e.ActorName != "" {
			title = e.ActorName + " " + e.Action
		}
		detail := e.Image
		if e.Image == "" {
			detail = e.EventType
		}
		items = append(items, FeedItem{
			Time:   e.CreatedAt,
			Kind:   "docker",
			Title:  title,
			Detail: detail,
			Status: e.Status,
		})
	}
	for _, r := range runs {
		if r.Source != "reconcile" {
			continue
		}
		items = append(items, FeedItem{
			Time:   r.StartedAt,
			Kind:   "reconcile",
			Title:  "Reconcile " + r.Status,
			Detail: fmt.Sprintf("added %d, updated %d, skipped %d, failed %d", r.Added, r.Updated, r.Skipped, r.Failed),
			Status: r.Status,
		})
	}

	// Merge by time descending, capped at 100 entries.
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j].Time.After(items[j-1].Time); j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
	if len(items) > 100 {
		items = items[:100]
	}
	c.JSON(http.StatusOK, items)
}

func (app *App) DockerSync(c *gin.Context) {
	s := app.settings()
	// The sync outlives the HTTP request; keep its values (tracing, deadlines)
	// but do not cancel it when the client disconnects.
	ctx := context.WithoutCancel(c.Request.Context())

	if !app.beginExclusiveRun(false) {
		app.recordAudit(c, auditParams{
			Action:     "sync.docker.start",
			EntityType: "sync",
			EntityID:   "docker",
			Summary:    "Docker sync request rejected: another sync is already running",
			Metadata:   map[string]any{"source": "docker", "reason": "already_running"},
			Outcome:    "failure",
			HTTPStatus: http.StatusConflict,
		})
		c.JSON(http.StatusConflict, gin.H{"error": "sync already running"})
		return
	}

	go func() {
		defer app.endExclusiveRun(false, true)

		instances := app.kumaSnapshot(ctx)
		run := synclib.RunDockerSync(ctx, s.ComposePath, instances, app.database, func(p synclib.Progress) {
			app.mu.Lock()
			for _, ch := range app.progressChans {
				select {
				case ch <- p:
				default:
				}
			}
			app.mu.Unlock()
			if isTerminalSyncStatus(p.Status) {
				app.requestSnapshotRefresh()
			}
		})
		app.notifySyncOutcome(ctx, run)
	}()

	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "sync.docker.start",
		EntityType: "sync",
		EntityID:   "docker",
		Summary:    fmt.Sprintf("%s started Docker Compose sync", auditActorLabel(actor)),
		Metadata:   map[string]any{"source": "docker"},
		Outcome:    "success",
		HTTPStatus: http.StatusAccepted,
	})
	c.JSON(http.StatusAccepted, gin.H{"status": "started", "source": "docker"})
}

func (app *App) NPMSync(c *gin.Context) {
	ctx := context.WithoutCancel(c.Request.Context())

	if !app.beginExclusiveRun(false) {
		app.recordAudit(c, auditParams{
			Action:     "sync.npm.start",
			EntityType: "sync",
			EntityID:   "npm",
			Summary:    "NPM sync request rejected: another sync is already running",
			Metadata:   map[string]any{"source": "npm", "reason": "already_running"},
			Outcome:    "failure",
			HTTPStatus: http.StatusConflict,
		})
		c.JSON(http.StatusConflict, gin.H{"error": "sync already running"})
		return
	}

	go func() {
		defer app.endExclusiveRun(false, true)

		instances := app.kumaSnapshot(ctx)
		npmClients, _ := app.npmRegistry.All()
		run := synclib.RunNPMSync(ctx, npmClients, instances, app.database, func(p synclib.Progress) {
			app.mu.Lock()
			for _, ch := range app.progressChans {
				select {
				case ch <- p:
				default:
				}
			}
			app.mu.Unlock()
			if isTerminalSyncStatus(p.Status) {
				app.requestSnapshotRefresh()
			}
		})
		app.notifySyncOutcome(ctx, run)
	}()

	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "sync.npm.start",
		EntityType: "sync",
		EntityID:   "npm",
		Summary:    fmt.Sprintf("%s started NPM sync", auditActorLabel(actor)),
		Metadata:   map[string]any{"source": "npm"},
		Outcome:    "success",
		HTTPStatus: http.StatusAccepted,
	})
	c.JSON(http.StatusAccepted, gin.H{"status": "started", "source": "npm"})
}

// isTerminalSyncStatus reports whether a progress status ends a run, so the
// dashboard snapshot is refreshed even for a failed run.
func isTerminalSyncStatus(status string) bool {
	switch status {
	case "completed", "completed_with_errors", "failed":
		return true
	default:
		return false
	}
}

// startSyncScheduler runs periodic docker and NPM syncs on a configurable interval.
// It is intended to run as a background goroutine and respects context cancellation.
func (app *App) startSyncScheduler(ctx context.Context, intervalMinutes int) {
	logging.LogInfo("app", "Sync scheduler started",
		slog.Int("interval_minutes", intervalMinutes),
	)
	ticker := time.NewTicker(time.Duration(intervalMinutes) * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logging.LogInfo("app", "Sync scheduler stopped")
			return
		case <-ticker.C:
			logging.LogDebug("app", "Scheduler tick",
				slog.Int("interval_minutes", intervalMinutes),
			)
			app.runScheduledSync(ctx)
		}
	}
}

// runScheduledSync executes both docker and NPM syncs sequentially under the
// shared sync/reconcile lane.
func (app *App) runScheduledSync(ctx context.Context) {
	if !app.beginExclusiveRun(false) {
		logging.LogDebug("app", "Scheduled sync skipped — already running")
		return
	}
	defer app.endExclusiveRun(false, false)

	s := app.settings()
	instances := app.kumaSnapshot(ctx)
	logging.LogInfo("app", "Starting scheduled Docker sync",
		slog.String("compose_path", s.ComposePath),
		slog.Int("kuma_instances", len(instances)),
	)

	run := synclib.RunDockerSync(ctx, s.ComposePath, instances, app.database, func(p synclib.Progress) {
		logging.LogDebug("app", "Docker sync progress",
			slog.Int("current", p.Current),
			slog.Int("total", p.Total),
			slog.String("status", p.Status),
			slog.String("message", p.Message),
		)
		if isTerminalSyncStatus(p.Status) {
			app.requestSnapshotRefresh()
		}
	})
	app.notifySyncOutcome(ctx, run)

	log.Println("scheduler: starting periodic npm sync")

	npmClients, _ := app.npmRegistry.All()
	run = synclib.RunNPMSync(ctx, npmClients, instances, app.database, func(p synclib.Progress) {
		log.Printf("[scheduler] npm sync: [%d/%d] %s - %s", p.Current, p.Total, p.Status, p.Message)
		if isTerminalSyncStatus(p.Status) {
			app.requestSnapshotRefresh()
		}
	})
	app.notifySyncOutcome(ctx, run)

	log.Println("scheduler: periodic sync complete")
}

// startNotifyScheduler runs a recurrent checker that reports items missing
// from Uptime Kuma via Gotify. Settings are re-read on every tick so changes
// apply without a restart; when notifications are disabled or unconfigured the
// goroutine idles (re-checking next tick) instead of exiting, so re-enabling
// needs no restart.
func (app *App) startNotifyScheduler(ctx context.Context) {
	logging.LogInfo("app", "Notify scheduler started")
	defer logging.LogInfo("app", "Notify scheduler stopped")

	for {
		s := app.settings()
		interval := s.NotifyIntervalMinutes
		if interval < 1 {
			interval = 1
		}

		timer := time.NewTimer(time.Duration(interval) * time.Minute)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			if !s.NotifyEnabled || s.GotifyURL == "" || s.GotifyToken == "" {
				continue // idle — re-check settings next tick
			}
			app.runNotifyCheck(ctx)
		}
	}
}

// runNotifyCheck computes items missing from Uptime Kuma and sends a Gotify
// notification. Degraded runs (no Kuma monitors enumerated, compose load
// failure, no reachable NPM clients while instances are configured) skip the
// notification to avoid false "everything is missing" alarms.
func (app *App) runNotifyCheck(ctx context.Context) {
	s := app.settings()
	start := time.Now()

	instances := app.kumaSnapshot(ctx)
	npmClients, _ := app.npmRegistry.All()

	degraded := false
	var reasons []string

	// If instances are configured but none produced a usable handle, the Kuma
	// picture is untrustworthy — do not report "everything missing".
	kumaReady := false
	for _, res := range instances {
		if res.Err == nil && res.Client != nil {
			kumaReady = true
		}
	}
	enabledKuma, _ := app.database.GetEnabledKumaInstances()
	if len(enabledKuma) > 0 && !kumaReady {
		degraded = true
		reasons = append(reasons, "no Kuma instances reachable")
	}
	enabledNPM, _ := app.database.GetEnabledNPMInstances()
	if len(enabledNPM) > 0 && len(npmClients) == 0 {
		degraded = true
		reasons = append(reasons, "no NPM instances reachable")
	}

	// Build instance name maps for NPM proxy labels.
	npmNameMap := make(map[int]string)
	for _, inst := range enabledNPM {
		npmNameMap[int(inst.ID)] = inst.Name
	}

	var dockerItems, npmItems []notify.Item
	if !degraded {
		services, sErr := synclib.GetDockerServicesWithStatus(ctx, s.ComposePath, instances)
		if sErr != nil {
			degraded = true
			reasons = append(reasons, fmt.Sprintf("compose load failed: %v", sErr))
		}
		proxies, pErr := synclib.GetNPMProxiesWithStatus(ctx, npmClients, instances)
		if pErr != nil {
			degraded = true
			reasons = append(reasons, fmt.Sprintf("NPM proxy fetch failed: %v", pErr))
		}
		if sErr == nil && pErr == nil {
			links, lerr := app.database.GetServiceLinks()
			if lerr != nil {
				logging.LogWarn("notify", "Failed to load service links for coverage",
					slog.String("error", lerr.Error()))
			}
			dockerItems, npmItems = buildMissingItems(services, proxies, links, npmNameMap)
		} else if sErr == nil {
			// Services loaded but proxies failed: report docker items without link coverage.
			for _, svc := range services {
				dockerItems = append(dockerItems, notify.Item{Name: svc.ContainerName, InKuma: svc.InKuma})
			}
		}
	}

	report := notify.ComputeMissing(dockerItems, npmItems, degraded, reasons)
	if report.Degraded {
		logging.LogWarn("notify", "Skipping missing-items notification — degraded check",
			slog.Any("reasons", report.Reasons),
			slog.Duration("duration", time.Since(start)),
		)
		return
	}
	if report.Total() == 0 {
		logging.LogInfo("notify", "No items missing from Uptime Kuma",
			slog.Duration("duration", time.Since(start)),
		)
		return
	}

	title, body := notify.FormatMessage(report)
	client := notify.NewClient(s.GotifyURL, s.GotifyToken, s.GotifyPriority)
	if err := client.SendMessage(ctx, title, body); err != nil {
		logging.LogError("notify", "Failed to send missing-items notification",
			slog.String("error", err.Error()),
		)
		return
	}
	logging.LogInfo("notify", "Sent missing-items notification",
		slog.Int("missing_count", report.Total()),
		slog.Duration("duration", time.Since(start)),
	)
}

// buildMissingItems converts docker services and NPM proxies into notify.Items
// for the missing-from-Kuma report. An item is marked covered (InKuma=true) when
// it has a service link pointing at a Uptime Kuma monitor, so the report does not
// nag about intentionally-linked items whose Kuma monitor name differs from the
// compose container name (a common case with compose project prefixes, e.g.
// container "myproject-web-1" vs monitor "web"). Only Kuma-linked items count;
// linking to NPM alone is not Kuma coverage.
func buildMissingItems(services []synclib.ServiceInfo, proxies []synclib.ProxyInfo, links []db.ServiceLink, npmNameMap map[int]string) (docker, npm []notify.Item) {
	svcCovered := make(map[string]bool, len(links))
	npmCovered := make(map[string]bool, len(links))
	for _, l := range links {
		if l.KumaMonitorID <= 0 {
			continue
		}
		svcCovered[l.ServiceName] = true
		if l.NPMHostName != "" {
			npmCovered[l.NPMHostName] = true
		}
	}

	docker = make([]notify.Item, 0, len(services))
	for _, svc := range services {
		docker = append(docker, notify.Item{
			Name:   svc.ContainerName,
			InKuma: svc.InKuma || svcCovered[svc.Name],
		})
	}

	npm = make([]notify.Item, 0, len(proxies))
	for _, p := range proxies {
		npm = append(npm, notify.Item{
			Name:     p.CNAME,
			InKuma:   p.InKuma || npmCovered[p.CNAME],
			Instance: npmNameMap[p.SourceInstanceID],
		})
	}
	return docker, npm
}

// channelsFor builds the enabled notification channels from settings. When
// the notify_channels document is set it is the single source of truth;
// otherwise a virtual Gotify channel is derived from the legacy gotify_*
// keys so pre-multi-channel configurations keep working unchanged.
func (app *App) channelsFor(s db.Settings) []notify.Notifier {
	if strings.TrimSpace(s.NotifyChannels) != "" {
		cfgs, err := channels.ParseChannels(s.NotifyChannels)
		if err != nil {
			logging.LogError("notify", "Ignoring invalid notify_channels document",
				slog.String("error", err.Error()),
			)
		} else {
			// Global persistent toggle overlays per-channel setting so the
			// setting stays optional and single-checkbox in the UI.
			if s.NotifyPersistent {
				for i := range cfgs {
					cfgs[i].Persistent = true
				}
			}
			built, buildErrs := channels.BuildAll(cfgs)
			for _, berr := range buildErrs {
				logging.LogError("notify", "Skipping invalid notification channel",
					slog.String("error", berr.Error()),
				)
			}
			return built
		}
	}
	// Legacy fallback: single Gotify channel from flat keys.
	if s.GotifyURL == "" || s.GotifyToken == "" {
		return nil
	}
	return []notify.Notifier{notify.NewClientWithPersistent(s.GotifyURL, s.GotifyToken, s.GotifyPriority, s.NotifyPersistent)}
}

// eventNotifierFor builds an EventNotifier from the current settings. A nil or
// disabled notifier is returned when no channel is configured so callers can
// call Notify unconditionally (it no-ops).
func (app *App) eventNotifierFor(s db.Settings) *notify.EventNotifier {
	chs := app.channelsFor(s)
	if len(chs) == 0 {
		return notify.NewEventNotifier(nil, notify.EventNotifierOptions{Enabled: false})
	}
	return notify.NewEventNotifier(
		chs,
		notify.EventNotifierOptions{
			Enabled:  s.NotifyEnabled,
			Cooldown: time.Duration(s.NotifyCooldownMinutes) * time.Minute,
			Toggles: map[notify.Category]bool{
				notify.CatDockerDie:    s.NotifyDockerDie,
				notify.CatDockerHealth: s.NotifyDockerHealth,
				notify.CatDockerImage:  s.NotifyDockerImage,
				notify.CatReconcile:    s.NotifyReconcile,
				notify.CatAlerts:       s.NotifyAlerts,
				notify.CatSync:         s.NotifySync,
			},
		},
	)
}

// beginExclusiveRun reserves the single sync/reconcile lane. Syncs and
// reconciles write the same monitors, so they must never overlap: a reconcile
// during a sync (or two reconciles) would race on create/update decisions.
func (app *App) beginExclusiveRun(reconcile bool) bool {
	app.mu.Lock()
	defer app.mu.Unlock()
	if app.running || app.reconciling {
		return false
	}
	if reconcile {
		app.reconciling = true
	} else {
		app.running = true
	}
	return true
}

// endExclusiveRun releases the lane. clearProgress is set by the HTTP sync
// handlers, whose progress fan-out ends with the run.
func (app *App) endExclusiveRun(reconcile, clearProgress bool) {
	app.mu.Lock()
	defer app.mu.Unlock()
	if reconcile {
		app.reconciling = false
		return
	}
	app.running = false
	if clearProgress {
		app.progressChans = nil
	}
}

// kumaSnapshotTestHook overrides kumaSnapshot in tests. Nil in production.
var kumaSnapshotTestHook func(ctx context.Context) []kuma.InstanceResult

// kumaSnapshot returns the per-instance API snapshot used by every read path.
func (app *App) kumaSnapshot(ctx context.Context) []kuma.InstanceResult {
	if kumaSnapshotTestHook != nil {
		return kumaSnapshotTestHook(ctx)
	}
	return app.kumaRegistry.Snapshot(ctx)
}

// kumaAPIForTestHook overrides kumaAPIFor in tests. Nil in production.
var kumaAPIForTestHook func(ctx context.Context, instanceID int) (kuma.API, error)

// kumaAPIFor returns the registry's shared API handle for one instance. When
// the instance is not in the enabled snapshot (e.g. the legacy "test" handler
// probing a disabled instance), a non-cached client is built from the stored
// credentials; it persists a minted token exactly like the registry does.
func (app *App) kumaAPIFor(ctx context.Context, instanceID int) (kuma.API, error) {
	if kumaAPIForTestHook != nil {
		return kumaAPIForTestHook(ctx, instanceID)
	}
	for _, res := range app.kumaSnapshot(ctx) {
		if res.InstanceID != instanceID {
			continue
		}
		if res.Err != nil {
			return nil, res.Err
		}
		if res.Client == nil {
			return nil, fmt.Errorf("kuma instance %d: no API handle", instanceID)
		}
		return res.Client, nil
	}
	inst, err := app.database.GetKumaInstance(int64(instanceID))
	if err != nil {
		return nil, err
	}
	if inst == nil {
		return nil, fmt.Errorf("kuma instance %d not found", instanceID)
	}
	return kuma.NewAPIClient(kuma.APIConfig{
		URL:      inst.URL,
		Username: inst.Username,
		Password: inst.Password,
		Token:    inst.SessionToken,
		PersistToken: func(token string) error {
			return app.database.UpdateKumaInstanceToken(inst.ID, token)
		},
	}), nil
}

// notifySyncOutcome fires the sync-failure notification for any run that did
// not finish completely cleanly. The per-instance detail is what makes a
// partial failure actionable instead of a silent "completed".
func (app *App) notifySyncOutcome(ctx context.Context, run db.SyncRun) {
	if run.Status == "completed" || run.Status == "running" {
		return
	}
	msg := fmt.Sprintf("%s sync finished with status %q", run.Source, run.Status)
	if run.ErrorMessage != "" {
		msg += ": " + run.ErrorMessage
	}
	for _, ie := range run.InstanceErrors {
		msg += fmt.Sprintf("\n- %s (instance %d): %s", ie.Name, ie.InstanceID, ie.Error)
	}
	app.eventNotifierFor(app.settings()).Notify(ctx, notify.CatSync,
		fmt.Sprintf("Sync %s: %s", run.Source, run.Status), msg)
}

// startDockerWatcher streams docker events while DockerEventsEnabled is set.
// Settings are re-read on every cycle so enabling event tracking mid-run picks
// it up without a restart. The stop tracker distinguishes graceful stops from
// unexpected container deaths.
func (app *App) startDockerWatcher(ctx context.Context) {
	logging.LogInfo("app", "Docker event watcher started")
	defer logging.LogInfo("app", "Docker event watcher stopped")

	tracker := notify.NewContainerStopTracker(60 * time.Second)

	for {
		s := app.settings()
		if !s.DockerEventsEnabled {
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
				continue
			}
		}

		notifier := app.eventNotifierFor(s)
		w := docker.NewWatcher(app.dockerClient, docker.WatcherOptions{
			ReconnectBase: 1 * time.Second,
			ReconnectMax:  30 * time.Second,
			OnEvent: func(ev docker.Event) {
				app.handleDockerEvent(ctx, ev, tracker, notifier)
			},
			OnImageUpdate: func(up docker.ImageUpdate) {
				app.handleImageUpdate(ctx, up, notifier)
			},
		})
		w.Run(ctx) // blocks until the context is cancelled
		return
	}
}

// handleDockerEvent persists a docker event and raises notifications for
// unexpected container deaths and unhealthy health checks.
func (app *App) handleDockerEvent(ctx context.Context, ev docker.Event, tracker *notify.ContainerStopTracker, notifier *notify.EventNotifier) {
	de := &db.DockerEvent{
		EventType: ev.Type,
		Action:    ev.Action,
		ActorID:   ev.Actor.ID,
		ActorName: ev.ContainerName(),
		Image:     ev.ImageName(),
		Status:    ev.Status,
		CreatedAt: time.Now(),
	}
	if err := app.database.CreateDockerEvent(de); err != nil {
		logging.LogWarn("app", "Failed to persist docker event",
			slog.String("action", ev.Action),
			slog.String("error", err.Error()),
		)
	}

	name := ev.ContainerName()
	switch ev.Action {
	case "stop":
		tracker.MarkStop(name, time.Now())
	case "die":
		graceful := tracker.WasGraceful(name, time.Now())
		if graceful {
			return // expected stop/restart — no alarm
		}
		notifier.Notify(ctx, notify.CatDockerDie,
			"Container died unexpectedly",
			fmt.Sprintf("%s (%s)", name, ev.ImageName()),
		)
	case "health_status":
		if ev.Actor.Attributes["status"] == "unhealthy" {
			notifier.Notify(ctx, notify.CatDockerHealth,
				"Container health check failing",
				name,
			)
		}
	}
}

// handleImageUpdate persists an image-change event and raises a notification.
func (app *App) handleImageUpdate(ctx context.Context, up docker.ImageUpdate, notifier *notify.EventNotifier) {
	de := &db.DockerEvent{
		EventType: "image",
		Action:    "update",
		ActorID:   up.ContainerID,
		ActorName: up.ContainerName,
		ImageOld:  up.ImageOld,
		ImageNew:  up.ImageNew,
		CreatedAt: time.Now(),
	}
	if err := app.database.CreateDockerEvent(de); err != nil {
		logging.LogWarn("app", "Failed to persist image update event",
			slog.String("container", up.ContainerName),
			slog.String("error", err.Error()),
		)
	}
	notifier.Notify(ctx, notify.CatDockerImage,
		"Container image updated",
		fmt.Sprintf("%s: %s → %s", up.ContainerName, up.ImageOld, up.ImageNew),
	)
}

// runDockerEventPurge removes docker events older than the retention window
// once a day (and once at startup).
func (app *App) runDockerEventPurge(ctx context.Context) {
	purge := func() {
		s := app.settings()
		days := s.DockerEventsRetentionDays
		if days < 1 {
			days = 30
		}
		before := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
		n, err := app.database.PurgeDockerEvents(before)
		if err != nil {
			logging.LogWarn("app", "Docker event purge failed",
				slog.String("error", err.Error()),
			)
			return
		}
		if n > 0 {
			logging.LogInfo("app", "Purged old docker events",
				slog.Int("purged", n),
				slog.Int("retention_days", days),
			)
		}
	}

	purge()
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			purge()
		}
	}
}

// appAlertState adapts App's integrations to the alerts.StateSource interface.
type appAlertState struct {
	app *App
}

// Snapshot gathers one evaluation tick's view of live state: Kuma monitor
// status across all enabled instances, Docker container states, last completed
// sync runs, and the most recent reconcile outcome.
//
// A monitor whose status is unknown (no heartbeat in the collection window)
// contributes nothing, and an unreachable instance contributes nothing: the
// old "skip and treat as up" path could both hide an outage and silently
// auto-resolve an incident.
func (a appAlertState) Snapshot() (*alerts.Snapshot, error) {
	ctx := context.Background()
	snap := &alerts.Snapshot{
		MonitorDown:      map[string]bool{},
		ContainerRunning: map[string]bool{},
		LastSyncSuccess:  map[string]time.Time{},
	}

	for _, res := range a.app.kumaSnapshot(ctx) {
		if res.Err != nil || res.Client == nil {
			logging.LogWarn("alerts", "Skipping unreachable Kuma instance",
				slog.String("instance", res.Name),
				slog.Any("error", res.Err),
			)
			continue
		}
		monitors, qerr := res.Client.Monitors(ctx)
		if qerr != nil {
			logging.LogWarn("alerts", "Skipping unreachable Kuma instance",
				slog.String("instance", res.Name),
				slog.String("error", qerr.Error()),
			)
			continue
		}
		for _, m := range monitors {
			if !m.StatusKnown {
				continue
			}
			snap.MonitorDown[m.Name] = m.Status == 0 // 0 = down in Kuma
		}
	}

	if a.app.dockerClient != nil {
		containers, err := a.app.dockerClient.ListContainers(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range containers {
			name := strings.TrimPrefix(c.Names[0], "/")
			snap.ContainerRunning[name] = c.State == "running"
		}
	}

	for _, source := range []string{"docker", "npm"} {
		run, err := a.app.database.GetLastCompletedSyncRun(source)
		if err != nil || run == nil || run.FinishedAt == nil {
			continue
		}
		snap.LastSyncSuccess[source] = *run.FinishedAt
	}

	// ReconcileDrift reports whether the most recent reconcile run reported
	// drift or errors (status error/completed_with_errors, applied changes,
	// or failures); nil = no reconcile run yet.
	if run, err := a.app.database.GetLatestSyncRun("reconcile"); err == nil && run != nil {
		drifted := run.Status == "error" || run.Status == "completed_with_errors" || run.Updated > 0 || run.Failed > 0
		snap.ReconcileDrift = &drifted
	}

	return snap, nil
}

// appAlertNotifier adapts App's EventNotifier to the alerts.Notifier interface
// so cooldowns/toggles/fan-out apply unchanged.
type appAlertNotifier struct {
	app *App
	ctx context.Context
}

// NotifyAlert forwards incident transition messages (event is one of
// "opened", "reminder", "resolved") to the configured notification channels.
func (n appAlertNotifier) NotifyAlert(event, ruleName, subject, message string) {
	title := fmt.Sprintf("Alert %s: %s", event, ruleName)
	if subject != "" {
		message = fmt.Sprintf("%s (%s)", message, subject)
	}
	n.app.eventNotifierFor(n.app.settings()).Notify(n.ctx, notify.CatAlerts, title, message)
}

// startAlertScheduler evaluates alert rules on an interval. Settings are
// re-read every tick so interval/enable changes apply without a restart; when
// alerts are disabled the goroutine idles instead of exiting.
func (app *App) startAlertScheduler(ctx context.Context) {
	logging.LogInfo("alerts", "Alert scheduler started")
	defer logging.LogInfo("alerts", "Alert scheduler stopped")

	for {
		s := app.settings()
		interval := s.AlertEvalIntervalSeconds
		if interval < 10 {
			interval = 10
		}

		timer := time.NewTimer(time.Duration(interval) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			if !s.AlertsEnabled {
				continue // idle — re-check settings next tick
			}
			engine := alerts.NewEngine(app.database, appAlertState{app: app}, appAlertNotifier{app: app, ctx: ctx})
			engine.ReminderInterval = time.Duration(s.AlertReminderMinutes) * time.Minute
			if err := engine.Evaluate(); err != nil {
				logging.LogError("alerts", "Alert evaluation failed",
					slog.String("error", err.Error()),
				)
			}
		}
	}
}

// startReconcileScheduler runs the reconcile engine on an interval. Settings
// are re-read every tick; when reconcile is disabled the goroutine idles.
func (app *App) startReconcileScheduler(ctx context.Context) {
	logging.LogInfo("app", "Reconcile scheduler started")
	defer logging.LogInfo("app", "Reconcile scheduler stopped")

	for {
		s := app.settings()
		if !s.ReconcileEnabled {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Minute):
				continue
			}
		}
		interval := s.ReconcileIntervalMinutes
		if interval < 1 {
			interval = 60
		}

		timer := time.NewTimer(time.Duration(interval) * time.Minute)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			app.runScheduledReconcile(ctx)
		}
	}
}

// runScheduledReconcile executes one reconcile pass and notifies when changes
// were found or the run hit errors.
func (app *App) runScheduledReconcile(ctx context.Context) {
	if !app.beginExclusiveRun(true) {
		logging.LogDebug("app", "Scheduled reconcile skipped — sync or reconcile already running")
		return
	}
	defer app.endExclusiveRun(true, false)

	s := app.settings()
	npmClients, _ := app.npmRegistry.All()
	instances := app.kumaSnapshot(ctx)
	result := synclib.RunReconcile(ctx,
		s.ComposePath, npmClients, instances, app.database,
		synclib.ReconcileOptions{DryRun: s.ReconcileDryRunDefault},
		nil,
	)

	if result.Run.Status != "completed_with_errors" && len(result.Changes) == 0 {
		return
	}

	var b strings.Builder
	for _, ch := range result.Changes {
		fmt.Fprintf(&b, "- %s/%s: %s\n", ch.Service, ch.Target, ch.Detail)
	}
	if b.Len() == 0 {
		b.WriteString("(no details)")
	}

	title := fmt.Sprintf("Reconcile finished: %d change(s), %d failed", len(result.Changes), result.Run.Failed)
	app.eventNotifierFor(s).Notify(ctx, notify.CatReconcile, title, strings.TrimSpace(b.String()))
}

// NotifyTest sends a fixed test message to verify notification channel
// configuration. An optional {channel: "<name>"} body targets one channel;
// without it every enabled channel is tested and reported individually.
func (app *App) NotifyTest(c *gin.Context) {
	s := app.settings()

	var body struct {
		Channel string `json:"channel"`
	}
	_ = c.ShouldBindJSON(&body) // empty/absent body = test all

	type result struct {
		Channel string `json:"channel"`
		OK      bool   `json:"ok"`
		Error   string `json:"error,omitempty"`
	}

	build := func() []notify.Notifier {
		if strings.TrimSpace(s.NotifyChannels) != "" {
			cfgs, err := channels.ParseChannels(s.NotifyChannels)
			if err == nil {
				built, _ := channels.BuildAll(cfgs)
				return built
			}
			logging.LogError("notify", "Invalid notify_channels document",
				slog.String("error", err.Error()),
			)
		}
		return app.channelsFor(s)
	}

	all := build()
	if len(all) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "No notification channels configured — add one in Settings"})
		return
	}

	results := make([]result, 0, len(all))
	tested := 0
	for _, ch := range all {
		if !ch.Enabled() {
			continue
		}
		if body.Channel != "" && ch.Name() != body.Channel {
			continue
		}
		tested++
		err := ch.Send(c.Request.Context(), notify.CatReconcile,
			"Synapse test notification", "Synapse test notification — your configuration is working")
		r := result{Channel: ch.Name(), OK: err == nil}
		if err != nil {
			r.Error = err.Error()
		}
		results = append(results, r)
	}

	if tested == 0 {
		msg := "No enabled notification channels matched"
		if body.Channel != "" {
			msg = fmt.Sprintf("Channel %q not found or disabled", body.Channel)
		}
		app.recordAudit(c, auditParams{
			Action:     "notify.test",
			EntityType: "notification",
			Summary:    "Notification test failed: no enabled notification channels matched",
			Metadata:   map[string]any{"channel": body.Channel, "tested": 0, "reason": "no_channels"},
			Outcome:    "failure",
			HTTPStatus: http.StatusBadRequest,
		})
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": msg})
		return
	}

	ok := true
	for _, r := range results {
		if !r.OK {
			ok = false
		}
	}
	status := http.StatusOK
	if !ok {
		status = http.StatusInternalServerError
	}
	actor := app.resolveAuditActor(c)
	channelNames := make([]string, 0, len(results))
	for _, r := range results {
		channelNames = append(channelNames, r.Channel)
	}
	outcome := "success"
	if !ok {
		outcome = "failure"
	}
	app.recordAudit(c, auditParams{
		Action:     "notify.test",
		EntityType: "notification",
		EntityID:   body.Channel,
		Summary:    fmt.Sprintf("%s sent a test notification to %d channel(s) (ok=%t)", auditActorLabel(actor), tested, ok),
		Metadata:   map[string]any{"channel": body.Channel, "channels": channelNames, "tested": tested, "ok": ok},
		Outcome:    outcome,
		HTTPStatus: status,
	})
	c.JSON(status, gin.H{"ok": ok, "results": results})
}

// NotifyMissing returns the current items missing from Uptime Kuma.
func (app *App) NotifyMissing(c *gin.Context) {
	s := app.settings()

	instances := app.kumaSnapshot(c.Request.Context())
	npmClients, _ := app.npmRegistry.All()

	degraded := false
	var reasons []string

	kumaReady := false
	for _, res := range instances {
		if res.Err == nil && res.Client != nil {
			kumaReady = true
		}
	}
	enabledKuma, _ := app.database.GetEnabledKumaInstances()
	if len(enabledKuma) > 0 && !kumaReady {
		degraded = true
		reasons = append(reasons, "no Kuma instances reachable")
	}
	enabledNPM, _ := app.database.GetEnabledNPMInstances()
	if len(enabledNPM) > 0 && len(npmClients) == 0 {
		degraded = true
		reasons = append(reasons, "no NPM instances reachable")
	}

	npmNameMap := make(map[int]string)
	for _, inst := range enabledNPM {
		npmNameMap[int(inst.ID)] = inst.Name
	}

	var dockerItems, npmItems []notify.Item
	if !degraded {
		services, sErr := synclib.GetDockerServicesWithStatus(c.Request.Context(), s.ComposePath, instances)
		if sErr != nil {
			degraded = true
			reasons = append(reasons, fmt.Sprintf("compose load failed: %v", sErr))
		}
		proxies, pErr := synclib.GetNPMProxiesWithStatus(c.Request.Context(), npmClients, instances)
		if pErr != nil {
			degraded = true
			reasons = append(reasons, fmt.Sprintf("NPM proxy fetch failed: %v", pErr))
		}
		if sErr == nil && pErr == nil {
			links, lerr := app.database.GetServiceLinks()
			if lerr != nil {
				logging.LogWarn("notify", "Failed to load service links for coverage",
					slog.String("error", lerr.Error()))
			}
			dockerItems, npmItems = buildMissingItems(services, proxies, links, npmNameMap)
		} else if sErr == nil {
			// Services loaded but proxies failed: report docker items without link coverage.
			for _, svc := range services {
				dockerItems = append(dockerItems, notify.Item{Name: svc.ContainerName, InKuma: svc.InKuma})
			}
		}
	}

	report := notify.ComputeMissing(dockerItems, npmItems, degraded, reasons)
	c.JSON(http.StatusOK, gin.H{
		"docker":     report.Docker,
		"npm":        report.NPM,
		"fetched_at": report.FetchedAt,
		"degraded":   report.Degraded,
		"reasons":    report.Reasons,
	})
}

func (app *App) ProgressSSE(c *gin.Context) {
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.String(http.StatusInternalServerError, "streaming unsupported")
		return
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	ch := make(chan synclib.Progress, 16)

	app.mu.Lock()
	app.progressChans = append(app.progressChans, ch)
	app.mu.Unlock()

	defer func() {
		app.mu.Lock()
		for i, c_ := range app.progressChans {
			if c_ == ch {
				app.progressChans = append(app.progressChans[:i], app.progressChans[i+1:]...)
				break
			}
		}
		app.mu.Unlock()
	}()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	ctx := c.Request.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fmt.Fprintf(c.Writer, ": keepalive\n\n")
			flusher.Flush()
		case p, ok := <-ch:
			if !ok {
				return
			}
			data, _ := json.Marshal(p)
			fmt.Fprintf(c.Writer, "data: %s\n\n", data)
			flusher.Flush()
			if strings.Contains(p.Status, "completed") || p.Status == "error" {
				ticker.Stop()
			}
		}
	}
}

// ─── Logs API ────────────────────────────────────────────────────────────────

// LogsHandler returns filtered log entries from the in-memory buffer.
// Supports query params: level, source, search, limit, offset.
func (app *App) LogsHandler(c *gin.Context) {
	level := c.Query("level")
	source := c.Query("source")
	search := c.Query("search")
	errorKind := c.Query("error_kind")
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "200"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))

	entries := logging.DefaultBuffer().Filter(logging.FilterParams{
		Level:     level,
		Source:    source,
		Search:    search,
		ErrorKind: errorKind,
		Limit:     limit,
		Offset:    offset,
	})

	if entries == nil {
		entries = []logging.Entry{}
	}

	c.JSON(http.StatusOK, entries)
}

// LogsStreamSSE streams new log entries in real-time via SSE.
func (app *App) LogsStreamSSE(c *gin.Context) {
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.String(http.StatusInternalServerError, "streaming unsupported")
		return
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	ch := logging.Subscribe()
	defer logging.Unsubscribe(ch)

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	ctx := c.Request.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fmt.Fprintf(c.Writer, ": keepalive\n\n")
			flusher.Flush()
		case entry, ok := <-ch:
			if !ok {
				return
			}
			data, _ := json.Marshal(entry)
			fmt.Fprintf(c.Writer, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// ─── Authelia Handlers ──────────────────────────────────────────────────────

// resolveNPMEntries fetches NPM proxy entries for the given npm_instance_ids JSON array.
// If the array is empty or "[]", it fetches from all NPM instances.
func (app *App) resolveNPMEntries(npmInstanceIDs string) []npm.ProxyEntry {
	var ids []int
	json.Unmarshal([]byte(npmInstanceIDs), &ids)

	var allEntries []npm.ProxyEntry
	if len(ids) == 0 {
		// Use all NPM instances
		clients, err := app.npmRegistry.All()
		if err != nil {
			return allEntries
		}
		for _, c := range clients {
			entries, err := c.Client.GetProxyHosts(context.Background())
			if err != nil {
				continue
			}
			allEntries = append(allEntries, entries...)
		}
		return allEntries
	}
	// Use specific NPM instances
	for _, id := range ids {
		client, err := app.npmRegistry.Get(id)
		if err != nil {
			continue
		}
		entries, err := client.GetProxyHosts(context.Background())
		if err != nil {
			continue
		}
		allEntries = append(allEntries, entries...)
	}
	return allEntries
}

// composeAutheliaEntries returns compose-derived Authelia entries for the
// configured compose path. On read failure it logs a warning and returns nil
// so sync degrades to NPM-only (spec: Compose path unreadable).
func (app *App) composeAutheliaEntries() []npm.ProxyEntry {
	s := app.settings()
	if s.ComposePath == "" {
		return nil
	}
	services, err := synclib.LoadServices(s.ComposePath)
	if err != nil {
		logging.LogWarn("app", "compose path unreadable, continuing with NPM entries only",
			slog.String("compose_path", s.ComposePath),
			slog.String("error", err.Error()),
		)
		return nil
	}
	return synclib.ComposeAutheliaEntries(services)
}

// AutheliaStatus returns the current state of Authelia integration.
// Accepts optional ?instance_id=:id to scope to a single instance.
func (app *App) AutheliaStatus(c *gin.Context) {
	instanceID, _ := strconv.ParseInt(c.Query("instance_id"), 10, 64)

	if instanceID > 0 {
		// Scoped status for a specific instance
		inst, err := app.database.GetAutheliaInstance(instanceID)
		if err != nil || inst == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "authelia instance not found"})
			return
		}
		app.buildAutheliaInstanceStatus(c, inst)
		return
	}

	// Aggregate status across all enabled instances
	s := app.settings()
	if s.AutheliaConfigPath == "" {
		// Check if there are any authelia instances configured
		instances, err := app.database.GetEnabledAutheliaInstances()
		if err != nil || len(instances) == 0 {
			c.JSON(http.StatusOK, gin.H{
				"configured": false,
				"message":    "No Authelia instances configured",
			})
			return
		}
		// Return aggregate: domains across all instances
		var allDomains []string
		var allNPMLists []string
		for _, inst := range instances {
			ac, err := authelia.ParseConfig(inst.ConfigPath)
			if err != nil {
				continue
			}
			allDomains = append(allDomains, authelia.GetDomains(ac)...)
			npmEntries := app.resolveNPMEntries(inst.NPMInstanceIDs)
			for _, e := range npmEntries {
				allNPMLists = append(allNPMLists, e.CNAME)
			}
		}
		for _, e := range app.composeAutheliaEntries() {
			allNPMLists = append(allNPMLists, e.CNAME)
		}
		matched, missing := authelia.CompareCNAMEs(allNPMLists, allDomains)
		c.JSON(http.StatusOK, gin.H{
			"configured":     true,
			"domains":        allDomains,
			"npm_cnames":     allNPMLists,
			"matched":        matched,
			"missing":        missing,
			"instance_count": len(instances),
		})
		return
	}

	// Legacy fallback (single instance from settings)
	ac, err := authelia.ParseConfig(s.AutheliaConfigPath)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"configured": true,
			"error":      err.Error(),
			"domains":    []string{},
		})
		return
	}

	autheliaDomains := authelia.GetDomains(ac)

	var npmCNAMEs []string
	instances := app.kumaSnapshot(c.Request.Context())
	npmClients, _ := app.npmRegistry.All()
	proxies, npmErr := synclib.GetNPMProxiesWithStatus(c.Request.Context(), npmClients, instances)
	if npmErr != nil {
		// Partial failure: use whatever was fetched, log the aggregate error.
		logging.LogError("app", "Partial NPM proxy fetch failure in Authelia status",
			slog.String("error", npmErr.Error()),
		)
	}
	for _, p := range proxies {
		npmCNAMEs = append(npmCNAMEs, p.CNAME)
	}
	for _, e := range app.composeAutheliaEntries() {
		npmCNAMEs = append(npmCNAMEs, e.CNAME)
	}

	matched, missing := authelia.CompareCNAMEs(npmCNAMEs, autheliaDomains)

	openAlerts := 0
	if alerts, err := app.database.GetOpenAutheliaAlerts(0); err == nil {
		openAlerts = len(alerts)
	}

	c.JSON(http.StatusOK, gin.H{
		"configured":     true,
		"domains":        autheliaDomains,
		"npm_cnames":     npmCNAMEs,
		"matched":        matched,
		"missing":        missing,
		"open_alerts":    openAlerts,
		"sync_enabled":   s.AutheliaSyncEnabled,
		"default_policy": s.AutheliaDefaultPolicy,
		"npm_error":      npmErr != nil,
		"npm_error_msg": func() string {
			if npmErr != nil {
				return npmErr.Error()
			}
			return ""
		}(),
	})
}

// buildAutheliaInstanceStatus builds a status response for a single Authelia instance.
func (app *App) buildAutheliaInstanceStatus(c *gin.Context, inst *db.AutheliaInstance) {
	ac, err := authelia.ParseConfig(inst.ConfigPath)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"configured":    true,
			"instance_id":   inst.ID,
			"instance_name": inst.Name,
			"error":         err.Error(),
			"domains":       []string{},
		})
		return
	}

	autheliaDomains := authelia.GetDomains(ac)
	npmEntries := app.resolveNPMEntries(inst.NPMInstanceIDs)
	var npmCNAMEs []string
	for _, e := range npmEntries {
		npmCNAMEs = append(npmCNAMEs, e.CNAME)
	}
	for _, e := range app.composeAutheliaEntries() {
		npmCNAMEs = append(npmCNAMEs, e.CNAME)
	}

	matched, missing := authelia.CompareCNAMEs(npmCNAMEs, autheliaDomains)

	openAlerts := 0
	if alerts, err := app.database.GetOpenAutheliaAlerts(inst.ID); err == nil {
		openAlerts = len(alerts)
	}

	c.JSON(http.StatusOK, gin.H{
		"configured":     true,
		"instance_id":    inst.ID,
		"instance_name":  inst.Name,
		"domains":        autheliaDomains,
		"npm_cnames":     npmCNAMEs,
		"matched":        matched,
		"missing":        missing,
		"open_alerts":    openAlerts,
		"sync_enabled":   inst.AutoSync,
		"default_policy": inst.DefaultPolicy,
	})
}

// AutheliaCoverage reports per-instance coverage of compose-derived service
// domains in Authelia access_control rules. Returns an empty list when the
// compose path is unreadable.
func (app *App) AutheliaCoverage(c *gin.Context) {
	instances, err := app.database.GetEnabledAutheliaInstances()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	services, cerr := synclib.LoadServices(app.settings().ComposePath)
	if cerr != nil {
		logging.LogWarn("app", "compose path unreadable, no Authelia coverage data",
			slog.String("error", cerr.Error()),
		)
		c.JSON(http.StatusOK, gin.H{"instances": []any{}})
		return
	}
	composeDomains := synclib.ComposeAutheliaEntries(services)

	type domainCoverage struct {
		Domain  string `json:"domain"`
		Service string `json:"service"`
		Covered bool   `json:"covered"`
		Policy  string `json:"policy"`
	}
	type instanceCoverage struct {
		InstanceID   int64            `json:"instance_id"`
		InstanceName string           `json:"instance_name"`
		Domains      []domainCoverage `json:"domains"`
	}

	result := make([]instanceCoverage, 0, len(instances))
	for _, inst := range instances {
		ac, aerr := authelia.ParseConfig(inst.ConfigPath)
		if aerr != nil {
			continue
		}
		var overrides map[string]string
		if inst.Overrides != "" && inst.Overrides != "{}" {
			json.Unmarshal([]byte(inst.Overrides), &overrides)
		}
		policy := inst.DefaultPolicy
		if policy == "" {
			policy = authelia.DefaultPolicy
		}
		existingDomains := authelia.GetDomains(ac)

		domains := make([]domainCoverage, 0, len(composeDomains))
		for _, e := range composeDomains {
			p := policy
			if ov, ok := overrides[e.CNAME]; ok && ov != "" {
				p = ov
			}
			domains = append(domains, domainCoverage{
				Domain:  e.CNAME,
				Service: e.Container,
				Covered: authelia.DomainMatches(e.CNAME, existingDomains) != "",
				Policy:  p,
			})
		}
		result = append(result, instanceCoverage{
			InstanceID:   inst.ID,
			InstanceName: inst.Name,
			Domains:      domains,
		})
	}
	c.JSON(http.StatusOK, gin.H{"instances": result})
}

// AutheliaAlerts returns all authelia alerts.
func (app *App) AutheliaAlerts(c *gin.Context) {
	logging.LogDebug("authelia", "Alerts requested")
	instanceID, _ := strconv.ParseInt(c.Query("instance_id"), 10, 64)
	alerts, err := app.database.GetAutheliaAlerts(instanceID)
	if err != nil {
		logging.LogError("authelia", "Failed to fetch alerts",
			slog.String("error", err.Error()),
		)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if alerts == nil {
		alerts = []db.AutheliaAlert{}
	}
	logging.LogInfo("authelia", "Alerts fetched",
		slog.Int("alert_count", len(alerts)),
	)
	c.JSON(http.StatusOK, alerts)
}

// AutheliaResolveAlert marks an authelia alert as resolved.
func (app *App) AutheliaResolveAlert(c *gin.Context) {
	idStr := c.Param("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		logging.LogError("authelia", "Invalid alert ID",
			slog.String("id_str", idStr),
		)
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	logging.LogInfo("authelia", "Resolving alert",
		slog.Int64("alert_id", id),
	)
	if err := app.database.ResolveAutheliaAlert(id); err != nil {
		logging.LogError("authelia", "Failed to resolve alert",
			slog.Int64("alert_id", id),
			slog.String("error", err.Error()),
		)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	logging.LogInfo("authelia", "Alert resolved",
		slog.Int64("alert_id", id),
	)
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "authelia_alert.resolve",
		EntityType: "authelia_alert",
		EntityID:   auditEntityID(id),
		Summary:    fmt.Sprintf("%s resolved Authelia alert #%d", auditActorLabel(actor), id),
		Metadata:   map[string]any{"alert_id": id},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "resolved"})
}

// AutheliaTempAccess returns all temporary IP access rules.
func (app *App) AutheliaTempAccess(c *gin.Context) {
	logging.LogDebug("authelia", "Temp access rules requested")
	// Evict expired temporary rules from the Authelia config before listing.
	app.cleanupExpiredTempAccess()

	instanceID, _ := strconv.ParseInt(c.Query("instance_id"), 10, 64)
	rules, err := app.database.GetTempAccessRules(instanceID)
	if err != nil {
		logging.LogError("authelia", "Failed to fetch temp access rules",
			slog.String("error", err.Error()),
		)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if rules == nil {
		rules = []db.TempAccess{}
	}
	c.JSON(http.StatusOK, rules)
}

// AutheliaAddTempAccess temporarily adds an IP/CIDR to the target Authelia
// config's internal network allow-list and records an expiring rule.
func (app *App) AutheliaAddTempAccess(c *gin.Context) {
	var input struct {
		IP         string `json:"ip"`
		Reason     string `json:"reason"`
		Duration   string `json:"duration"`   // Go duration or day/week units (e.g., "24h", "7d", "2w")
		ExpiresAt  string `json:"expires_at"` // RFC3339 timestamp (alternative to duration)
		InstanceID int64  `json:"instance_id"`
	}

	if err := c.ShouldBindJSON(&input); err != nil {
		logging.LogError("authelia", "Invalid temp access request",
			slog.String("error", err.Error()),
		)
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}

	ipInput := strings.TrimSpace(input.IP)
	if ipInput == "" {
		logging.LogError("authelia", "Temp access missing IP")
		c.JSON(http.StatusBadRequest, gin.H{"error": "ip is required"})
		return
	}
	normalizedIP, err := authelia.NormalizeNetwork(ipInput)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	now := time.Now()
	var expiresAt time.Time
	if strings.TrimSpace(input.ExpiresAt) != "" {
		parsed, perr := parseExpiryInput(input.ExpiresAt, "", now)
		if perr != nil || parsed == nil {
			msg := "invalid expires_at format, use RFC3339"
			if perr != nil {
				msg = perr.Error()
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": msg})
			return
		}
		expiresAt = *parsed
	} else if strings.TrimSpace(input.Duration) != "" {
		d, derr := parseLooseDuration(input.Duration)
		if derr != nil {
			logging.LogError("authelia", "Invalid duration format",
				slog.String("duration", input.Duration),
			)
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid duration: " + derr.Error()})
			return
		}
		expiresAt = now.Add(d)
	} else {
		c.JSON(http.StatusBadRequest, gin.H{"error": "duration or expires_at is required"})
		return
	}

	if input.InstanceID == 0 {
		if qid, err := strconv.ParseInt(c.Query("instance_id"), 10, 64); err == nil {
			input.InstanceID = qid
		}
	}
	instanceID, configPath, err := app.resolveAutheliaConfigPath(input.InstanceID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	added, err := authelia.AddWhitelistIP(configPath, normalizedIP)
	if err != nil {
		logging.LogError("authelia", "Failed to write temp access to Authelia config",
			slog.String("ip", normalizedIP), slog.String("error", err.Error()),
		)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update Authelia config: " + err.Error()})
		return
	}

	applied := added
	if !added {
		// Another active temp rule that owns this IP's config entry may have
		// added it; share ownership so the last sharing rule removes it. A
		// pre-existing permanent allowlist entry is not owned by temp rules.
		if n, cerr := app.database.CountActiveAppliedTempAccessForIP(instanceID, normalizedIP, 0); cerr == nil && n > 0 {
			applied = true
		}
	}
	rule := &db.TempAccess{
		IP:                 normalizedIP,
		Reason:             input.Reason,
		AutheliaInstanceID: instanceID,
		ExpiresAt:          expiresAt,
		CreatedAt:          now,
		Applied:            applied,
	}

	if err := app.database.AddTempAccess(rule); err != nil {
		if added {
			_, _ = authelia.RemoveWhitelistIP(configPath, normalizedIP)
		}
		logging.LogError("authelia", "Failed to create temp access",
			slog.String("ip", normalizedIP),
			slog.String("error", err.Error()),
		)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	logging.LogInfo("authelia", "Temp access created",
		slog.String("ip", normalizedIP),
		slog.String("reason", input.Reason),
		slog.Time("expires_at", expiresAt),
		slog.Bool("applied_to_config", added),
	)
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "temp_access.create",
		EntityType: "temp_access",
		EntityID:   auditEntityID(rule.ID),
		Summary:    fmt.Sprintf("%s granted temporary access to %s until %s", auditActorLabel(actor), normalizedIP, expiresAt.UTC().Format(time.RFC3339)),
		Metadata:   map[string]any{"ip": normalizedIP, "reason": input.Reason, "expires_at": expiresAt.UTC().Format(time.RFC3339), "instance_id": instanceID, "applied": applied},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "created", "id": rule.ID, "applied": added, "ip": normalizedIP})
}

// AutheliaRevokeTempAccess revokes a temporary IP access rule and removes the
// IP from Authelia's allow-list when this rule added it and no other active
// rule still uses the same IP.
func (app *App) AutheliaRevokeTempAccess(c *gin.Context) {
	idStr := c.Param("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		logging.LogError("authelia", "Invalid temp access ID",
			slog.String("id_str", idStr),
		)
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	rule, err := app.database.GetTempAccessRule(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if rule == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "temp access rule not found"})
		return
	}

	logging.LogInfo("authelia", "Revoking temp access",
		slog.Int64("rule_id", id),
	)
	if err := app.removeTempAccessConfig(rule); err != nil {
		logging.LogError("authelia", "Failed to remove temp access from Authelia config",
			slog.Int64("rule_id", id),
			slog.String("error", err.Error()),
		)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update Authelia config: " + err.Error()})
		return
	}
	if err := app.database.RevokeTempAccess(id); err != nil {
		logging.LogError("authelia", "Failed to revoke temp access",
			slog.Int64("rule_id", id),
			slog.String("error", err.Error()),
		)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	_ = app.database.MarkTempAccessApplied(id, false)

	logging.LogInfo("authelia", "Temp access revoked",
		slog.Int64("rule_id", id),
	)
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "temp_access.revoke",
		EntityType: "temp_access",
		EntityID:   auditEntityID(id),
		Summary:    fmt.Sprintf("%s revoked temporary access rule #%d (%s)", auditActorLabel(actor), id, rule.IP),
		Metadata:   map[string]any{"ip": rule.IP, "reason": rule.Reason, "instance_id": rule.AutheliaInstanceID},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{"status": "revoked"})
}

// AutheliaSync runs an Authelia sync operation (dry-run or actual).
// Accepts optional ?instance_id=:id to scope to a single instance.
// Request body can include:
//   - dry_run: bool (default: true for safety)
func (app *App) AutheliaSync(c *gin.Context) {
	start := time.Now()
	instanceID, _ := strconv.ParseInt(c.Query("instance_id"), 10, 64)

	var input struct {
		DryRun *bool `json:"dry_run"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		// Use defaults on parse error
	}
	dryRun := true
	if input.DryRun != nil {
		dryRun = *input.DryRun
	}

	if instanceID > 0 {
		// Sync a single instance
		inst, err := app.database.GetAutheliaInstance(instanceID)
		if err != nil || inst == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "authelia instance not found"})
			return
		}
		app.syncAutheliaInstance(c, inst, dryRun, start)
		return
	}

	// Sync all enabled instances (or fall back to legacy settings)
	s := app.settings()
	instances, err := app.database.GetEnabledAutheliaInstances()
	if err == nil && len(instances) > 0 {
		// Use new multi-instance path
		var allResults []gin.H
		for _, inst := range instances {
			result := app.syncAutheliaInstanceInternal(&inst, dryRun)
			allResults = append(allResults, result)
		}
		logging.LogInfo("authelia", "Authelia sync complete",
			slog.Int("instance_count", len(allResults)),
			slog.Duration("duration", time.Since(start)),
		)
		actor := app.resolveAuditActor(c)
		app.recordAudit(c, auditParams{
			Action:     "authelia.sync",
			EntityType: "authelia",
			EntityID:   "all",
			Summary:    fmt.Sprintf("%s ran Authelia sync across %d instance(s) (dry_run=%t)", auditActorLabel(actor), len(allResults), dryRun),
			Metadata:   map[string]any{"dry_run": dryRun, "instances": len(allResults)},
			Outcome:    "success",
			HTTPStatus: http.StatusOK,
		})
		c.JSON(http.StatusOK, gin.H{
			"dry_run":   dryRun,
			"instances": allResults,
			"message":   fmt.Sprintf("Synced %d Authelia instance(s)", len(instances)),
		})
		return
	}

	// Legacy fallback (single instance from settings)
	if s.AutheliaConfigPath == "" {
		logging.LogError("authelia", "Authelia sync failed — no instances configured")
		c.JSON(http.StatusBadRequest, gin.H{"error": "No Authelia instances configured"})
		return
	}

	npmClients, _ := app.npmRegistry.All()
	npmEntries, err := synclib.GetNPMProxyEntries(npmClients)
	if err != nil && len(npmEntries) == 0 {
		// All instances failed — nothing to sync.
		logging.LogError("authelia", "Failed to fetch NPM entries for Authelia sync",
			slog.String("error", err.Error()),
		)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch NPM entries: " + err.Error()})
		return
	}
	if err != nil {
		// Partial failure: proceed with the entries we have.
		logging.LogError("authelia", "Partial NPM fetch failure during Authelia sync",
			slog.String("error", err.Error()),
		)
	}
	npmEntries = append(npmEntries, app.composeAutheliaEntries()...)

	var overrides map[string]string
	if s.AutheliaSyncOverrides != "" {
		json.Unmarshal([]byte(s.AutheliaSyncOverrides), &overrides)
	}

	actions, err := authelia.SyncConfig(s.AutheliaConfigPath, s.AutheliaDBPath, npmEntries, s.AutheliaDefaultPolicy, overrides, s.AutheliaSyncEnabled, dryRun)
	if err != nil {
		logging.LogError("authelia", "Authelia sync config failed",
			slog.String("error", err.Error()),
			slog.Duration("duration", time.Since(start)),
		)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error(), "actions": actions})
		return
	}

	if !dryRun && s.AutheliaSyncEnabled {
		for _, a := range actions {
			if a.Action == "add" {
				app.database.AddAutheliaAlert(&db.AutheliaAlert{
					CNAME:     a.CNAME,
					Message:   a.Message,
					Severity:  "info",
					Status:    "resolved",
					CreatedAt: time.Now(),
				})
			}
		}
	}

	if !s.AutheliaSyncEnabled {
		for _, a := range actions {
			if a.Action == "alert" {
				app.database.AddAutheliaAlert(&db.AutheliaAlert{
					CNAME:     a.CNAME,
					Message:   a.Message,
					Severity:  "warning",
					CreatedAt: time.Now(),
				})
			}
		}
	}

	added, skipped, alerted := countActions(actions)
	logging.LogInfo("authelia", "Authelia sync complete",
		slog.Int("actions", len(actions)),
		slog.Int("added", added),
		slog.Int("skipped", skipped),
		slog.Int("alerted", alerted),
		slog.Bool("dry_run", dryRun),
		slog.Duration("duration", time.Since(start)),
	)
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "authelia.sync",
		EntityType: "authelia",
		Summary:    fmt.Sprintf("%s ran legacy Authelia sync (dry_run=%t, +%d added, %d skipped, %d alerted)", auditActorLabel(actor), dryRun, added, skipped, alerted),
		Metadata:   map[string]any{"dry_run": dryRun, "added": added, "skipped": skipped, "alerted": alerted},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{
		"dry_run": dryRun, "actions": actions,
		"added": added, "skipped": skipped, "alerted": alerted,
	})
}

// syncAutheliaInstance syncs a single Authelia instance and returns the HTTP response.
func (app *App) syncAutheliaInstance(c *gin.Context, inst *db.AutheliaInstance, dryRun bool, start time.Time) {
	npmEntries := app.resolveNPMEntries(inst.NPMInstanceIDs)
	npmEntries = append(npmEntries, app.composeAutheliaEntries()...)

	var overrides map[string]string
	if inst.Overrides != "" && inst.Overrides != "{}" {
		json.Unmarshal([]byte(inst.Overrides), &overrides)
	}

	actions, err := authelia.SyncConfig(inst.ConfigPath, inst.DBPath, npmEntries, inst.DefaultPolicy, overrides, inst.AutoSync, dryRun)
	if err != nil {
		logging.LogError("authelia", "Authelia sync config failed",
			slog.Int64("instance_id", inst.ID),
			slog.String("error", err.Error()),
			slog.Duration("duration", time.Since(start)),
		)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error(), "actions": actions, "instance_id": inst.ID})
		return
	}

	// Create alerts for this instance
	if !dryRun && inst.AutoSync {
		for _, a := range actions {
			if a.Action == "add" {
				app.database.AddAutheliaAlert(&db.AutheliaAlert{
					CNAME:              a.CNAME,
					Message:            a.Message,
					Severity:           "info",
					Status:             "resolved",
					CreatedAt:          time.Now(),
					AutheliaInstanceID: inst.ID,
				})
			}
		}
	}

	if !inst.AutoSync {
		for _, a := range actions {
			if a.Action == "alert" {
				app.database.AddAutheliaAlert(&db.AutheliaAlert{
					CNAME:              a.CNAME,
					Message:            a.Message,
					Severity:           "warning",
					CreatedAt:          time.Now(),
					AutheliaInstanceID: inst.ID,
				})
			}
		}
	}

	added, skipped, alerted := countActions(actions)
	logging.LogInfo("authelia", "Authelia sync instance complete",
		slog.Int64("instance_id", inst.ID),
		slog.Int("added", added),
		slog.Int("skipped", skipped),
		slog.Int("alerted", alerted),
		slog.Duration("duration", time.Since(start)),
	)
	actor := app.resolveAuditActor(c)
	app.recordAudit(c, auditParams{
		Action:     "authelia.sync",
		EntityType: "authelia_instance",
		EntityID:   auditEntityID(inst.ID),
		Summary:    fmt.Sprintf("%s ran Authelia sync for instance %q (dry_run=%t, +%d added, %d skipped, %d alerted)", auditActorLabel(actor), inst.Name, dryRun, added, skipped, alerted),
		Metadata:   map[string]any{"instance_id": inst.ID, "instance_name": inst.Name, "dry_run": dryRun, "added": added, "skipped": skipped, "alerted": alerted},
		Outcome:    "success",
		HTTPStatus: http.StatusOK,
	})
	c.JSON(http.StatusOK, gin.H{
		"dry_run": dryRun, "actions": actions,
		"added": added, "skipped": skipped, "alerted": alerted,
		"instance_id": inst.ID, "instance_name": inst.Name,
	})
}

// syncAutheliaInstanceInternal runs a sync for a single instance without writing an HTTP response.
func (app *App) syncAutheliaInstanceInternal(inst *db.AutheliaInstance, dryRun bool) gin.H {
	npmEntries := app.resolveNPMEntries(inst.NPMInstanceIDs)
	npmEntries = append(npmEntries, app.composeAutheliaEntries()...)

	var overrides map[string]string
	if inst.Overrides != "" && inst.Overrides != "{}" {
		json.Unmarshal([]byte(inst.Overrides), &overrides)
	}

	actions, err := authelia.SyncConfig(inst.ConfigPath, inst.DBPath, npmEntries, inst.DefaultPolicy, overrides, inst.AutoSync, dryRun)
	if err != nil {
		return gin.H{"instance_id": inst.ID, "instance_name": inst.Name, "error": err.Error()}
	}

	if !dryRun && inst.AutoSync {
		for _, a := range actions {
			if a.Action == "add" {
				app.database.AddAutheliaAlert(&db.AutheliaAlert{
					CNAME:              a.CNAME,
					Message:            a.Message,
					Severity:           "info",
					Status:             "resolved",
					CreatedAt:          time.Now(),
					AutheliaInstanceID: inst.ID,
				})
			}
		}
	}

	if !inst.AutoSync {
		for _, a := range actions {
			if a.Action == "alert" {
				app.database.AddAutheliaAlert(&db.AutheliaAlert{
					CNAME:              a.CNAME,
					Message:            a.Message,
					Severity:           "warning",
					CreatedAt:          time.Now(),
					AutheliaInstanceID: inst.ID,
				})
			}
		}
	}

	added, skipped, alerted := countActions(actions)
	return gin.H{
		"instance_id": inst.ID, "instance_name": inst.Name,
		"actions": actions, "added": added, "skipped": skipped, "alerted": alerted,
	}
}

// countActions tallies add/skip/alert actions.
func countActions(actions []authelia.SyncAction) (added, skipped, alerted int) {
	for _, a := range actions {
		switch a.Action {
		case "add":
			added++
		case "skip":
			skipped++
		case "alert":
			alerted++
		}
	}
	return
}
