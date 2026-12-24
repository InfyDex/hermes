package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// defaultDataDir is the base directory for the SQLite database, logs and
// predefined-job scripts. Override with HERMES_DATA_DIR.
const defaultDataDir = "/data"

// dataDirPattern restricts HERMES_DATA_DIR to characters that are safe in
// paths executed via sh -c (no spaces, quotes or shell metacharacters).
var dataDirPattern = regexp.MustCompile(`^[A-Za-z0-9/._-]+$`)

type Config struct {
	Server   ServerConfig
	Auth     AuthConfig
	Session  SessionConfig
	Database DatabaseConfig
	Logs     LogsConfig
	Scripts  ScriptsConfig
	Notify   NotifyConfig
	Fleet    FleetConfig
	Backup   BackupConfig
	Receive  ReceiveConfig
}

// ReceiveConfig configures the server that accepts backups from Fleet
// peers. It only runs when receiving is enabled.
type ReceiveConfig struct {
	// DataDir holds the peers' repositories. Defaults to a
	// "backup-receive" subdirectory of the data directory. Override
	// with HERMES_RECEIVE_DATA_DIR.
	DataDir string
	// Listen is the address peers connect to (HERMES_RECEIVE_LISTEN).
	Listen string
	// TLSCert and TLSKey serve HTTPS; set both or neither
	// (HERMES_RECEIVE_TLS_CERT, HERMES_RECEIVE_TLS_KEY).
	TLSCert string
	TLSKey  string
	// PublicURL is the base URL peers are told to back up to
	// (HERMES_RECEIVE_URL). Empty derives it from HERMES_DOMAIN_URL's
	// host and the listen port.
	PublicURL string
	// CheckCron is when the peers' repositories are checked and pruned
	// (HERMES_RECEIVE_CHECK_CRON, six fields with seconds first).
	CheckCron string
}

type BackupConfig struct {
	Key string
	// StagingDir is the base directory for per-run backup staging
	// directories (database pre-step dumps). Defaults to a
	// "backup-staging" subdirectory of the data directory.
	// Override with HERMES_BACKUP_STAGING_DIR.
	StagingDir string
	// CacheDir is where restic keeps its on-disk cache, so a backup run
	// does not depend on HOME or XDG_CACHE_HOME being set and writable
	// in the server's environment. Defaults to a "backup-cache"
	// subdirectory of the data directory. Override with
	// HERMES_BACKUP_CACHE_DIR.
	CacheDir string
	// RunRetentionDays deletes backup run records and their log files
	// older than this many days. Defaults to 90; 0 keeps them forever.
	// Override with HERMES_BACKUP_RUN_RETENTION_DAYS.
	RunRetentionDays int
}

type FleetConfig struct {
	NodeID string
}

type ServerConfig struct {
	Port       int
	DomainURL  string
	ServerName string
	TrustProxy bool
}

type NotifyConfig struct {
	DiscordWebhookURL string
	SMTPHost          string
	SMTPPort          int
	SMTPUser          string
	SMTPPass          string
	SMTPFrom          string
}

type AuthConfig struct {
	Username string
	Password string
}

type SessionConfig struct {
	Secret        string
	TTL           time.Duration
	RememberTTL   time.Duration
	SecureCookies bool
}

type DatabaseConfig struct {
	Path string
}

type LogsConfig struct {
	Directory string
	// RetentionDays deletes execution log files older than this many
	// days. 0 (the default) keeps logs forever.
	RetentionDays int
}

type ScriptsConfig struct {
	Directory string
}

func DefaultConfig() *Config {
	return newConfig(defaultDataDir)
}

func newConfig(dataDir string) *Config {
	return &Config{
		Server:   ServerConfig{Port: 4376},
		Auth:     AuthConfig{Username: "admin", Password: "admin"},
		Session:  SessionConfig{TTL: 24 * time.Hour, RememberTTL: 720 * time.Hour},
		Database: DatabaseConfig{Path: filepath.Join(dataDir, "jobs.db")},
		Logs:     LogsConfig{Directory: filepath.Join(dataDir, "logs")},
		Scripts:  ScriptsConfig{Directory: filepath.Join(dataDir, "scripts")},
		Backup: BackupConfig{
			StagingDir:       filepath.Join(dataDir, "backup-staging"),
			CacheDir:         filepath.Join(dataDir, "backup-cache"),
			RunRetentionDays: 90,
		},
		Receive: ReceiveConfig{DataDir: filepath.Join(dataDir, "backup-receive"), Listen: ":8000", CheckCron: "0 0 3 * * 0"},
	}
}

