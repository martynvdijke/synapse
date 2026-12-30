package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"synapse/ent"
	"synapse/ent/autheliainstance"
	"synapse/ent/dockerevent"
	"synapse/ent/kumainstance"
	"synapse/ent/migrate"
	"synapse/ent/monitor"
	"synapse/ent/npminstance"
	"synapse/ent/schema"
	"synapse/ent/servicelink"
	"synapse/ent/settings"
	"synapse/ent/syncrun"
	"synapse/internal/secrets"

	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/mattn/go-sqlite3"
)

// secretSettingKeys are stored encrypted at rest. notify_channels contains
// per-channel tokens in its JSON document, so the whole value is encrypted.
var secretSettingKeys = map[string]bool{
	"npm_pass":                   true,
	"kuma_pass":                  true,
	"trmnl_api_token":            true,
	"gotify_token":               true,
	"notify_channels":            true,
	"web_push_vapid_private_key": true,
	"fcm_service_account_json":   true,
	"smtp_password":              true,
}

type SyncRun struct {
	ID            int64      `json:"id"`
	Source        string     `json:"source"`
	Status        string     `json:"status"`
	StartedAt     time.Time  `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`
	TotalServices int        `json:"total_services"`
	Added         int        `json:"added"`
	Updated       int        `json:"updated"`
	Skipped       int        `json:"skipped"`
	Failed        int        `json:"failed"`
	DryRun        bool       `json:"dry_run"`
	ErrorMessage  string     `json:"error_message,omitempty"`
	// InstanceErrors lists every enabled instance that could not be read or
	// written during this run. Non-empty with status "completed" is impossible:
	// the sync marks such runs completed_with_errors or failed.
	InstanceErrors []schema.SyncInstanceError `json:"instance_errors,omitempty"`
}

type Monitor struct {
	ID              int64     `json:"id"`
	Name            string    `json:"name"`
	ServiceName     string    `json:"service_name"`
	MonitorType     string    `json:"monitor_type"`
	URL             string    `json:"url,omitempty"`
	DockerContainer string    `json:"docker_container,omitempty"`
	KumaID          int       `json:"kuma_id"`
	KumaInstanceID  int       `json:"kuma_instance_id"`
	CreatedAt       time.Time `json:"created_at"`
}

// ServiceLink ties a compose service name to an NPM proxy host and a Kuma
// monitor. npm_instance_id / kuma_instance_id of 0 mean "not linked" on that
// side. npm_details / kuma_details are JSON snapshots of the integration's
// cached configuration, refreshed via the link refresh endpoint.
type ServiceLink struct {
	ID              int64      `json:"id"`
	ServiceName     string     `json:"service_name"`
	NPMInstanceID   int        `json:"npm_instance_id"`
	NPMHostName     string     `json:"npm_host_name,omitempty"`
	NPMDetails      string     `json:"npm_details,omitempty"`
	KumaInstanceID  int        `json:"kuma_instance_id"`
	KumaMonitorID   int        `json:"kuma_monitor_id"`
	KumaMonitorName string     `json:"kuma_monitor_name,omitempty"`
	KumaDetails     string     `json:"kuma_details,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       *time.Time `json:"updated_at,omitempty"`
}

// DockerEvent is a persisted event observed from the Docker Engine events
// stream. image_old/image_new are set for synthesized "image updated" events.
type DockerEvent struct {
	ID        int64     `json:"id"`
	EventType string    `json:"event_type"`
	Action    string    `json:"action"`
	ActorID   string    `json:"actor_id,omitempty"`
	ActorName string    `json:"actor_name,omitempty"`
	Image     string    `json:"image,omitempty"`
	Status    string    `json:"status,omitempty"`
	ImageOld  string    `json:"image_old,omitempty"`
	ImageNew  string    `json:"image_new,omitempty"`
	Payload   string    `json:"payload,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// DockerEventFilter restricts a docker event listing query.
type DockerEventFilter struct {
	EventType string
	Action    string
	Container string
	Since     *time.Time
	Limit     int
}

// KumaInstance holds the connection details for a single Uptime Kuma
// instance. Multiple instances may be configured; syncs fan out to all
// enabled instances.
type KumaInstance struct {
	ID           int64     `json:"id"`
	Name         string    `json:"name"`
	URL          string    `json:"url"`
	Username     string    `json:"username"`
	Password     string    `json:"password,omitempty"`
	SessionToken string    `json:"-"`
	Enabled      bool      `json:"enabled"`
	CreatedAt    time.Time `json:"created_at"`
}

// NPMInstance holds the connection details for a single Nginx Proxy Manager
// instance. Multiple instances may be configured; syncs fan out to all
// enabled instances.
type NPMInstance struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	Username  string    `json:"username"`
	Password  string    `json:"password,omitempty"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
}

type AdminUser struct {
	ID            int64  `json:"id"`
	Username      string `json:"username"`
	Password      string `json:"-"`
	Email         string `json:"email,omitempty"`
	IsAdmin       bool   `json:"is_admin"`
	EmailVerified bool   `json:"email_verified"`
}

// InviteCode is a single-use registration invite generated by an admin.
// ExpiresAt == nil means the invite never expires until it is used or revoked.
type InviteCode struct {
	ID                 int64      `json:"id"`
	Code               string     `json:"code"`
	CreatedBy          int64      `json:"created_by"`
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
	UsedAt             *time.Time `json:"used_at,omitempty"`
	UsedBy             int64      `json:"used_by,omitempty"`
	RevokedAt          *time.Time `json:"revoked_at,omitempty"`
	Note               string     `json:"note,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	AutheliaInstanceID int64      `json:"authelia_instance_id,omitempty"`
	AutheliaGroups     []string   `json:"authelia_groups,omitempty"`
	RecipientEmail     string     `json:"recipient_email,omitempty"`
	EmailSentAt        *time.Time `json:"email_sent_at,omitempty"`
}

// APIToken is a bearer credential used to authorize mutation requests.
// Only the SHA-256 hash of the secret is persisted; the plaintext secret is
// shown exactly once at creation/rotation time and never stored or logged.
type APIToken struct {
	ID         int64      `json:"id"`
	OwnerID    int64      `json:"owner_id"`
	Name       string     `json:"name"`
	Hash       string     `json:"-"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

type AutheliaInstance struct {
	ID             int64     `json:"id"`
	Name           string    `json:"name"`
	ConfigPath     string    `json:"config_path"`
	DBPath         string    `json:"db_path,omitempty"`
	DefaultPolicy  string    `json:"default_policy"`
	Overrides      string    `json:"overrides,omitempty"`
	AutoSync       bool      `json:"auto_sync"`
	NPMInstanceIDs string    `json:"npm_instance_ids,omitempty"` // JSON array, empty=all NPMs
	Enabled        bool      `json:"enabled"`
	CreatedAt      time.Time `json:"created_at"`
}

type AutheliaAlert struct {
	ID                 int64     `json:"id"`
	CNAME              string    `json:"cname"`
	Message            string    `json:"message"`
	Severity           string    `json:"severity"`
	Status             string    `json:"status"`
	AutheliaInstanceID int64     `json:"authelia_instance_id,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}

type TempAccess struct {
	ID                 int64     `json:"id"`
	IP                 string    `json:"ip"`
	Reason             string    `json:"reason"`
	AutheliaInstanceID int64     `json:"authelia_instance_id,omitempty"`
	ExpiresAt          time.Time `json:"expires_at"`
	CreatedAt          time.Time `json:"created_at"`
	Status             string    `json:"status"`
	Applied            bool      `json:"applied"`
}

type Settings struct {
	ComposePath           string `json:"compose_path"`
	NPMHost               string `json:"npm_host"`
	NPMUser               string `json:"npm_user"`
	NPMPass               string `json:"npm_pass"`
	KumaURL               string `json:"kuma_url"`
	KumaUser              string `json:"kuma_user"`
	KumaPass              string `json:"kuma_pass"`
	AutheliaConfigPath    string `json:"authelia_config_path"`
	AutheliaDBPath        string `json:"authelia_db_path"`
	AutheliaSyncEnabled   bool   `json:"authelia_sync_enabled"`
	AutheliaDefaultPolicy string `json:"authelia_default_policy"`
	AutheliaSyncOverrides string `json:"authelia_sync_overrides"`
	OTelEndpoint          string `json:"otel_endpoint"`
	OTelEnabled           bool   `json:"otel_enabled"`
	EinkEnabled           bool   `json:"eink_enabled"`
	TrmnlApiToken         string `json:"trmnl_api_token"`
	NotifyEnabled         bool   `json:"notify_enabled"`
	NotifyIntervalMinutes int    `json:"notify_interval_minutes"`
	GotifyURL             string `json:"gotify_url"`
	GotifyToken           string `json:"gotify_token"`
	GotifyPriority        int    `json:"gotify_priority"`
	// NotifyChannels is the JSON document of notification channel entries
	// (see internal/notify/channels.Config). Empty = legacy gotify_* keys.
	NotifyChannels            string `json:"notify_channels"`
	DockerSocket              string `json:"docker_socket"`
	DockerEventsEnabled       bool   `json:"docker_events_enabled"`
	DockerEventsRetentionDays int    `json:"docker_events_retention_days"`
	ReconcileEnabled          bool   `json:"reconcile_enabled"`
	ReconcileIntervalMinutes  int    `json:"reconcile_interval_minutes"`
	ReconcileDryRunDefault    bool   `json:"reconcile_dry_run_default"`
	NotifyDockerDie           bool   `json:"notify_docker_die"`
	NotifyDockerHealth        bool   `json:"notify_docker_health"`
	NotifyDockerImage         bool   `json:"notify_docker_image"`
	NotifyReconcile           bool   `json:"notify_reconcile"`
	NotifyAlerts              bool   `json:"notify_alerts"`
	NotifySync                bool   `json:"notify_sync"`
	NotifyCooldownMinutes     int    `json:"notify_cooldown_minutes"`
	NotifyPersistent          bool   `json:"notify_persistent"`
	AlertsEnabled             bool   `json:"alerts_enabled"`
	AlertEvalIntervalSeconds  int    `json:"alert_eval_interval_seconds"`
	AlertReminderMinutes      int    `json:"alert_reminder_minutes"`
	KumaDefaultTags           string `json:"kuma_default_tags"`

	// Push notifications (Web Push + FCM). PushEnabled is the global master
	// switch; NotifyNewItem is the general "new item created" toggle.
	PushEnabled            bool   `json:"push_enabled"`
	NotifyNewItem          bool   `json:"notify_new_item"`
	WebPushEnabled         bool   `json:"web_push_enabled"`
	WebPushVAPIDPublicKey  string `json:"web_push_vapid_public_key"`
	WebPushVAPIDPrivateKey string `json:"web_push_vapid_private_key"`
	WebPushSubject         string `json:"web_push_subject"`
	FCMEnabled             bool   `json:"fcm_enabled"`
	FCMProjectID           string `json:"fcm_project_id"`
	FCMServiceAccountJSON  string `json:"fcm_service_account_json"`
	FCMAndroidChannelID    string `json:"fcm_android_channel_id"`

	// Email / SMTP delivery.
	SMTPEnabled   bool   `json:"smtp_enabled"`
	SMTPHost      string `json:"smtp_host"`
	SMTPPort      int    `json:"smtp_port"`
	SMTPSecurity  string `json:"smtp_security"`
	SMTPUsername  string `json:"smtp_username"`
	SMTPPassword  string `json:"smtp_password"`
	SMTPFromEmail string `json:"smtp_from_email"`
	SMTPFromName  string `json:"smtp_from_name"`
	PublicURL     string `json:"public_url"`
}

// PushPreferences holds a user's per-channel notification opt-ins.
type PushPreferences struct {
	UserID    int64     `json:"user_id"`
	Enabled   bool      `json:"enabled"`
	WebPush   bool      `json:"web_push"`
	FCM       bool      `json:"fcm"`
	NewItem   bool      `json:"new_item"`
	UpdatedAt time.Time `json:"updated_at"`
}

// PushSubscription is a browser Web Push subscription.
type PushSubscription struct {
	ID        int64     `json:"id"`
	UserID    int64     `json:"user_id"`
	Endpoint  string    `json:"endpoint"`
	P256DH    string    `json:"p256dh"`
	Auth      string    `json:"auth"`
	UserAgent string    `json:"user_agent"`
	CreatedAt time.Time `json:"created_at"`
}

// PushDevice is an FCM registration token for a mobile device.
type PushDevice struct {
	ID         int64     `json:"id"`
	UserID     int64     `json:"user_id"`
	Token      string    `json:"token"`
	Platform   string    `json:"platform"`
	DeviceName string    `json:"device_name"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeen   time.Time `json:"last_seen"`
}

type DB struct {
	client *ent.Client
	rawDB  *sql.DB
	enc    *secrets.Cipher
}

func Open(path string) (*DB, error) {
	cipher, err := secrets.Load(path)
	if err != nil {
		return nil, err
	}
	return OpenWithCipher(path, cipher)
}

// OpenWithCipher opens a database with an explicit encryption cipher. Used by
// tests and by callers that resolve the key themselves.
func OpenWithCipher(path string, cipher *secrets.Cipher) (*DB, error) {
	drv, err := entsql.Open("sqlite3", path+"?_journal_mode=WAL&_busy_timeout=5000&_fk=1")
	if err != nil {
		return nil, err
	}
	sqlDB := drv.DB()
	sqlDB.SetMaxOpenConns(1)

	client := ent.NewClient(ent.Driver(drv))
	if err := client.Schema.Create(context.Background(), migrate.WithForeignKeys(false)); err != nil {
		return nil, err
	}

	db := &DB{client: client, rawDB: sqlDB, enc: cipher}
	if err := db.createAdminUsersTable(); err != nil {
		return nil, err
	}
	if err := db.createInviteCodesTable(); err != nil {
		return nil, err
	}
	if err := db.createEmailVerificationsTable(); err != nil {
		return nil, err
	}
	if err := db.createAutheliaTables(); err != nil {
		return nil, err
	}
	if err := db.createAlertTables(); err != nil {
		return nil, err
	}
	if err := db.createAPITokensTable(); err != nil {
		return nil, err
	}
	if err := db.createSessionsTable(); err != nil {
		return nil, err
	}
	if err := db.createPushTables(); err != nil {
		return nil, err
	}
	if err := db.createAuditTable(); err != nil {
		return nil, err
	}
	if err := db.EncryptLegacySecrets(); err != nil {
		return nil, err
	}
	return db, nil
}

func (db *DB) createAdminUsersTable() error {
	_, err := db.rawDB.Exec(`CREATE TABLE IF NOT EXISTS admin_users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		username TEXT NOT NULL UNIQUE,
		password TEXT NOT NULL,
		email TEXT NOT NULL DEFAULT '',
		is_admin INTEGER NOT NULL DEFAULT 1,
		email_verified INTEGER NOT NULL DEFAULT 1
	)`)
	if err != nil {
		return err
	}
	// Migrate databases created before roles/email existed. Existing users keep
	// admin access so upgrades do not lock the operator out.
	if err := db.ensureColumn("admin_users", "email", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := db.ensureColumn("admin_users", "is_admin", "INTEGER NOT NULL DEFAULT 1"); err != nil {
		return err
	}
	if err := db.ensureColumn("admin_users", "email_verified", "INTEGER NOT NULL DEFAULT 1"); err != nil {
		return err
	}
	// Existing accounts predate email verification and stay verified.
	_, err = db.rawDB.Exec("UPDATE admin_users SET email_verified = 1 WHERE email_verified IS NULL")
	return err
}

func (db *DB) ensureColumn(table, column, definition string) error {
	rows, err := db.rawDB.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if found {
		return nil
	}
	_, err = db.rawDB.Exec("ALTER TABLE " + table + " ADD COLUMN " + column + " " + definition)
	return err
}

func (db *DB) createInviteCodesTable() error {
	_, err := db.rawDB.Exec(`CREATE TABLE IF NOT EXISTS invite_codes (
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
		authelia_groups_json TEXT NOT NULL DEFAULT '[]',
		recipient_email TEXT NOT NULL DEFAULT '',
		email_sent_at DATETIME
	)`)
	if err != nil {
		return err
	}
	if err := db.ensureColumn("invite_codes", "recipient_email", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := db.ensureColumn("invite_codes", "email_sent_at", "DATETIME"); err != nil {
		return err
	}
	_, err = db.rawDB.Exec(`CREATE INDEX IF NOT EXISTS idx_invite_codes_code ON invite_codes(code)`)
	return err
}

func (db *DB) createAutheliaTables() error {
	_, err := db.rawDB.Exec(`CREATE TABLE IF NOT EXISTS authelia_alerts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		cname TEXT NOT NULL,
		message TEXT NOT NULL DEFAULT '',
		severity TEXT NOT NULL DEFAULT 'warning',
		status TEXT NOT NULL DEFAULT 'open',
		authelia_instance_id INTEGER DEFAULT 0,
		created_at DATETIME NOT NULL
	)`)
	if err != nil {
		return err
	}

	_, err = db.rawDB.Exec(`CREATE TABLE IF NOT EXISTS temp_access (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ip TEXT NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		authelia_instance_id INTEGER DEFAULT 0,
		expires_at DATETIME NOT NULL,
		created_at DATETIME NOT NULL,
		status TEXT NOT NULL DEFAULT 'active',
		applied INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		return err
	}
	if err := db.ensureColumn("temp_access", "applied", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	return nil
}

// createAPITokensTable creates the bearer-token store. The migration is
// reversible: dropping this table (and restoring the legacy trmnl_api_token
// setting) restores the pre-change behavior, since no other table references it.
func (db *DB) createAPITokensTable() error {
	_, err := db.rawDB.Exec(`CREATE TABLE IF NOT EXISTS api_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		owner_id INTEGER NOT NULL,
		name TEXT NOT NULL,
		hash TEXT NOT NULL UNIQUE,
		created_at DATETIME NOT NULL,
		expires_at DATETIME,
		revoked_at DATETIME,
		last_used_at DATETIME
	)`)
	if err != nil {
		return err
	}
	if _, err := db.rawDB.Exec(`CREATE INDEX IF NOT EXISTS idx_api_tokens_owner ON api_tokens(owner_id)`); err != nil {
		return err
	}
	_, err = db.rawDB.Exec(`CREATE INDEX IF NOT EXISTS idx_api_tokens_hash ON api_tokens(hash)`)
	return err
}