func Load() (*Config, error) {
	cfg := DefaultConfig()

	if envDataDir := os.Getenv("HERMES_DATA_DIR"); envDataDir != "" {
		absDataDir, err := filepath.Abs(envDataDir)
		if err != nil {
			return nil, fmt.Errorf("HERMES_DATA_DIR: %w", err)
		}
		if !dataDirPattern.MatchString(absDataDir) {
			return nil, fmt.Errorf("HERMES_DATA_DIR must be an absolute path without spaces or special characters")
		}
		cfg.Database.Path = filepath.Join(absDataDir, "jobs.db")
		cfg.Logs.Directory = filepath.Join(absDataDir, "logs")
		cfg.Scripts.Directory = filepath.Join(absDataDir, "scripts")
		cfg.Backup.StagingDir = filepath.Join(absDataDir, "backup-staging")
		cfg.Backup.CacheDir = filepath.Join(absDataDir, "backup-cache")
		cfg.Receive.DataDir = filepath.Join(absDataDir, "backup-receive")
	}

	if envPort := os.Getenv("HERMES_PORT"); envPort != "" {
		if port, err := strconv.Atoi(envPort); err == nil {
			cfg.Server.Port = port
		}
	}

	if envUser := os.Getenv("HERMES_USERNAME"); envUser != "" {
		cfg.Auth.Username = envUser
	}
	if envPass := os.Getenv("HERMES_PASSWORD"); envPass != "" {
		cfg.Auth.Password = envPass
	}
	if envSecret := os.Getenv("HERMES_SESSION_SECRET"); envSecret != "" {
		cfg.Session.Secret = envSecret
	}
	if envTTL := os.Getenv("HERMES_SESSION_TTL"); envTTL != "" {
		if d, err := time.ParseDuration(envTTL); err == nil {
			cfg.Session.TTL = d
		}
	}
	if envRememberTTL := os.Getenv("HERMES_SESSION_REMEMBER_TTL"); envRememberTTL != "" {
		if d, err := time.ParseDuration(envRememberTTL); err == nil {
			cfg.Session.RememberTTL = d
		}
	}
	if os.Getenv("HERMES_SECURE_COOKIES") == "true" {
		cfg.Session.SecureCookies = true
	}
	if os.Getenv("HERMES_TRUST_PROXY") == "true" {
		cfg.Server.TrustProxy = true
	}
	if len(cfg.Session.Secret) < 32 {
		return nil, fmt.Errorf("HERMES_SESSION_SECRET is required and must be at least 32 bytes")
	}
	// HERMES_BACKUP_KEY is optional: unset means backups are disabled.
	if envBackupKey := os.Getenv("HERMES_BACKUP_KEY"); envBackupKey != "" {
		if len(envBackupKey) < 32 {
			return nil, fmt.Errorf("HERMES_BACKUP_KEY must be at least 32 bytes")
		}
		cfg.Backup.Key = envBackupKey
	}
	// HERMES_BACKUP_STAGING_DIR is optional: the base directory for
	// per-run backup staging directories. It must be absolute.
	if envStaging := os.Getenv("HERMES_BACKUP_STAGING_DIR"); envStaging != "" {
		if !filepath.IsAbs(envStaging) {
			return nil, fmt.Errorf("HERMES_BACKUP_STAGING_DIR must be an absolute path")
		}
		cfg.Backup.StagingDir = filepath.Clean(envStaging)
	}
	// HERMES_BACKUP_CACHE_DIR is optional: where restic keeps its
	// on-disk cache. It must be absolute.
	if envCache := os.Getenv("HERMES_BACKUP_CACHE_DIR"); envCache != "" {
		if !filepath.IsAbs(envCache) {
			return nil, fmt.Errorf("HERMES_BACKUP_CACHE_DIR must be an absolute path")
		}
		cfg.Backup.CacheDir = filepath.Clean(envCache)
	}
	// The HERMES_RECEIVE_* settings are optional; see ReceiveConfig.
	if envReceiveDir := os.Getenv("HERMES_RECEIVE_DATA_DIR"); envReceiveDir != "" {
		if !filepath.IsAbs(envReceiveDir) {
			return nil, fmt.Errorf("HERMES_RECEIVE_DATA_DIR must be an absolute path")
		}
		cfg.Receive.DataDir = filepath.Clean(envReceiveDir)
	}
	if envListen := os.Getenv("HERMES_RECEIVE_LISTEN"); envListen != "" {
		cfg.Receive.Listen = envListen
	}
	if v := strings.TrimRight(os.Getenv("HERMES_RECEIVE_URL"), "/"); v != "" {
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			// The value is not echoed: it may carry credentials.
			return nil, fmt.Errorf("HERMES_RECEIVE_URL must be an http(s) URL without credentials, query or fragment")
		}
		cfg.Receive.PublicURL = v
	}
	if v := os.Getenv("HERMES_RECEIVE_CHECK_CRON"); v != "" {
		cfg.Receive.CheckCron = v
	}
	cfg.Receive.TLSCert = os.Getenv("HERMES_RECEIVE_TLS_CERT")
	cfg.Receive.TLSKey = os.Getenv("HERMES_RECEIVE_TLS_KEY")
	if (cfg.Receive.TLSCert == "") != (cfg.Receive.TLSKey == "") {
		return nil, fmt.Errorf("HERMES_RECEIVE_TLS_CERT and HERMES_RECEIVE_TLS_KEY must be set together")
	}
	// HERMES_BACKUP_RUN_RETENTION_DAYS is optional; unset keeps the
	// default of 90 days. 0 keeps run records and logs forever;
	// negative and non-numeric values are rejected.
	if envRunRetention := os.Getenv("HERMES_BACKUP_RUN_RETENTION_DAYS"); envRunRetention != "" {
		days, err := strconv.Atoi(envRunRetention)
		if err != nil {
			return nil, fmt.Errorf("HERMES_BACKUP_RUN_RETENTION_DAYS must be a whole number of days: %w", err)
		}
		if days < 0 {
			return nil, fmt.Errorf("HERMES_BACKUP_RUN_RETENTION_DAYS must not be negative")
		}
		cfg.Backup.RunRetentionDays = days
	}
	if envDomain := os.Getenv("HERMES_DOMAIN_URL"); envDomain != "" {
		cfg.Server.DomainURL = envDomain
	}
	if envServerName := os.Getenv("HERMES_SERVER_NAME"); envServerName != "" {
		cfg.Server.ServerName = envServerName
	}
	if envNodeID := os.Getenv("HERMES_NODE_ID"); envNodeID != "" {
		cfg.Fleet.NodeID = envNodeID
	}
	if envDiscord := os.Getenv("HERMES_DISCORD_WEBHOOK_URL"); envDiscord != "" {
		cfg.Notify.DiscordWebhookURL = envDiscord
	}
	if envSMTPHost := os.Getenv("HERMES_SMTP_HOST"); envSMTPHost != "" {
		cfg.Notify.SMTPHost = envSMTPHost
	}
	if envSMTPPort := os.Getenv("HERMES_SMTP_PORT"); envSMTPPort != "" {
		if port, err := strconv.Atoi(envSMTPPort); err == nil {
			cfg.Notify.SMTPPort = port
		}
	}
	if envSMTPUser := os.Getenv("HERMES_SMTP_USER"); envSMTPUser != "" {
		cfg.Notify.SMTPUser = envSMTPUser
	}
	if envSMTPPass := os.Getenv("HERMES_SMTP_PASS"); envSMTPPass != "" {
		cfg.Notify.SMTPPass = envSMTPPass
	}
	if envSMTPFrom := os.Getenv("HERMES_SMTP_FROM"); envSMTPFrom != "" {
		cfg.Notify.SMTPFrom = envSMTPFrom
	}
	// HERMES_LOG_RETENTION_DAYS is optional; unset or 0 keeps logs
	// forever. Negative and non-numeric values are rejected.
	if envRetention := os.Getenv("HERMES_LOG_RETENTION_DAYS"); envRetention != "" {
		days, err := strconv.Atoi(envRetention)
		if err != nil {
			return nil, fmt.Errorf("HERMES_LOG_RETENTION_DAYS must be a whole number of days: %w", err)
		}
		if days < 0 {
			return nil, fmt.Errorf("HERMES_LOG_RETENTION_DAYS must not be negative")
		}
		cfg.Logs.RetentionDays = days
	}
	return cfg, nil
}