// createPushTables creates the per-user push preference, Web Push subscription
// and FCM device stores.
func (db *DB) createPushTables() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS push_preferences (
			user_id INTEGER PRIMARY KEY,
			enabled INTEGER NOT NULL DEFAULT 1,
			web_push INTEGER NOT NULL DEFAULT 1,
			fcm INTEGER NOT NULL DEFAULT 1,
			new_item INTEGER NOT NULL DEFAULT 1,
			updated_at DATETIME NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS push_subscriptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			endpoint TEXT NOT NULL UNIQUE,
			p256dh TEXT NOT NULL,
			auth TEXT NOT NULL,
			user_agent TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_push_subscriptions_user ON push_subscriptions(user_id)`,
		`CREATE TABLE IF NOT EXISTS push_devices (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			token TEXT NOT NULL UNIQUE,
			platform TEXT NOT NULL DEFAULT 'android',
			device_name TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL,
			last_seen DATETIME NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_push_devices_user ON push_devices(user_id)`,
	}
	for _, stmt := range stmts {
		if _, err := db.rawDB.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) CreateAdminUser(username, passwordHash string) (int64, error) {
	return db.CreateUser(username, passwordHash, "", true)
}

// CreateUser inserts a local account with an explicit role. Email is optional
// and stored for display/Authelia provisioning. Accounts created this way
// (setup/admin/OIDC) are email-verified by default.
func (db *DB) CreateUser(username, passwordHash, email string, isAdmin bool) (int64, error) {
	return db.createUser(username, passwordHash, email, isAdmin, true)
}

// CreateUnverifiedUser inserts a local account whose email still needs
// verification. Used by invite-code registration.
func (db *DB) CreateUnverifiedUser(username, passwordHash, email string, isAdmin bool) (int64, error) {
	return db.createUser(username, passwordHash, email, isAdmin, false)
}

func (db *DB) createUser(username, passwordHash, email string, isAdmin, emailVerified bool) (int64, error) {
	res, err := db.rawDB.Exec(
		"INSERT INTO admin_users (username, password, email, is_admin, email_verified) VALUES (?, ?, ?, ?, ?)",
		username, passwordHash, email, boolInt(isAdmin), boolInt(emailVerified),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (db *DB) scanAdminUser(row *sql.Row) (*AdminUser, error) {
	var u AdminUser
	var isAdmin, emailVerified int
	if err := row.Scan(&u.ID, &u.Username, &u.Password, &u.Email, &isAdmin, &emailVerified); err != nil {
		return nil, err
	}
	u.IsAdmin = isAdmin != 0
	u.EmailVerified = emailVerified != 0
	return &u, nil
}

const adminUserColumns = `id, username, password, email, is_admin, email_verified`

func (db *DB) GetAdminUser(username string) (*AdminUser, error) {
	return db.scanAdminUser(db.rawDB.QueryRow(
		"SELECT "+adminUserColumns+" FROM admin_users WHERE username = ?", username))
}

// GetAdminUserByID returns a user by its primary key.
func (db *DB) GetAdminUserByID(id int64) (*AdminUser, error) {
	return db.scanAdminUser(db.rawDB.QueryRow(
		"SELECT "+adminUserColumns+" FROM admin_users WHERE id = ?", id))
}

// ListAdminUsers returns all local accounts ordered by id.
func (db *DB) ListAdminUsers() ([]AdminUser, error) {
	rows, err := db.rawDB.Query("SELECT " + adminUserColumns + " FROM admin_users ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	users := []AdminUser{}
	for rows.Next() {
		var u AdminUser
		var isAdmin, emailVerified int
		if err := rows.Scan(&u.ID, &u.Username, &u.Password, &u.Email, &isAdmin, &emailVerified); err != nil {
			return nil, err
		}
		u.IsAdmin = isAdmin != 0
		u.EmailVerified = emailVerified != 0
		users = append(users, u)
	}
	return users, rows.Err()
}

// SetUserEmailVerified updates a user's email verification flag.
func (db *DB) SetUserEmailVerified(id int64, verified bool) error {
	_, err := db.rawDB.Exec("UPDATE admin_users SET email_verified = ? WHERE id = ?", boolInt(verified), id)
	return err
}

func (db *DB) UpdateAdminUserRole(id int64, isAdmin bool) error {
	_, err := db.rawDB.Exec("UPDATE admin_users SET is_admin = ? WHERE id = ?", boolInt(isAdmin), id)
	return err
}

func (db *DB) DeleteAdminUser(id int64) error {
	_, err := db.rawDB.Exec("DELETE FROM admin_users WHERE id = ?", id)
	return err
}

func (db *DB) CountAdminUsers() (int, error) {
	var count int
	err := db.rawDB.QueryRow("SELECT COUNT(*) FROM admin_users").Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

// GetFirstAdminUser returns the user with the lowest id (the original setup
// user). Used as the default owner for migrated tokens.
func (db *DB) GetFirstAdminUser() (*AdminUser, error) {
	return db.scanAdminUser(db.rawDB.QueryRow(
		"SELECT " + adminUserColumns + " FROM admin_users ORDER BY id LIMIT 1"))
}

// --- Invite code store ---

func scanInviteCode(scanner interface{ Scan(...any) error }) (*InviteCode, error) {
	var inv InviteCode
	var expiresAt, usedAt, revokedAt, emailSentAt sql.NullString
	var groupsJSON string
	err := scanner.Scan(
		&inv.ID, &inv.Code, &inv.CreatedBy, &expiresAt, &usedAt, &inv.UsedBy,
		&revokedAt, &inv.Note, &inv.CreatedAt, &inv.AutheliaInstanceID, &groupsJSON,
		&inv.RecipientEmail, &emailSentAt,
	)
	if err != nil {
		return nil, err
	}
	parseTime := func(s sql.NullString) *time.Time {
		if !s.Valid || strings.TrimSpace(s.String) == "" {
			return nil
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, s.String); err == nil {
				return &t
			}
		}
		return nil
	}
	inv.ExpiresAt = parseTime(expiresAt)
	inv.UsedAt = parseTime(usedAt)
	inv.RevokedAt = parseTime(revokedAt)
	inv.EmailSentAt = parseTime(emailSentAt)
	if groupsJSON != "" {
		_ = json.Unmarshal([]byte(groupsJSON), &inv.AutheliaGroups)
	}
	return &inv, nil
}

const inviteColumns = `id, code, created_by, expires_at, used_at, used_by, revoked_at, note, created_at, authelia_instance_id, authelia_groups_json, recipient_email, email_sent_at`

func (db *DB) CreateInviteCode(inv *InviteCode) (int64, error) {
	if inv.CreatedAt.IsZero() {
		inv.CreatedAt = time.Now()
	}
	groups := inv.AutheliaGroups
	if groups == nil {
		groups = []string{}
	}
	gj, err := json.Marshal(groups)
	if err != nil {
		return 0, err
	}
	var expiresAt any
	if inv.ExpiresAt != nil {
		expiresAt = inv.ExpiresAt.UTC().Format(time.RFC3339)
	}
	var emailSentAt any
	if inv.EmailSentAt != nil {
		emailSentAt = inv.EmailSentAt.UTC().Format(time.RFC3339)
	}
	res, err := db.rawDB.Exec(
		`INSERT INTO invite_codes (code, created_by, expires_at, note, created_at, authelia_instance_id, authelia_groups_json, recipient_email, email_sent_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		inv.Code, inv.CreatedBy, expiresAt, inv.Note, inv.CreatedAt.UTC().Format(time.RFC3339), inv.AutheliaInstanceID, string(gj), inv.RecipientEmail, emailSentAt,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// SetInviteCodeEmailSentAt records the last successful invite email delivery.
func (db *DB) SetInviteCodeEmailSentAt(id int64, sentAt time.Time) error {
	_, err := db.rawDB.Exec(
		`UPDATE invite_codes SET email_sent_at = ? WHERE id = ?`,
		sentAt.UTC().Format(time.RFC3339), id,
	)
	return err
}

func (db *DB) ListInviteCodes() ([]InviteCode, error) {
	rows, err := db.rawDB.Query("SELECT " + inviteColumns + " FROM invite_codes ORDER BY id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	invites := []InviteCode{}
	for rows.Next() {
		inv, err := scanInviteCode(rows)
		if err != nil {
			return nil, err
		}
		invites = append(invites, *inv)
	}
	return invites, rows.Err()
}

func (db *DB) GetInviteCode(code string) (*InviteCode, error) {
	inv, err := scanInviteCode(db.rawDB.QueryRow("SELECT "+inviteColumns+" FROM invite_codes WHERE code = ?", code))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return inv, err
}

func (db *DB) GetInviteCodeByID(id int64) (*InviteCode, error) {
	inv, err := scanInviteCode(db.rawDB.QueryRow("SELECT "+inviteColumns+" FROM invite_codes WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return inv, err
}

// MarkInviteCodeUsed atomically claims an invite if it is still unused and not
// revoked. Returns false when another request already consumed it.
func (db *DB) MarkInviteCodeUsed(id, userID int64) (bool, error) {
	res, err := db.rawDB.Exec(
		`UPDATE invite_codes SET used_at = ?, used_by = ?
		 WHERE id = ? AND used_at IS NULL AND revoked_at IS NULL`,
		time.Now().UTC().Format(time.RFC3339), userID, id,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetInviteCodeUsedBy records which account consumed a claimed invite.
func (db *DB) SetInviteCodeUsedBy(id, userID int64) error {
	_, err := db.rawDB.Exec("UPDATE invite_codes SET used_by = ? WHERE id = ?", userID, id)
	return err
}

func (db *DB) RevokeInviteCode(id int64) error {
	_, err := db.rawDB.Exec(
		`UPDATE invite_codes SET revoked_at = ? WHERE id = ? AND used_at IS NULL AND revoked_at IS NULL`,
		time.Now().UTC().Format(time.RFC3339), id,
	)
	return err
}

// ReleaseInviteCode clears a claim when provisioning a user failed midway.
func (db *DB) ReleaseInviteCode(id int64) error {
	_, err := db.rawDB.Exec(
		`UPDATE invite_codes SET used_at = NULL, used_by = 0 WHERE id = ?`, id,
	)
	return err
}

// --- API token store ---

// HashToken returns the hex-encoded SHA-256 digest of a token secret. This is
// the only representation of a token that is ever persisted or compared.
func HashToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func scanAPIToken(row *sql.Row) (*APIToken, error) {
	var t APIToken
	var expiresAt, revokedAt, lastUsedAt sql.NullString
	err := row.Scan(&t.ID, &t.OwnerID, &t.Name, &t.Hash, &t.CreatedAt, &expiresAt, &revokedAt, &lastUsedAt)
	if err != nil {
		return nil, err
	}
	if expiresAt.Valid {
		if ts, err := time.Parse(time.RFC3339, expiresAt.String); err == nil {
			t.ExpiresAt = &ts
		}
	}
	if revokedAt.Valid {
		if ts, err := time.Parse(time.RFC3339, revokedAt.String); err == nil {
			t.RevokedAt = &ts
		}
	}
	if lastUsedAt.Valid {
		if ts, err := time.Parse(time.RFC3339, lastUsedAt.String); err == nil {
			t.LastUsedAt = &ts
		}
	}
	return &t, nil
}

func (db *DB) CreateAPIToken(ownerID int64, name, hash string, expiresAt *time.Time) (int64, error) {
	var exp interface{}
	if expiresAt != nil {
		exp = expiresAt.Format(time.RFC3339)
	}
	res, err := db.rawDB.Exec(
		"INSERT INTO api_tokens (owner_id, name, hash, created_at, expires_at) VALUES (?, ?, ?, ?, ?)",
		ownerID, name, hash, time.Now().Format(time.RFC3339), exp,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (db *DB) GetAPITokenByHash(hash string) (*APIToken, error) {
	row := db.rawDB.QueryRow(
		"SELECT id, owner_id, name, hash, created_at, expires_at, revoked_at, last_used_at FROM api_tokens WHERE hash = ?",
		hash,
	)
	t, err := scanAPIToken(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

func (db *DB) GetAPITokenByID(id int64) (*APIToken, error) {
	row := db.rawDB.QueryRow(
		"SELECT id, owner_id, name, hash, created_at, expires_at, revoked_at, last_used_at FROM api_tokens WHERE id = ?",
		id,
	)
	t, err := scanAPIToken(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

func (db *DB) ListAPITokens(ownerID int64) ([]APIToken, error) {
	rows, err := db.rawDB.Query(
		"SELECT id, owner_id, name, hash, created_at, expires_at, revoked_at, last_used_at FROM api_tokens WHERE owner_id = ? ORDER BY created_at DESC",
		ownerID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tokens []APIToken
	for rows.Next() {
		var t APIToken
		var expiresAt, revokedAt, lastUsedAt sql.NullString
		if err := rows.Scan(&t.ID, &t.OwnerID, &t.Name, &t.Hash, &t.CreatedAt, &expiresAt, &revokedAt, &lastUsedAt); err != nil {
			return nil, err
		}
		if expiresAt.Valid {
			if ts, err := time.Parse(time.RFC3339, expiresAt.String); err == nil {
				t.ExpiresAt = &ts
			}
		}
		if revokedAt.Valid {
			if ts, err := time.Parse(time.RFC3339, revokedAt.String); err == nil {
				t.RevokedAt = &ts
			}
		}
		if lastUsedAt.Valid {
			if ts, err := time.Parse(time.RFC3339, lastUsedAt.String); err == nil {
				t.LastUsedAt = &ts
			}
		}
		tokens = append(tokens, t)
	}
	return tokens, rows.Err()
}

func (db *DB) RevokeAPIToken(id int64) error {
	_, err := db.rawDB.Exec("UPDATE api_tokens SET revoked_at = ? WHERE id = ?", time.Now().Format(time.RFC3339), id)
	return err
}

func (db *DB) RotateAPIToken(id int64, newHash string) error {
	_, err := db.rawDB.Exec(
		"UPDATE api_tokens SET hash = ?, revoked_at = NULL, last_used_at = NULL WHERE id = ?",
		newHash, id,
	)
	return err
}

func (db *DB) TouchAPIToken(id int64) error {
	_, err := db.rawDB.Exec("UPDATE api_tokens SET last_used_at = ? WHERE id = ?", time.Now().Format(time.RFC3339), id)
	return err
}

func (db *DB) DeleteAPIToken(id int64) error {
	_, err := db.rawDB.Exec("DELETE FROM api_tokens WHERE id = ?", id)
	return err
}

// DeleteSetting removes a settings key. Used by the TRMNL token migration to
// drop the obsolete placeholder credential after provisioning a real token.
func (db *DB) DeleteSetting(key string) error {
	_, err := db.client.Settings.Delete().Where(settings.KeyEQ(key)).Exec(context.Background())
	return err
}

// MigrateTrmnlToken provisions an API token from the legacy trmnl_api_token
// setting (owner = first admin user) and removes the obsolete setting key.
// Idempotent: if a token with the same hash already exists, only the setting is
// removed. No-op when the setting is empty or no admin user exists yet.
func (db *DB) MigrateTrmnlToken() error {
	s := db.GetSettings(Settings{})
	if s.TrmnlApiToken == "" {
		return nil
	}
	owner, err := db.GetFirstAdminUser()
	if err != nil {
		if err == sql.ErrNoRows {
			return nil // fresh install, nothing to migrate
		}
		return err
	}
	hash := HashToken(s.TrmnlApiToken)
	existing, err := db.GetAPITokenByHash(hash)
	if err != nil {
		return err
	}
	if existing == nil {
		if _, err := db.CreateAPIToken(owner.ID, "TRMNL (migrated)", hash, nil); err != nil {
			return err
		}
	}
	return db.DeleteSetting("trmnl_api_token")
}

func (db *DB) Close() error {
	return db.client.Close()
}

func toSyncRun(e *ent.SyncRun) SyncRun {
	r := SyncRun{
		ID:            int64(e.ID),
		Source:        e.Source,
		Status:        e.Status,
		StartedAt:     e.StartedAt,
		TotalServices: e.TotalServices,
		Added:         e.Added,
		Updated:       e.Updated,
		Skipped:       e.Skipped,
		Failed:        e.Failed,
		DryRun:        e.DryRun,
		ErrorMessage:  e.ErrorMessage,
	}
	if len(e.InstanceErrors) > 0 {
		r.InstanceErrors = e.InstanceErrors
	}
	if e.FinishedAt != nil {
		r.FinishedAt = e.FinishedAt
	}
	return r
}

func toMonitor(e *ent.Monitor) Monitor {
	return Monitor{
		ID:              int64(e.ID),
		Name:            e.Name,
		ServiceName:     e.ServiceName,
		MonitorType:     e.MonitorType,
		URL:             e.URL,
		DockerContainer: e.DockerContainer,
		KumaID:          e.KumaID,
		KumaInstanceID:  e.KumaInstanceID,
		CreatedAt:       e.CreatedAt,
	}
}

func (db *DB) toKumaInstance(e *ent.KumaInstance) KumaInstance {
	return KumaInstance{
		ID:           int64(e.ID),
		Name:         e.Name,
		URL:          e.URL,
		Username:     e.Username,
		Password:     db.decryptSecret(e.Password),
		SessionToken: db.decryptSecret(e.SessionToken),
		Enabled:      e.Enabled,
		CreatedAt:    e.CreatedAt,
	}
}

func (db *DB) toNPMInstance(e *ent.NPMInstance) NPMInstance {
	return NPMInstance{
		ID:        int64(e.ID),
		Name:      e.Name,
		URL:       e.URL,
		Username:  e.Username,
		Password:  db.decryptSecret(e.Password),
		Enabled:   e.Enabled,
		CreatedAt: e.CreatedAt,
	}
}

// decryptSecret returns legacy plaintext unchanged and decrypts values written
// by this build. A decryption failure yields an empty secret rather than the
// ciphertext, so a wrong key can never be used as a credential.
func (db *DB) decryptSecret(value string) string {
	if value == "" || db.enc == nil || !secrets.IsEncrypted(value) {
		return value
	}
	plain, err := db.enc.Decrypt(value)
	if err != nil {
		return ""
	}
	return plain
}

func toAutheliaInstance(e *ent.AutheliaInstance) AutheliaInstance {
	return AutheliaInstance{
		ID:             int64(e.ID),
		Name:           e.Name,
		ConfigPath:     e.ConfigPath,
		DBPath:         e.DbPath,
		DefaultPolicy:  e.DefaultPolicy,
		Overrides:      e.Overrides,
		AutoSync:       e.AutoSync,
		NPMInstanceIDs: e.NpmInstanceIds,
		Enabled:        e.Enabled,
		CreatedAt:      e.CreatedAt,
	}
}

func (db *DB) CreateSyncRun(run *SyncRun) (int64, error) {
	q := db.client.SyncRun.Create().
		SetSource(run.Source).
		SetStatus(run.Status).
		SetStartedAt(run.StartedAt).
		SetTotalServices(run.TotalServices).
		SetAdded(run.Added).
		SetUpdated(run.Updated).
		SetSkipped(run.Skipped).
		SetFailed(run.Failed).
		SetDryRun(run.DryRun)
	if run.ErrorMessage != "" {
		q.SetErrorMessage(run.ErrorMessage)
	}
	if len(run.InstanceErrors) > 0 {
		q.SetInstanceErrors(run.InstanceErrors)
	}
	e, err := q.Save(context.Background())
	if err != nil {
		return 0, err
	}
	return int64(e.ID), nil
}

func (db *DB) FinishSyncRun(id int64, status string, added, skipped, failed int, errMsg string) error {
	return db.FinishSyncRunWithErrors(id, status, added, skipped, failed, errMsg, nil)
}

// FinishSyncRunWithErrors completes a sync run and records the per-instance
// failures that the counters alone cannot express.
func (db *DB) FinishSyncRunWithErrors(id int64, status string, added, skipped, failed int, errMsg string, instanceErrors []schema.SyncInstanceError) error {
	return db.FinishSyncRunWithUpdatedErrors(id, status, added, 0, skipped, failed, errMsg, instanceErrors)
}

// FinishSyncRunWithUpdatedErrors completes a sync run, including the updated
// counter for reconciliation edits, and records the per-instance failures that
// the counters alone cannot express.
func (db *DB) FinishSyncRunWithUpdatedErrors(id int64, status string, added, updated, skipped, failed int, errMsg string, instanceErrors []schema.SyncInstanceError) error {
	q := db.client.SyncRun.UpdateOneID(int(id)).
		SetStatus(status).
		SetFinishedAt(time.Now()).
		SetAdded(added).
		SetUpdated(updated).
		SetSkipped(skipped).
		SetFailed(failed).
		SetErrorMessage(errMsg)
	if len(instanceErrors) > 0 {
		q.SetInstanceErrors(instanceErrors)
	} else {
		q.ClearInstanceErrors()
	}
	_, err := q.Save(context.Background())
	return err
}

// FinishReconcileRun completes a reconcile run, including the updated counter
// that only reconcile produces.
func (db *DB) FinishReconcileRun(id int64, status string, added, updated, skipped, failed int, errMsg string) error {
	return db.FinishReconcileRunWithErrors(id, status, added, updated, skipped, failed, errMsg, nil)
}

// FinishReconcileRunWithErrors completes a reconcile run and records the
// per-instance read/write failures alongside it.
func (db *DB) FinishReconcileRunWithErrors(id int64, status string, added, updated, skipped, failed int, errMsg string, instanceErrors []schema.SyncInstanceError) error {
	q := db.client.SyncRun.UpdateOneID(int(id)).
		SetStatus(status).
		SetFinishedAt(time.Now()).
		SetAdded(added).
		SetUpdated(updated).
		SetSkipped(skipped).
		SetFailed(failed).
		SetErrorMessage(errMsg)
	if len(instanceErrors) > 0 {
		q.SetInstanceErrors(instanceErrors)
	} else {
		q.ClearInstanceErrors()
	}
	_, err := q.Save(context.Background())
	return err
}

func (db *DB) GetSyncRuns(limit int) ([]SyncRun, error) {
	entries, err := db.client.SyncRun.Query().
		Order(syncrun.ByID(entsql.OrderDesc())).
		Limit(limit).
		All(context.Background())
	if err != nil {
		return nil, err
	}
	result := make([]SyncRun, len(entries))
	for i, e := range entries {
		result[i] = toSyncRun(e)
	}
	return result, nil
}

func (db *DB) GetLatestSyncRun(source string) (*SyncRun, error) {
	q := db.client.SyncRun.Query().Order(syncrun.ByID(entsql.OrderDesc())).Limit(1)
	if source != "" {
		q = q.Where(syncrun.Source(source))
	}
	e, err := q.Only(context.Background())
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	r := toSyncRun(e)
	return &r, nil
}

// GetLastCompletedSyncRun returns the most recent successful run for a
// source ("docker", "npm", "reconcile"), or nil when none exists.
func (db *DB) GetLastCompletedSyncRun(source string) (*SyncRun, error) {
	e, err := db.client.SyncRun.Query().
		Where(syncrun.Source(source), syncrun.Status("completed")).
		Order(syncrun.ByID(entsql.OrderDesc())).
		First(context.Background())
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	r := toSyncRun(e)
	return &r, nil
}

func (db *DB) AddMonitor(m *Monitor) error {
	_, err := db.client.Monitor.Create().
		SetName(m.Name).
		SetServiceName(m.ServiceName).
		SetMonitorType(m.MonitorType).
		SetURL(m.URL).
		SetDockerContainer(m.DockerContainer).
		SetKumaID(m.KumaID).
		SetKumaInstanceID(m.KumaInstanceID).
		SetCreatedAt(m.CreatedAt).
		Save(context.Background())
	if err != nil {
		if ent.IsConstraintError(err) {
			return nil
		}
		return err
	}
	return nil
}

// UpsertMonitor records a monitor that exists in Kuma. It creates the row when
// absent and, when present, updates the Kuma id (and target fields) so a
// monitor adopted after a name/external-id match is keyed for future runs.
func (db *DB) UpsertMonitor(m *Monitor) error {
	e, err := db.client.Monitor.Query().
		Where(
			monitor.Name(m.Name),
			monitor.MonitorType(m.MonitorType),
			monitor.KumaInstanceID(m.KumaInstanceID),
		).
		Only(context.Background())
	if err == nil {
		_, uerr := db.client.Monitor.UpdateOneID(e.ID).
			SetKumaID(m.KumaID).
			SetURL(m.URL).
			SetDockerContainer(m.DockerContainer).
			Save(context.Background())
		return uerr
	}
	if !ent.IsNotFound(err) {
		return err
	}
	return db.AddMonitor(m)
}

func (db *DB) GetMonitors() ([]Monitor, error) {
	entries, err := db.client.Monitor.Query().
		Order(monitor.ByID(entsql.OrderDesc())).
		All(context.Background())
	if err != nil {
		return nil, err
	}
	result := make([]Monitor, len(entries))
	for i, e := range entries {
		result[i] = toMonitor(e)
	}
	return result, nil
}

func (db *DB) GetMonitorCount() (int, error) {
	return db.client.Monitor.Query().Count(context.Background())
}

// --- ServiceLink CRUD ---

func toServiceLink(e *ent.ServiceLink) ServiceLink {
	return ServiceLink{
		ID:              int64(e.ID),
		ServiceName:     e.ServiceName,
		NPMInstanceID:   e.NpmInstanceID,
		NPMHostName:     e.NpmHostName,
		NPMDetails:      e.NpmDetails,
		KumaInstanceID:  e.KumaInstanceID,
		KumaMonitorID:   e.KumaMonitorID,
		KumaMonitorName: e.KumaMonitorName,
		KumaDetails:     e.KumaDetails,
		CreatedAt:       e.CreatedAt,
		UpdatedAt:       e.UpdatedAt,
	}
}

// CreateServiceLink persists a new service link.
func (db *DB) CreateServiceLink(l *ServiceLink) (*ServiceLink, error) {
	now := time.Now()
	q := db.client.ServiceLink.Create().
		SetServiceName(l.ServiceName).
		SetNpmInstanceID(l.NPMInstanceID).
		SetNpmHostName(l.NPMHostName).
		SetNpmDetails(l.NPMDetails).
		SetKumaInstanceID(l.KumaInstanceID).
		SetKumaMonitorID(l.KumaMonitorID).
		SetKumaMonitorName(l.KumaMonitorName).
		SetKumaDetails(l.KumaDetails).
		SetCreatedAt(now)
	if l.CreatedAt.IsZero() {
		q.SetCreatedAt(now)
	} else {
		q.SetCreatedAt(l.CreatedAt)
	}
	e, err := q.Save(context.Background())
	if err != nil {
		return nil, err
	}
	r := toServiceLink(e)
	return &r, nil
}

// GetServiceLinks returns all service links ordered by id.
func (db *DB) GetServiceLinks() ([]ServiceLink, error) {
	entries, err := db.client.ServiceLink.Query().
		Order(servicelink.ByID(entsql.OrderAsc())).
		All(context.Background())
	if err != nil {
		return nil, err
	}
	result := make([]ServiceLink, len(entries))
	for i, e := range entries {
		result[i] = toServiceLink(e)
	}
	return result, nil
}

// GetServiceLink returns a single service link by id.
func (db *DB) GetServiceLink(id int64) (*ServiceLink, error) {
	e, err := db.client.ServiceLink.Query().
		Where(servicelink.IDEQ(int(id))).
		Only(context.Background())
	if err != nil {
		return nil, err
	}
	r := toServiceLink(e)
	return &r, nil
}

// GetServiceLinkByService returns the link for a compose service name, if any.
func (db *DB) GetServiceLinkByService(name string) (*ServiceLink, error) {
	e, err := db.client.ServiceLink.Query().
		Where(servicelink.ServiceNameEQ(name)).
		Only(context.Background())
	if err != nil {
		return nil, err
	}
	r := toServiceLink(e)
	return &r, nil
}

// UpdateServiceLink updates the mutable fields of a service link.
func (db *DB) UpdateServiceLink(l *ServiceLink) error {
	now := time.Now()
	_, err := db.client.ServiceLink.Update().
		Where(servicelink.IDEQ(int(l.ID))).
		SetNpmInstanceID(l.NPMInstanceID).
		SetNpmHostName(l.NPMHostName).
		SetNpmDetails(l.NPMDetails).
		SetKumaInstanceID(l.KumaInstanceID).
		SetKumaMonitorID(l.KumaMonitorID).
		SetKumaMonitorName(l.KumaMonitorName).
		SetKumaDetails(l.KumaDetails).
		SetNillableUpdatedAt(&now).
		Save(context.Background())
	return err
}

// DeleteServiceLink removes a service link by id.
func (db *DB) DeleteServiceLink(id int64) error {
	_, err := db.client.ServiceLink.Delete().
		Where(servicelink.IDEQ(int(id))).
		Exec(context.Background())
	return err
}

// UpsertServiceLink inserts a link or updates the existing one with the same
// service name. Returns the resulting link.
func (db *DB) UpsertServiceLink(l *ServiceLink) (*ServiceLink, error) {
	existing, err := db.GetServiceLinkByService(l.ServiceName)
	if err != nil {
		if ent.IsNotFound(err) {
			return db.CreateServiceLink(l)
		}
		return nil, err
	}
	l.ID = existing.ID
	if err := db.UpdateServiceLink(l); err != nil {
		return nil, err
	}
	return db.GetServiceLink(l.ID)
}

// --- DockerEvent CRUD ---

func toDockerEvent(e *ent.DockerEvent) DockerEvent {
	return DockerEvent{
		ID:        int64(e.ID),
		EventType: e.EventType,
		Action:    e.Action,
		ActorID:   e.ActorID,
		ActorName: e.ActorName,
		Image:     e.Image,
		Status:    e.Status,
		ImageOld:  e.ImageOld,
		ImageNew:  e.ImageNew,
		Payload:   e.Payload,
		CreatedAt: e.CreatedAt,
	}
}

// CreateDockerEvent persists a docker event.
func (db *DB) CreateDockerEvent(ev *DockerEvent) error {
	_, err := db.client.DockerEvent.Create().
		SetEventType(ev.EventType).
		SetAction(ev.Action).
		SetActorID(ev.ActorID).
		SetActorName(ev.ActorName).
		SetImage(ev.Image).
		SetStatus(ev.Status).
		SetImageOld(ev.ImageOld).
		SetImageNew(ev.ImageNew).
		SetPayload(ev.Payload).
		SetCreatedAt(ev.CreatedAt).
		Save(context.Background())
	return err
}

// ListDockerEvents returns docker events matching the filter, newest first.
func (db *DB) ListDockerEvents(f DockerEventFilter) ([]DockerEvent, error) {
	q := db.client.DockerEvent.Query()
	if f.EventType != "" {
		q = q.Where(dockerevent.EventTypeEQ(f.EventType))
	}
	if f.Action != "" {
		q = q.Where(dockerevent.ActionEQ(f.Action))
	}
	if f.Container != "" {
		q = q.Where(
			dockerevent.Or(
				dockerevent.ActorNameContains(f.Container),
				dockerevent.ActorIDContains(f.Container),
			),
		)
	}
	if f.Since != nil {
		q = q.Where(dockerevent.CreatedAtGTE(*f.Since))
	}
	q = q.Order(dockerevent.ByCreatedAt(entsql.OrderDesc()))
	if f.Limit > 0 {
		q = q.Limit(f.Limit)
	}
	entries, err := q.All(context.Background())
	if err != nil {
		return nil, err
	}
	result := make([]DockerEvent, len(entries))
	for i, e := range entries {
		result[i] = toDockerEvent(e)
	}
	return result, nil
}

// PurgeDockerEvents deletes all docker events older than the given time.
func (db *DB) PurgeDockerEvents(before time.Time) (int, error) {
	n, err := db.client.DockerEvent.Delete().
		Where(dockerevent.CreatedAtLT(before)).
		Exec(context.Background())
	return n, err
}

// --- KumaInstance CRUD ---

// CreateKumaInstance inserts a new Kuma instance row and returns it.
func (db *DB) CreateKumaInstance(k *KumaInstance) (*KumaInstance, error) {
	encPass, err := db.enc.Encrypt(k.Password)
	if err != nil {
		return nil, err
	}
	e, err := db.client.KumaInstance.Create().
		SetName(k.Name).
		SetURL(k.URL).
		SetUsername(k.Username).
		SetPassword(encPass).
		SetEnabled(k.Enabled).
		SetCreatedAt(time.Now()).
		Save(context.Background())
	if err != nil {
		return nil, err
	}
	r := db.toKumaInstance(e)
	return &r, nil
}

// GetKumaInstances returns all configured Kuma instances ordered by id.
func (db *DB) GetKumaInstances() ([]KumaInstance, error) {
	entries, err := db.client.KumaInstance.Query().
		Order(kumainstance.ByID(entsql.OrderAsc())).
		All(context.Background())
	if err != nil {
		return nil, err
	}
	result := make([]KumaInstance, len(entries))
	for i, e := range entries {
		result[i] = db.toKumaInstance(e)
	}
	return result, nil
}

// GetKumaInstance returns a single instance by id.
func (db *DB) GetKumaInstance(id int64) (*KumaInstance, error) {
	e, err := db.client.KumaInstance.Query().
		Where(kumainstance.IDEQ(int(id))).
		Only(context.Background())
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	r := db.toKumaInstance(e)
	return &r, nil
}

// GetEnabledKumaInstances returns all enabled instances ordered by id.
func (db *DB) GetEnabledKumaInstances() ([]KumaInstance, error) {
	entries, err := db.client.KumaInstance.Query().
		Where(kumainstance.Enabled(true)).
		Order(kumainstance.ByID(entsql.OrderAsc())).
		All(context.Background())
	if err != nil {
		return nil, err
	}
	result := make([]KumaInstance, len(entries))
	for i, e := range entries {
		result[i] = db.toKumaInstance(e)
	}
	return result, nil
}

// UpdateKumaInstance updates an existing instance. If password is empty the
// existing password is preserved. The persisted session token is cleared when
// the credential identity changes (URL, username, or a replaced password) so a
// stale JWT can never be reused against a different account or server; purely
// cosmetic changes (name, enabled) keep the token.
func (db *DB) UpdateKumaInstance(id int64, k *KumaInstance) error {
	q := db.client.KumaInstance.UpdateOneID(int(id)).
		SetName(k.Name).
		SetURL(k.URL).
		SetUsername(k.Username).
		SetEnabled(k.Enabled)
	if k.Password != "" {
		encPass, err := db.enc.Encrypt(k.Password)
		if err != nil {
			return err
		}
		q.SetPassword(encPass)
	}
	existing, err := db.client.KumaInstance.Query().
		Where(kumainstance.IDEQ(int(id))).
		Only(context.Background())
	if err == nil {
		if k.URL != existing.URL || k.Username != existing.Username || k.Password != "" {
			q.SetSessionToken("")
		}
	} else if !ent.IsNotFound(err) {
		return err
	}
	_, err = q.Save(context.Background())
	return err
}

// UpdateKumaInstanceToken persists (or clears, when token is empty) the
// session token for an instance. It is deliberately separate from
// UpdateKumaInstance so ordinary settings saves can never clobber a token
// minted by the sync client.
func (db *DB) UpdateKumaInstanceToken(id int64, token string) error {
	q := db.client.KumaInstance.UpdateOneID(int(id))
	if token == "" {
		q.SetSessionToken("")
	} else {
		encTok, err := db.enc.Encrypt(token)
		if err != nil {
			return err
		}
		q.SetSessionToken(encTok)
	}
	_, err := q.Save(context.Background())
	return err
}

// DeleteKumaInstance removes an instance and cascades its monitors.
func (db *DB) DeleteKumaInstance(id int64) error {
	// Delete monitors belonging to this instance first.
	_, err := db.client.Monitor.Delete().
		Where(monitor.KumaInstanceIDEQ(int(id))).
		Exec(context.Background())
	if err != nil && !ent.IsNotFound(err) {
		return err
	}
	return db.client.KumaInstance.DeleteOneID(int(id)).Exec(context.Background())
}

// MigrateKumaInstances migrates the legacy single-instance kuma_* settings
// into KumaInstance rows. It is idempotent: if instances already exist it
// does nothing. When instances are created, existing Monitor rows are
// backfilled with the default instance's id.
//
// The legacy settings are read from the provided Settings value (which the
// caller populates from the Settings KV table and/or env-var defaults).
func (db *DB) MigrateKumaInstances(legacy Settings) error {
	existing, err := db.GetKumaInstances()
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return nil
	}
	if legacy.KumaURL == "" {
		// No legacy config to migrate; leave empty. The user can add
		// instances via the UI.
		return nil
	}
	inst, err := db.CreateKumaInstance(&KumaInstance{
		Name:     "default",
		URL:      legacy.KumaURL,
		Username: legacy.KumaUser,
		Password: legacy.KumaPass,
		Enabled:  true,
	})
	if err != nil {
		return err
	}
	// Backfill existing monitors (created before multi-instance) to the
	// default instance.
	_, err = db.client.Monitor.Update().
		Where(monitor.KumaInstanceIDEQ(0)).
		SetKumaInstanceID(int(inst.ID)).
		Save(context.Background())
	return err
}

// --- NPMInstance CRUD ---

// CreateNPMInstance inserts a new NPM instance row and returns it.
func (db *DB) CreateNPMInstance(n *NPMInstance) (*NPMInstance, error) {
	encPass, err := db.enc.Encrypt(n.Password)
	if err != nil {
		return nil, err
	}
	e, err := db.client.NPMInstance.Create().
		SetName(n.Name).
		SetURL(n.URL).
		SetUsername(n.Username).
		SetPassword(encPass).
		SetEnabled(n.Enabled).
		SetCreatedAt(time.Now()).
		Save(context.Background())
	if err != nil {
		return nil, err
	}
	r := db.toNPMInstance(e)
	return &r, nil
}

// GetNPMInstances returns all configured NPM instances ordered by id.
func (db *DB) GetNPMInstances() ([]NPMInstance, error) {
	entries, err := db.client.NPMInstance.Query().
		Order(npminstance.ByID(entsql.OrderAsc())).
		All(context.Background())
	if err != nil {
		return nil, err
	}
	result := make([]NPMInstance, len(entries))
	for i, e := range entries {
		result[i] = db.toNPMInstance(e)
	}
	return result, nil
}

// GetNPMInstance returns a single instance by id.
func (db *DB) GetNPMInstance(id int64) (*NPMInstance, error) {
	e, err := db.client.NPMInstance.Query().
		Where(npminstance.IDEQ(int(id))).
		Only(context.Background())
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	r := db.toNPMInstance(e)
	return &r, nil
}

// GetEnabledNPMInstances returns all enabled instances ordered by id.
func (db *DB) GetEnabledNPMInstances() ([]NPMInstance, error) {
	entries, err := db.client.NPMInstance.Query().
		Where(npminstance.Enabled(true)).
		Order(npminstance.ByID(entsql.OrderAsc())).
		All(context.Background())
	if err != nil {
		return nil, err
	}
	result := make([]NPMInstance, len(entries))
	for i, e := range entries {
		result[i] = db.toNPMInstance(e)
	}
	return result, nil
}

// UpdateNPMInstance updates an existing instance. If password is empty the
// existing password is preserved.
func (db *DB) UpdateNPMInstance(id int64, n *NPMInstance) error {
	q := db.client.NPMInstance.UpdateOneID(int(id)).
		SetName(n.Name).
		SetURL(n.URL).
		SetUsername(n.Username).
		SetEnabled(n.Enabled)
	if n.Password != "" {
		encPass, err := db.enc.Encrypt(n.Password)
		if err != nil {
			return err
		}
		q.SetPassword(encPass)
	}
	_, err := q.Save(context.Background())
	return err
}

// DeleteNPMInstance removes an instance. NPM instances don't own monitors
// (monitors belong to Kuma instances), so no cascade is needed.
func (db *DB) DeleteNPMInstance(id int64) error {
	return db.client.NPMInstance.DeleteOneID(int(id)).Exec(context.Background())
}

// MigrateNPMInstances migrates the legacy single-instance npm_* settings
// into NPMInstance rows. It is idempotent: if instances already exist it
// does nothing.
func (db *DB) MigrateNPMInstances(legacy Settings) error {
	existing, err := db.GetNPMInstances()
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return nil
	}
	if legacy.NPMHost == "" {
		return nil
	}
	_, err = db.CreateNPMInstance(&NPMInstance{
		Name:     "default",
		URL:      legacy.NPMHost,
		Username: legacy.NPMUser,
		Password: legacy.NPMPass,
		Enabled:  true,
	})
	return err
}

// --- AutheliaInstance CRUD ---

// CreateAutheliaInstance inserts a new Authelia instance row and returns it.
func (db *DB) CreateAutheliaInstance(a *AutheliaInstance) (*AutheliaInstance, error) {
	e, err := db.client.AutheliaInstance.Create().
		SetName(a.Name).
		SetConfigPath(a.ConfigPath).
		SetDbPath(a.DBPath).
		SetDefaultPolicy(a.DefaultPolicy).
		SetOverrides(a.Overrides).
		SetAutoSync(a.AutoSync).
		SetNpmInstanceIds(a.NPMInstanceIDs).
		SetEnabled(a.Enabled).
		SetCreatedAt(time.Now()).
		Save(context.Background())
	if err != nil {
		return nil, err
	}
	r := toAutheliaInstance(e)
	return &r, nil
}

// GetAutheliaInstances returns all configured Authelia instances ordered by id.
func (db *DB) GetAutheliaInstances() ([]AutheliaInstance, error) {
	entries, err := db.client.AutheliaInstance.Query().
		Order(autheliainstance.ByID(entsql.OrderAsc())).
		All(context.Background())
	if err != nil {
		return nil, err
	}
	result := make([]AutheliaInstance, len(entries))
	for i, e := range entries {
		result[i] = toAutheliaInstance(e)
	}
	return result, nil
}

// GetAutheliaInstance returns a single instance by id.
func (db *DB) GetAutheliaInstance(id int64) (*AutheliaInstance, error) {
	e, err := db.client.AutheliaInstance.Query().
		Where(autheliainstance.IDEQ(int(id))).
		Only(context.Background())
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	r := toAutheliaInstance(e)
	return &r, nil
}

// GetEnabledAutheliaInstances returns all enabled instances ordered by id.
func (db *DB) GetEnabledAutheliaInstances() ([]AutheliaInstance, error) {
	entries, err := db.client.AutheliaInstance.Query().
		Where(autheliainstance.Enabled(true)).
		Order(autheliainstance.ByID(entsql.OrderAsc())).
		All(context.Background())
	if err != nil {
		return nil, err
	}
	result := make([]AutheliaInstance, len(entries))
	for i, e := range entries {
		result[i] = toAutheliaInstance(e)
	}
	return result, nil
}

// UpdateAutheliaInstance updates an existing instance. Overrides is preserved
// if the incoming value is empty.
func (db *DB) UpdateAutheliaInstance(id int64, a *AutheliaInstance) error {
	q := db.client.AutheliaInstance.UpdateOneID(int(id)).
		SetName(a.Name).
		SetConfigPath(a.ConfigPath).
		SetDbPath(a.DBPath).
		SetDefaultPolicy(a.DefaultPolicy).
		SetAutoSync(a.AutoSync).
		SetNpmInstanceIds(a.NPMInstanceIDs).
		SetEnabled(a.Enabled)
	if a.Overrides != "" {
		q.SetOverrides(a.Overrides)
	}
	_, err := q.Save(context.Background())
	return err
}

// DeleteAutheliaInstance removes an instance and cascades its alerts and temp access rules.
func (db *DB) DeleteAutheliaInstance(id int64) error {
	// Delete alerts and temp access belonging to this instance first.
	_, err := db.rawDB.Exec("DELETE FROM authelia_alerts WHERE authelia_instance_id = ?", id)
	if err != nil {
		return err
	}
	_, err = db.rawDB.Exec("DELETE FROM temp_access WHERE authelia_instance_id = ?", id)
	if err != nil {
		return err
	}
	return db.client.AutheliaInstance.DeleteOneID(int(id)).Exec(context.Background())
}

// MigrateAutheliaInstances migrates the legacy single-instance authelia_*
// settings into AutheliaInstance rows. It is idempotent: if instances already
// exist it does nothing.
func (db *DB) MigrateAutheliaInstances(legacy Settings) error {
	existing, err := db.GetAutheliaInstances()
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return nil
	}
	if legacy.AutheliaConfigPath == "" {
		return nil
	}

	inst, err := db.CreateAutheliaInstance(&AutheliaInstance{
		Name:           "default",
		ConfigPath:     legacy.AutheliaConfigPath,
		DBPath:         legacy.AutheliaDBPath,
		DefaultPolicy:  legacy.AutheliaDefaultPolicy,
		Overrides:      legacy.AutheliaSyncOverrides,
		AutoSync:       legacy.AutheliaSyncEnabled,
		Enabled:        true,
		NPMInstanceIDs: "",
	})
	if err != nil {
		return err
	}

	// Backfill existing alerts and temp access to the default instance.
	_, err = db.rawDB.Exec("UPDATE authelia_alerts SET authelia_instance_id = ? WHERE authelia_instance_id IS NULL OR authelia_instance_id = 0", inst.ID)
	if err != nil {
		return err
	}
	_, err = db.rawDB.Exec("UPDATE temp_access SET authelia_instance_id = ? WHERE authelia_instance_id IS NULL OR authelia_instance_id = 0", inst.ID)
	return err
}

func (db *DB) GetSettings(defaults Settings) Settings {
	s := defaults
	rows, err := db.client.Settings.Query().All(context.Background())
	if err != nil {
		return s
	}
	toEncrypt := make(map[string]string)
	for _, row := range rows {
		value := row.Value
		if secretSettingKeys[row.Key] && value != "" {
			if secrets.IsEncrypted(value) {
				plain, derr := db.enc.Decrypt(value)
				if derr != nil {
					// A wrong key must never be used as a credential.
					value = ""
				} else {
					value = plain
				}
			} else {
				// Legacy plaintext: transparently migrate it after the read.
				toEncrypt[row.Key] = value
			}
		}
		switch row.Key {
		case "compose_path":
			s.ComposePath = row.Value
		case "npm_host":
			s.NPMHost = row.Value
		case "npm_user":
			s.NPMUser = row.Value
		case "npm_pass":
			s.NPMPass = value
		case "kuma_url":
			s.KumaURL = row.Value
		case "kuma_user":
			s.KumaUser = row.Value
		case "kuma_pass":
			s.KumaPass = value
		case "authelia_config_path":
			s.AutheliaConfigPath = row.Value
		case "authelia_db_path":
			s.AutheliaDBPath = row.Value
		case "authelia_sync_enabled":
			s.AutheliaSyncEnabled = row.Value == "true"
		case "authelia_default_policy":
			s.AutheliaDefaultPolicy = row.Value
		case "authelia_sync_overrides":
			s.AutheliaSyncOverrides = row.Value
		case "otel_endpoint":
			s.OTelEndpoint = row.Value
		case "otel_enabled":
			s.OTelEnabled = row.Value == "true"
		case "eink_enabled":
			s.EinkEnabled = row.Value == "true"
		case "trmnl_api_token":
			s.TrmnlApiToken = value
		case "notify_enabled":
			s.NotifyEnabled, _ = strconv.ParseBool(row.Value)
		case "notify_interval_minutes":
			if v, err := strconv.Atoi(row.Value); err == nil {
				s.NotifyIntervalMinutes = v
			}
		case "gotify_url":
			s.GotifyURL = row.Value
		case "gotify_token":
			s.GotifyToken = value
		case "gotify_priority":
			if v, err := strconv.Atoi(row.Value); err == nil {
				s.GotifyPriority = v
			}
		case "notify_channels":
			s.NotifyChannels = value
		case "docker_socket":
			s.DockerSocket = row.Value
		case "docker_events_enabled":
			s.DockerEventsEnabled = row.Value == "true"
		case "docker_events_retention_days":
			if v, err := strconv.Atoi(row.Value); err == nil {
				s.DockerEventsRetentionDays = v
			}
		case "reconcile_enabled":
			s.ReconcileEnabled = row.Value == "true"
		case "reconcile_interval_minutes":
			if v, err := strconv.Atoi(row.Value); err == nil {
				s.ReconcileIntervalMinutes = v
			}
		case "reconcile_dry_run_default":
			s.ReconcileDryRunDefault = row.Value == "true"
		case "notify_docker_die":
			s.NotifyDockerDie = row.Value == "true"
		case "notify_docker_health":
			s.NotifyDockerHealth = row.Value == "true"
		case "notify_docker_image":
			s.NotifyDockerImage = row.Value == "true"
		case "notify_reconcile":
			s.NotifyReconcile = row.Value == "true"
		case "notify_cooldown_minutes":
			if v, err := strconv.Atoi(row.Value); err == nil {
				s.NotifyCooldownMinutes = v
			}
		case "notify_alerts":
			s.NotifyAlerts = row.Value == "true"
		case "notify_sync":
			s.NotifySync = row.Value == "true"
		case "alerts_enabled":
			s.AlertsEnabled = row.Value == "true"
		case "alert_eval_interval_seconds":
			if v, err := strconv.Atoi(row.Value); err == nil {
				s.AlertEvalIntervalSeconds = v
			}
		case "alert_reminder_minutes":
			if v, err := strconv.Atoi(row.Value); err == nil {
				s.AlertReminderMinutes = v
			}
		case "kuma_default_tags":
			s.KumaDefaultTags = row.Value
		case "notify_persistent":
			s.NotifyPersistent = row.Value == "true"
		case "push_enabled":
			s.PushEnabled = row.Value == "true"
		case "notify_new_item":
			s.NotifyNewItem = row.Value == "true"
		case "web_push_enabled":
			s.WebPushEnabled = row.Value == "true"
		case "web_push_vapid_public_key":
			s.WebPushVAPIDPublicKey = row.Value
		case "web_push_vapid_private_key":
			s.WebPushVAPIDPrivateKey = value
		case "web_push_subject":
			s.WebPushSubject = row.Value
		case "fcm_enabled":
			s.FCMEnabled = row.Value == "true"
		case "fcm_project_id":
			s.FCMProjectID = row.Value
		case "fcm_service_account_json":
			s.FCMServiceAccountJSON = value
		case "fcm_android_channel_id":
			s.FCMAndroidChannelID = row.Value
		case "smtp_enabled":
			s.SMTPEnabled = row.Value == "true"
		case "smtp_host":
			s.SMTPHost = row.Value
		case "smtp_port":
			if v, err := strconv.Atoi(row.Value); err == nil && v > 0 {
				s.SMTPPort = v
			}
		case "smtp_security":
			if row.Value != "" {
				s.SMTPSecurity = row.Value
			}
		case "smtp_username":
			s.SMTPUsername = row.Value
		case "smtp_password":
			s.SMTPPassword = value
		case "smtp_from_email":
			s.SMTPFromEmail = row.Value
		case "smtp_from_name":
			s.SMTPFromName = row.Value
		case "public_url":
			s.PublicURL = row.Value
		}
	}
	if len(toEncrypt) > 0 {
		// Transparent migration: persist legacy plaintext as ciphertext.
		_ = db.SaveSettingsMap(toEncrypt)
	}
	return s
}

func (db *DB) SaveSettingsMap(pairs map[string]string) error {
	for k, v := range pairs {
		if secretSettingKeys[k] && v != "" && !secrets.IsEncrypted(v) {
			enc, err := db.enc.Encrypt(v)
			if err != nil {
				return err
			}
			v = enc
		}
		created, err := db.client.Settings.Create().
			SetKey(k).
			SetValue(v).
			Save(context.Background())
		if err != nil {
			if ent.IsConstraintError(err) {
				_, err = db.client.Settings.Update().
					Where(settings.KeyEQ(k)).
					SetValue(v).
					Save(context.Background())
				if err != nil {
					return err
				}
				continue
			}
			return err
		}
		_ = created
	}
	return nil
}

// EncryptLegacySecrets re-encrypts plaintext secrets written by older builds.
// It runs at startup so existing installs are hardened without user action;
// values that already carry the encryption prefix are left untouched, which
// makes the migration safe to run on every boot.
func (db *DB) EncryptLegacySecrets() error {
	if db.enc == nil {
		return nil
	}
	for key := range secretSettingKeys {
		if err := db.encryptColumnValue("settings", "key", "value", "key", key); err != nil {
			return err
		}
	}
	for _, table := range []string{"kuma_instances", "npm_instances"} {
		if err := db.encryptColumnValue(table, "id", "password", "", ""); err != nil {
			return err
		}
	}
	return nil
}

// encryptColumnValue encrypts every non-empty, not-yet-encrypted value in a
// column. When matchColumn is set only that row is considered.
func (db *DB) encryptColumnValue(table, idColumn, valueColumn, matchColumn, matchValue string) error {
	query := `SELECT ` + idColumn + `, ` + valueColumn + ` FROM ` + table + ` WHERE ` + valueColumn + ` <> ''`
	args := []any{}
	if matchColumn != "" {
		query += ` AND ` + matchColumn + ` = ?`
		args = append(args, matchValue)
	}
	rows, err := db.rawDB.Query(query, args...)
	if err != nil {
		return err
	}
	type row struct {
		id    string
		value string
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.value); err != nil {
			rows.Close()
			return err
		}
		if !secrets.IsEncrypted(r.value) {
			pending = append(pending, r)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	// MaxOpenConns is 1, so updates must wait until the cursor is closed.
	for _, r := range pending {
		enc, err := db.enc.Encrypt(r.value)
		if err != nil {
			return err
		}
		if _, err := db.rawDB.Exec(
			`UPDATE `+table+` SET `+valueColumn+` = ? WHERE `+idColumn+` = ?`, enc, r.id,
		); err != nil {
			return err
		}
	}
	return nil
}

// SaveSettings saves all known settings keys. Used by tests; prefer SaveSettingsMap for partial updates.
func (db *DB) SaveSettings(s Settings) error {
	return db.SaveSettingsMap(map[string]string{
		"compose_path":                 s.ComposePath,
		"npm_host":                     s.NPMHost,
		"npm_user":                     s.NPMUser,
		"npm_pass":                     s.NPMPass,
		"kuma_url":                     s.KumaURL,
		"kuma_user":                    s.KumaUser,
		"kuma_pass":                    s.KumaPass,
		"authelia_config_path":         s.AutheliaConfigPath,
		"authelia_db_path":             s.AutheliaDBPath,
		"authelia_sync_enabled":        strconv.FormatBool(s.AutheliaSyncEnabled),
		"authelia_default_policy":      s.AutheliaDefaultPolicy,
		"authelia_sync_overrides":      s.AutheliaSyncOverrides,
		"otel_endpoint":                s.OTelEndpoint,
		"otel_enabled":                 strconv.FormatBool(s.OTelEnabled),
		"eink_enabled":                 strconv.FormatBool(s.EinkEnabled),
		"trmnl_api_token":              s.TrmnlApiToken,
		"notify_enabled":               strconv.FormatBool(s.NotifyEnabled),
		"notify_interval_minutes":      strconv.Itoa(s.NotifyIntervalMinutes),
		"gotify_url":                   s.GotifyURL,
		"gotify_token":                 s.GotifyToken,
		"gotify_priority":              strconv.Itoa(s.GotifyPriority),
		"notify_channels":              s.NotifyChannels,
		"docker_socket":                s.DockerSocket,
		"docker_events_enabled":        strconv.FormatBool(s.DockerEventsEnabled),
		"docker_events_retention_days": strconv.Itoa(s.DockerEventsRetentionDays),
		"reconcile_enabled":            strconv.FormatBool(s.ReconcileEnabled),
		"reconcile_interval_minutes":   strconv.Itoa(s.ReconcileIntervalMinutes),
		"reconcile_dry_run_default":    strconv.FormatBool(s.ReconcileDryRunDefault),
		"notify_docker_die":            strconv.FormatBool(s.NotifyDockerDie),
		"notify_docker_health":         strconv.FormatBool(s.NotifyDockerHealth),
		"notify_docker_image":          strconv.FormatBool(s.NotifyDockerImage),
		"notify_reconcile":             strconv.FormatBool(s.NotifyReconcile),
		"notify_cooldown_minutes":      strconv.Itoa(s.NotifyCooldownMinutes),
		"notify_persistent":            strconv.FormatBool(s.NotifyPersistent),
		"notify_alerts":                strconv.FormatBool(s.NotifyAlerts),
		"notify_sync":                  strconv.FormatBool(s.NotifySync),
		"alerts_enabled":               strconv.FormatBool(s.AlertsEnabled),
		"alert_eval_interval_seconds":  strconv.Itoa(s.AlertEvalIntervalSeconds),
		"alert_reminder_minutes":       strconv.Itoa(s.AlertReminderMinutes),
		"kuma_default_tags":            s.KumaDefaultTags,
		"push_enabled":                 strconv.FormatBool(s.PushEnabled),
		"notify_new_item":              strconv.FormatBool(s.NotifyNewItem),
		"web_push_enabled":             strconv.FormatBool(s.WebPushEnabled),
		"web_push_vapid_public_key":    s.WebPushVAPIDPublicKey,
		"web_push_vapid_private_key":   s.WebPushVAPIDPrivateKey,
		"web_push_subject":             s.WebPushSubject,
		"fcm_enabled":                  strconv.FormatBool(s.FCMEnabled),
		"fcm_project_id":               s.FCMProjectID,
		"fcm_service_account_json":     s.FCMServiceAccountJSON,
		"fcm_android_channel_id":       s.FCMAndroidChannelID,
		"smtp_enabled":                 strconv.FormatBool(s.SMTPEnabled),
		"smtp_host":                    s.SMTPHost,
		"smtp_port":                    strconv.Itoa(s.SMTPPort),
		"smtp_security":                s.SMTPSecurity,
		"smtp_username":                s.SMTPUsername,
		"smtp_password":                s.SMTPPassword,
		"smtp_from_email":              s.SMTPFromEmail,
		"smtp_from_name":               s.SMTPFromName,
		"public_url":                   s.PublicURL,
	})
}

// AutheliaAlert CRUD

func (db *DB) AddAutheliaAlert(a *AutheliaAlert) error {
	_, err := db.rawDB.Exec(
		"INSERT INTO authelia_alerts (cname, message, severity, status, authelia_instance_id, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		a.CNAME, a.Message, a.Severity, "open", a.AutheliaInstanceID, a.CreatedAt,
	)
	return err
}

func (db *DB) GetAutheliaAlerts(instanceID int64) ([]AutheliaAlert, error) {
	var rows *sql.Rows
	var err error
	if instanceID > 0 {
		rows, err = db.rawDB.Query(
			"SELECT id, cname, message, severity, status, authelia_instance_id, created_at FROM authelia_alerts WHERE authelia_instance_id = ? ORDER BY id DESC",
			instanceID,
		)
	} else {
		rows, err = db.rawDB.Query(
			"SELECT id, cname, message, severity, status, authelia_instance_id, created_at FROM authelia_alerts ORDER BY id DESC",
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var alerts []AutheliaAlert
	for rows.Next() {
		var a AutheliaAlert
		if err := rows.Scan(&a.ID, &a.CNAME, &a.Message, &a.Severity, &a.Status, &a.AutheliaInstanceID, &a.CreatedAt); err != nil {
			return nil, err
		}
		alerts = append(alerts, a)
	}
	return alerts, rows.Err()
}

func (db *DB) GetOpenAutheliaAlerts(instanceID int64) ([]AutheliaAlert, error) {
	var rows *sql.Rows
	var err error
	if instanceID > 0 {
		rows, err = db.rawDB.Query(
			"SELECT id, cname, message, severity, status, authelia_instance_id, created_at FROM authelia_alerts WHERE status = 'open' AND authelia_instance_id = ? ORDER BY id DESC",
			instanceID,
		)
	} else {
		rows, err = db.rawDB.Query(
			"SELECT id, cname, message, severity, status, authelia_instance_id, created_at FROM authelia_alerts WHERE status = 'open' ORDER BY id DESC",
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var alerts []AutheliaAlert
	for rows.Next() {
		var a AutheliaAlert
		if err := rows.Scan(&a.ID, &a.CNAME, &a.Message, &a.Severity, &a.Status, &a.AutheliaInstanceID, &a.CreatedAt); err != nil {
			return nil, err
		}
		alerts = append(alerts, a)
	}
	return alerts, rows.Err()
}

func (db *DB) ResolveAutheliaAlert(id int64) error {
	_, err := db.rawDB.Exec("UPDATE authelia_alerts SET status = 'resolved' WHERE id = ?", id)
	return err
}

// TempAccess CRUD

const tempAccessColumns = "id, ip, reason, authelia_instance_id, expires_at, created_at, status, applied"

func scanTempAccess(scanner interface{ Scan(...any) error }) (TempAccess, error) {
	var t TempAccess
	var applied int
	err := scanner.Scan(&t.ID, &t.IP, &t.Reason, &t.AutheliaInstanceID, &t.ExpiresAt, &t.CreatedAt, &t.Status, &applied)
	t.Applied = applied != 0
	return t, err
}

func (db *DB) AddTempAccess(t *TempAccess) error {
	res, err := db.rawDB.Exec(
		"INSERT INTO temp_access (ip, reason, authelia_instance_id, expires_at, created_at, status, applied) VALUES (?, ?, ?, ?, ?, ?, ?)",
		t.IP, t.Reason, t.AutheliaInstanceID, t.ExpiresAt, t.CreatedAt, "active", boolInt(t.Applied),
	)
	if err != nil {
		return err
	}
	if id, err := res.LastInsertId(); err == nil {
		t.ID = id
	}
	return nil
}

func (db *DB) GetTempAccessRules(instanceID int64) ([]TempAccess, error) {
	var rows *sql.Rows
	var err error
	if instanceID > 0 {
		rows, err = db.rawDB.Query(
			"SELECT "+tempAccessColumns+" FROM temp_access WHERE authelia_instance_id = ? ORDER BY id DESC",
			instanceID,
		)
	} else {
		rows, err = db.rawDB.Query(
			"SELECT " + tempAccessColumns + " FROM temp_access ORDER BY id DESC",
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var rules []TempAccess
	for rows.Next() {
		t, err := scanTempAccess(rows)
		if err != nil {
			return nil, err
		}
		rules = append(rules, t)
	}
	return rules, rows.Err()
}

func (db *DB) GetTempAccessRule(id int64) (*TempAccess, error) {
	t, err := scanTempAccess(db.rawDB.QueryRow("SELECT "+tempAccessColumns+" FROM temp_access WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (db *DB) GetActiveTempAccess(instanceID int64) ([]TempAccess, error) {
	var rows *sql.Rows
	var err error
	if instanceID > 0 {
		rows, err = db.rawDB.Query(
			"SELECT "+tempAccessColumns+" FROM temp_access WHERE status = 'active' AND authelia_instance_id = ? ORDER BY id DESC",
			instanceID,
		)
	} else {
		rows, err = db.rawDB.Query(
			"SELECT " + tempAccessColumns + " FROM temp_access WHERE status = 'active' ORDER BY id DESC",
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var rules []TempAccess
	for rows.Next() {
		t, err := scanTempAccess(rows)
		if err != nil {
			return nil, err
		}
		rules = append(rules, t)
	}
	return rules, rows.Err()
}

// CountActiveTempAccessForIP counts active rules for an IP on an instance,
// optionally excluding one rule id. Used before removing a whitelist entry.
func (db *DB) CountActiveTempAccessForIP(instanceID int64, ip string, excludeID int64) (int, error) {
	var n int
	err := db.rawDB.QueryRow(
		"SELECT COUNT(*) FROM temp_access WHERE status = 'active' AND authelia_instance_id = ? AND ip = ? AND id != ?",
		instanceID, ip, excludeID,
	).Scan(&n)
	return n, err
}

// CountActiveAppliedTempAccessForIP counts active temp rules that own the
// config entry for this IP. Used to share ownership across overlapping rules
// without claiming ownership of a pre-existing permanent allowlist entry.
func (db *DB) CountActiveAppliedTempAccessForIP(instanceID int64, ip string, excludeID int64) (int, error) {
	var n int
	err := db.rawDB.QueryRow(
		"SELECT COUNT(*) FROM temp_access WHERE status = 'active' AND applied = 1 AND authelia_instance_id = ? AND ip = ? AND id != ?",
		instanceID, ip, excludeID,
	).Scan(&n)
	return n, err
}

func (db *DB) MarkTempAccessApplied(id int64, applied bool) error {
	_, err := db.rawDB.Exec("UPDATE temp_access SET applied = ? WHERE id = ?", boolInt(applied), id)
	return err
}

func (db *DB) RevokeTempAccess(id int64) error {
	_, err := db.rawDB.Exec("UPDATE temp_access SET status = 'revoked' WHERE id = ?", id)
	return err
}

func (db *DB) CleanupExpiredTempAccess() error {
	now := time.Now()
	_, err := db.rawDB.Exec("UPDATE temp_access SET status = 'expired' WHERE status = 'active' AND expires_at <= ?", now)
	return err
}

// --- Push notification store ---

// GetPushPreferences returns the user's push preferences. A user without a
// stored row gets all-true defaults so behavior is opt-out per user.
func (db *DB) GetPushPreferences(userID int64) (PushPreferences, error) {
	p := PushPreferences{UserID: userID, Enabled: true, WebPush: true, FCM: true, NewItem: true}
	var enabled, webPush, fcm, newItem int
	var updated time.Time
	err := db.rawDB.QueryRow(
		`SELECT enabled, web_push, fcm, new_item, updated_at FROM push_preferences WHERE user_id = ?`,
		userID,
	).Scan(&enabled, &webPush, &fcm, &newItem, &updated)
	if err == sql.ErrNoRows {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.Enabled = enabled != 0
	p.WebPush = webPush != 0
	p.FCM = fcm != 0
	p.NewItem = newItem != 0
	p.UpdatedAt = updated
	return p, nil
}

// SavePushPreferences upserts a user's push preferences.
func (db *DB) SavePushPreferences(p PushPreferences) error {
	now := time.Now()
	_, err := db.rawDB.Exec(
		`INSERT INTO push_preferences (user_id, enabled, web_push, fcm, new_item, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(user_id) DO UPDATE SET
		   enabled=excluded.enabled, web_push=excluded.web_push, fcm=excluded.fcm,
		   new_item=excluded.new_item, updated_at=excluded.updated_at`,
		p.UserID, boolInt(p.Enabled), boolInt(p.WebPush), boolInt(p.FCM), boolInt(p.NewItem), now,
	)
	return err
}

// UpsertPushSubscription inserts or refreshes a Web Push subscription. The
// endpoint is globally unique; a repeat registration moves it to the current
// user and updates its keys.
func (db *DB) UpsertPushSubscription(s *PushSubscription) (int64, error) {
	now := time.Now()
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	_, err := db.rawDB.Exec(
		`INSERT INTO push_subscriptions (user_id, endpoint, p256dh, auth, user_agent, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(endpoint) DO UPDATE SET
		   user_id=excluded.user_id, p256dh=excluded.p256dh, auth=excluded.auth,
		   user_agent=excluded.user_agent`,
		s.UserID, s.Endpoint, s.P256DH, s.Auth, s.UserAgent, s.CreatedAt,
	)
	if err != nil {
		return 0, err
	}
	var id int64
	if err := db.rawDB.QueryRow(`SELECT id FROM push_subscriptions WHERE endpoint = ?`, s.Endpoint).Scan(&id); err != nil {
		return 0, err
	}
	s.ID = id
	return id, nil
}

func scanPushSubscription(scanner interface{ Scan(...any) error }) (PushSubscription, error) {
	var s PushSubscription
	err := scanner.Scan(&s.ID, &s.UserID, &s.Endpoint, &s.P256DH, &s.Auth, &s.UserAgent, &s.CreatedAt)
	return s, err
}

const pushSubscriptionCols = `id, user_id, endpoint, p256dh, auth, user_agent, created_at`

// ListPushSubscriptions returns the Web Push subscriptions for one user.
func (db *DB) ListPushSubscriptions(userID int64) ([]PushSubscription, error) {
	rows, err := db.rawDB.Query(`SELECT `+pushSubscriptionCols+` FROM push_subscriptions WHERE user_id = ? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PushSubscription
	for rows.Next() {
		s, err := scanPushSubscription(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListAllPushSubscriptions returns every Web Push subscription.
func (db *DB) ListAllPushSubscriptions() ([]PushSubscription, error) {
	rows, err := db.rawDB.Query(`SELECT ` + pushSubscriptionCols + ` FROM push_subscriptions ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PushSubscription
	for rows.Next() {
		s, err := scanPushSubscription(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// DeletePushSubscriptionByEndpoint removes one user's subscription by endpoint.
func (db *DB) DeletePushSubscriptionByEndpoint(userID int64, endpoint string) error {
	_, err := db.rawDB.Exec(`DELETE FROM push_subscriptions WHERE user_id = ? AND endpoint = ?`, userID, endpoint)
	return err
}

// DeletePushSubscriptionByID removes a subscription by id (used to prune gone
// endpoints).
func (db *DB) DeletePushSubscriptionByID(id int64) error {
	_, err := db.rawDB.Exec(`DELETE FROM push_subscriptions WHERE id = ?`, id)
	return err
}

// UpsertPushDevice registers or refreshes an FCM token.
func (db *DB) UpsertPushDevice(d *PushDevice) (int64, error) {
	now := time.Now()
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	}
	if d.LastSeen.IsZero() {
		d.LastSeen = now
	}
	_, err := db.rawDB.Exec(
		`INSERT INTO push_devices (user_id, token, platform, device_name, created_at, last_seen)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(token) DO UPDATE SET
		   user_id=excluded.user_id, platform=excluded.platform,
		   device_name=excluded.device_name, last_seen=excluded.last_seen`,
		d.UserID, d.Token, d.Platform, d.DeviceName, d.CreatedAt, d.LastSeen,
	)
	if err != nil {
		return 0, err
	}
	var id int64
	if err := db.rawDB.QueryRow(`SELECT id FROM push_devices WHERE token = ?`, d.Token).Scan(&id); err != nil {
		return 0, err
	}
	d.ID = id
	return id, nil
}

func scanPushDevice(scanner interface{ Scan(...any) error }) (PushDevice, error) {
	var d PushDevice
	err := scanner.Scan(&d.ID, &d.UserID, &d.Token, &d.Platform, &d.DeviceName, &d.CreatedAt, &d.LastSeen)
	return d, err
}

const pushDeviceCols = `id, user_id, token, platform, device_name, created_at, last_seen`

// ListPushDevices returns a user's registered FCM devices.
func (db *DB) ListPushDevices(userID int64) ([]PushDevice, error) {
	rows, err := db.rawDB.Query(`SELECT `+pushDeviceCols+` FROM push_devices WHERE user_id = ? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PushDevice
	for rows.Next() {
		d, err := scanPushDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListAllPushDevices returns every registered FCM device.
func (db *DB) ListAllPushDevices() ([]PushDevice, error) {
	rows, err := db.rawDB.Query(`SELECT ` + pushDeviceCols + ` FROM push_devices ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PushDevice
	for rows.Next() {
		d, err := scanPushDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeletePushDevice removes one user's device by id.
func (db *DB) DeletePushDevice(userID, id int64) error {
	_, err := db.rawDB.Exec(`DELETE FROM push_devices WHERE user_id = ? AND id = ?`, userID, id)
	return err
}

// DeletePushDeviceByToken removes a device by its FCM token (used to prune
// tokens FCM reports as unregistered).
func (db *DB) DeletePushDeviceByToken(token string) error {
	_, err := db.rawDB.Exec(`DELETE FROM push_devices WHERE token = ?`, token)
	return err
}

// TouchPushDevice updates the last-seen timestamp for a token.
func (db *DB) TouchPushDevice(token string) error {
	_, err := db.rawDB.Exec(`UPDATE push_devices SET last_seen = ? WHERE token = ?`, time.Now(), token)
	return err
}
