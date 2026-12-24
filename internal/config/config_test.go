package config_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/config"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func TestDefaultConfig(t *testing.T) {
	cfg := config.DefaultConfig()
	if cfg.Server.Port != 4376 {
		t.Fatalf("port = %d", cfg.Server.Port)
	}
	if cfg.Auth.Username != "admin" {
		t.Fatalf("username = %q", cfg.Auth.Username)
	}
	if cfg.Session.TTL != 24*time.Hour {
		t.Fatalf("session TTL = %v", cfg.Session.TTL)
	}
}

func TestLoadRequiresSessionSecret(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	os.Unsetenv("HERMES_SESSION_SECRET")

	if _, err := config.Load(); err == nil {
		t.Fatal("expected error without session secret")
	}
}

func TestLoadWithEnvOverrides(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()

	os.Setenv("HERMES_PORT", "8080")
	os.Setenv("HERMES_USERNAME", "user1")
	os.Setenv("HERMES_PASSWORD", "pass1")
	os.Setenv("HERMES_DOMAIN_URL", "https://hermes.example")
	os.Setenv("HERMES_SERVER_NAME", "prod")
	os.Setenv("HERMES_NODE_ID", "node-1")
	os.Setenv("HERMES_SESSION_TTL", "2h")
	os.Setenv("HERMES_SESSION_REMEMBER_TTL", "48h")
	os.Setenv("HERMES_SECURE_COOKIES", "true")
	os.Setenv("HERMES_TRUST_PROXY", "true")
	os.Setenv("HERMES_DISCORD_WEBHOOK_URL", "https://discord.example/hook")
	os.Setenv("HERMES_SMTP_HOST", "smtp.example")
	os.Setenv("HERMES_SMTP_PORT", "465")
	os.Setenv("HERMES_SMTP_USER", "mail@example")
	os.Setenv("HERMES_SMTP_PASS", "smtp-pass")
	os.Setenv("HERMES_SMTP_FROM", "from@example")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Port != 8080 {
		t.Fatalf("port = %d", cfg.Server.Port)
	}
	if cfg.Auth.Username != "user1" || cfg.Auth.Password != "pass1" {
		t.Fatalf("auth = %+v", cfg.Auth)
	}
	if cfg.Session.TTL != 2*time.Hour {
		t.Fatalf("TTL = %v", cfg.Session.TTL)
	}
	if !cfg.Session.SecureCookies || !cfg.Server.TrustProxy {
		t.Fatal("expected secure cookies and trust proxy")
	}
	if cfg.Notify.DiscordWebhookURL == "" || cfg.Notify.SMTPHost == "" {
		t.Fatalf("notify = %+v", cfg.Notify)
	}
	if cfg.Fleet.NodeID != "node-1" {
		t.Fatalf("fleet node id = %q", cfg.Fleet.NodeID)
	}
}

func TestLoadIgnoresInvalidPort(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	os.Setenv("HERMES_PORT", "not-a-number")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Port != 4376 {
		t.Fatalf("port = %d", cfg.Server.Port)
	}
}

func TestLoadDefaultDataDir(t *testing.T) {
	t.Setenv("HERMES_SESSION_SECRET", testutil.SessionSecret)
	if prev, ok := os.LookupEnv("HERMES_DATA_DIR"); ok {
		t.Cleanup(func() { os.Setenv("HERMES_DATA_DIR", prev) })
		os.Unsetenv("HERMES_DATA_DIR")
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Database.Path != "/data/jobs.db" {
		t.Fatalf("Database.Path = %q, want /data/jobs.db", cfg.Database.Path)
	}
	if cfg.Logs.Directory != "/data/logs" {
		t.Fatalf("Logs.Directory = %q, want /data/logs", cfg.Logs.Directory)
	}
	if cfg.Scripts.Directory != "/data/scripts" {
		t.Fatalf("Scripts.Directory = %q, want /data/scripts", cfg.Scripts.Directory)
	}
}

func TestLoadDataDirOverride(t *testing.T) {
	t.Setenv("HERMES_SESSION_SECRET", testutil.SessionSecret)
	dataDir := t.TempDir()
	t.Setenv("HERMES_DATA_DIR", dataDir)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := filepath.Join(dataDir, "jobs.db"); cfg.Database.Path != want {
		t.Fatalf("Database.Path = %q, want %q", cfg.Database.Path, want)
	}
	if want := filepath.Join(dataDir, "logs"); cfg.Logs.Directory != want {
		t.Fatalf("Logs.Directory = %q, want %q", cfg.Logs.Directory, want)
	}
	if want := filepath.Join(dataDir, "scripts"); cfg.Scripts.Directory != want {
		t.Fatalf("Scripts.Directory = %q, want %q", cfg.Scripts.Directory, want)
	}
}

func TestLoadDataDirRelativeBecomesAbsolute(t *testing.T) {
	t.Setenv("HERMES_SESSION_SECRET", testutil.SessionSecret)
	tmp := t.TempDir()
	prevWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(prevWD) })
	t.Setenv("HERMES_DATA_DIR", "relative-data")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := filepath.Join(tmp, "relative-data")
	if cfg.Database.Path != filepath.Join(want, "jobs.db") {
		t.Fatalf("Database.Path = %q, want %q", cfg.Database.Path, filepath.Join(want, "jobs.db"))
	}
	if cfg.Logs.Directory != filepath.Join(want, "logs") {
		t.Fatalf("Logs.Directory = %q, want %q", cfg.Logs.Directory, filepath.Join(want, "logs"))
	}
	if cfg.Scripts.Directory != filepath.Join(want, "scripts") {
		t.Fatalf("Scripts.Directory = %q, want %q", cfg.Scripts.Directory, filepath.Join(want, "scripts"))
	}
}

func TestLoadDataDirInvalidRejected(t *testing.T) {
	t.Setenv("HERMES_SESSION_SECRET", testutil.SessionSecret)
	dirs := []string{
		filepath.Join(t.TempDir(), "my data"),
		filepath.Join(t.TempDir(), "data;rm"),
	}
	for _, dir := range dirs {
		t.Setenv("HERMES_DATA_DIR", dir)
		if _, err := config.Load(); err == nil {
			t.Fatalf("expected error for HERMES_DATA_DIR %q", dir)
		}
	}
}

func TestLoadBackupKeyUnsetDisablesBackups(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	if prev, ok := os.LookupEnv("HERMES_BACKUP_KEY"); ok {
		t.Cleanup(func() { os.Setenv("HERMES_BACKUP_KEY", prev) })
		os.Unsetenv("HERMES_BACKUP_KEY")
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load with HERMES_BACKUP_KEY unset: %v", err)
	}
	if cfg.Backup.Key != "" {
		t.Fatalf("Backup.Key = %q, want empty (backups disabled)", cfg.Backup.Key)
	}
}

func TestLoadBackupKeyTooShortRejected(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	os.Setenv("HERMES_BACKUP_KEY", "too-short")

	if _, err := config.Load(); err == nil {
		t.Fatal("expected error for HERMES_BACKUP_KEY shorter than 32 bytes")
	}
}

func TestLoadBackupKeyValid(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	key := "backup-key-must-be-at-least-32-bytes-long!"
	os.Setenv("HERMES_BACKUP_KEY", key)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Backup.Key != key {
		t.Fatalf("Backup.Key = %q, want %q", cfg.Backup.Key, key)
	}
}

func TestLoadBackupStagingDirDefault(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	if prev, ok := os.LookupEnv("HERMES_BACKUP_STAGING_DIR"); ok {
		t.Cleanup(func() { os.Setenv("HERMES_BACKUP_STAGING_DIR", prev) })
		os.Unsetenv("HERMES_BACKUP_STAGING_DIR")
	}
	if prev, ok := os.LookupEnv("HERMES_DATA_DIR"); ok {
		t.Cleanup(func() { os.Setenv("HERMES_DATA_DIR", prev) })
		os.Unsetenv("HERMES_DATA_DIR")
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Backup.StagingDir != "/data/backup-staging" {
		t.Fatalf("Backup.StagingDir = %q, want /data/backup-staging", cfg.Backup.StagingDir)
	}
}

func TestLoadBackupStagingDirFollowsDataDir(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	if prev, ok := os.LookupEnv("HERMES_BACKUP_STAGING_DIR"); ok {
		t.Cleanup(func() { os.Setenv("HERMES_BACKUP_STAGING_DIR", prev) })
		os.Unsetenv("HERMES_BACKUP_STAGING_DIR")
	}
	dataDir := t.TempDir()
	t.Setenv("HERMES_DATA_DIR", dataDir)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := filepath.Join(dataDir, "backup-staging"); cfg.Backup.StagingDir != want {
		t.Fatalf("Backup.StagingDir = %q, want %q", cfg.Backup.StagingDir, want)
	}
}

func TestLoadBackupStagingDirOverride(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	staging := filepath.Join(t.TempDir(), "staging")
	t.Setenv("HERMES_BACKUP_STAGING_DIR", staging)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Backup.StagingDir != staging {
		t.Fatalf("Backup.StagingDir = %q, want %q", cfg.Backup.StagingDir, staging)
	}
}

func TestLoadBackupStagingDirRelativeRejected(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	t.Setenv("HERMES_BACKUP_STAGING_DIR", "relative-staging")

	if _, err := config.Load(); err == nil {
		t.Fatal("expected error for relative HERMES_BACKUP_STAGING_DIR")
	}
}

func TestLoadBackupCacheDirDefault(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	if prev, ok := os.LookupEnv("HERMES_BACKUP_CACHE_DIR"); ok {
		t.Cleanup(func() { os.Setenv("HERMES_BACKUP_CACHE_DIR", prev) })
		os.Unsetenv("HERMES_BACKUP_CACHE_DIR")
	}
	if prev, ok := os.LookupEnv("HERMES_DATA_DIR"); ok {
		t.Cleanup(func() { os.Setenv("HERMES_DATA_DIR", prev) })
		os.Unsetenv("HERMES_DATA_DIR")
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Backup.CacheDir != "/data/backup-cache" {
		t.Fatalf("Backup.CacheDir = %q, want /data/backup-cache", cfg.Backup.CacheDir)
	}
}

func TestLoadBackupCacheDirFollowsDataDir(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	if prev, ok := os.LookupEnv("HERMES_BACKUP_CACHE_DIR"); ok {
		t.Cleanup(func() { os.Setenv("HERMES_BACKUP_CACHE_DIR", prev) })
		os.Unsetenv("HERMES_BACKUP_CACHE_DIR")
	}
	dataDir := t.TempDir()
	t.Setenv("HERMES_DATA_DIR", dataDir)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := filepath.Join(dataDir, "backup-cache"); cfg.Backup.CacheDir != want {
		t.Fatalf("Backup.CacheDir = %q, want %q", cfg.Backup.CacheDir, want)
	}
}

func TestLoadBackupCacheDirOverride(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	cache := filepath.Join(t.TempDir(), "restic-cache")
	t.Setenv("HERMES_BACKUP_CACHE_DIR", cache)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Backup.CacheDir != cache {
		t.Fatalf("Backup.CacheDir = %q, want %q", cfg.Backup.CacheDir, cache)
	}
}

func TestLoadBackupCacheDirRelativeRejected(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	t.Setenv("HERMES_BACKUP_CACHE_DIR", "relative-cache")

	if _, err := config.Load(); err == nil {
		t.Fatal("expected error for relative HERMES_BACKUP_CACHE_DIR")
	}
}

func TestLoadLogRetentionDaysDefault(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	if prev, ok := os.LookupEnv("HERMES_LOG_RETENTION_DAYS"); ok {
		t.Cleanup(func() { os.Setenv("HERMES_LOG_RETENTION_DAYS", prev) })
		os.Unsetenv("HERMES_LOG_RETENTION_DAYS")
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Logs.RetentionDays != 0 {
		t.Fatalf("RetentionDays = %d, want 0 (keep forever)", cfg.Logs.RetentionDays)
	}
}

func TestLoadLogRetentionDaysValid(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	t.Cleanup(func() { os.Unsetenv("HERMES_LOG_RETENTION_DAYS") })
	os.Setenv("HERMES_LOG_RETENTION_DAYS", "14")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Logs.RetentionDays != 14 {
		t.Fatalf("RetentionDays = %d, want 14", cfg.Logs.RetentionDays)
	}
}

func TestLoadLogRetentionDaysInvalid(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	t.Cleanup(func() { os.Unsetenv("HERMES_LOG_RETENTION_DAYS") })
	for _, value := range []string{"-1", "abc", "7.5"} {
		os.Setenv("HERMES_LOG_RETENTION_DAYS", value)
		if _, err := config.Load(); err == nil {
			t.Fatalf("expected error for HERMES_LOG_RETENTION_DAYS=%q", value)
		}
	}
}

func TestLoadBackupRunRetentionDaysDefault(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	if prev, ok := os.LookupEnv("HERMES_BACKUP_RUN_RETENTION_DAYS"); ok {
		t.Cleanup(func() { os.Setenv("HERMES_BACKUP_RUN_RETENTION_DAYS", prev) })
		os.Unsetenv("HERMES_BACKUP_RUN_RETENTION_DAYS")
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Backup.RunRetentionDays != 90 {
		t.Fatalf("RunRetentionDays = %d, want 90 (default)", cfg.Backup.RunRetentionDays)
	}
}

func TestLoadBackupRunRetentionDaysValid(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	t.Cleanup(func() { os.Unsetenv("HERMES_BACKUP_RUN_RETENTION_DAYS") })
	for _, tc := range []struct {
		value string
		want  int
	}{{"0", 0}, {"30", 30}} {
		os.Setenv("HERMES_BACKUP_RUN_RETENTION_DAYS", tc.value)
		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load with HERMES_BACKUP_RUN_RETENTION_DAYS=%q: %v", tc.value, err)
		}
		if cfg.Backup.RunRetentionDays != tc.want {
			t.Fatalf("RunRetentionDays = %d, want %d", cfg.Backup.RunRetentionDays, tc.want)
		}
	}
}

func TestLoadBackupRunRetentionDaysInvalid(t *testing.T) {
	cleanup := testutil.SetTestEnv(t)
	defer cleanup()
	t.Cleanup(func() { os.Unsetenv("HERMES_BACKUP_RUN_RETENTION_DAYS") })
	for _, value := range []string{"-1", "abc", "7.5"} {
		os.Setenv("HERMES_BACKUP_RUN_RETENTION_DAYS", value)
		if _, err := config.Load(); err == nil {
			t.Fatalf("expected error for HERMES_BACKUP_RUN_RETENTION_DAYS=%q", value)
		}
	}
}

func TestLoadReceive(t *testing.T) {
	t.Setenv("HERMES_SESSION_SECRET", testutil.SessionSecret)
	dataDir := t.TempDir()
	t.Setenv("HERMES_DATA_DIR", dataDir)
	for _, k := range []string{"DATA_DIR", "LISTEN", "TLS_CERT", "TLS_KEY", "URL", "CHECK_CRON"} {
		t.Setenv("HERMES_RECEIVE_"+k, "")
	}
	cfg, err := config.Load()
	if err != nil || cfg.Receive != (config.ReceiveConfig{DataDir: filepath.Join(dataDir, "backup-receive"), Listen: ":8000", CheckCron: "0 0 3 * * 0"}) {
		t.Fatalf("defaults = %+v, %v", cfg, err)
	}

	t.Setenv("HERMES_RECEIVE_DATA_DIR", "/srv/receive/")
	t.Setenv("HERMES_RECEIVE_LISTEN", "127.0.0.1:9000")
	t.Setenv("HERMES_RECEIVE_TLS_CERT", "c.pem")
	t.Setenv("HERMES_RECEIVE_TLS_KEY", "k.pem")
	t.Setenv("HERMES_RECEIVE_CHECK_CRON", "0 30 1 * * *")
	cfg, err = config.Load()
	want := config.ReceiveConfig{DataDir: "/srv/receive", Listen: "127.0.0.1:9000", TLSCert: "c.pem", TLSKey: "k.pem", CheckCron: "0 30 1 * * *"}
	if err != nil || cfg.Receive != want {
		t.Fatalf("set = %+v, %v", cfg, err)
	}

	t.Setenv("HERMES_RECEIVE_URL", "https://backup.example/r/")
	if cfg, err = config.Load(); err != nil || cfg.Receive.PublicURL != "https://backup.example/r" {
		t.Fatalf("public URL = %+v, %v", cfg, err)
	}
	for _, bad := range []string{"backup.example", "ftp://x", "https://u:p@x", "https://x?a=1", "https://:8000"} {
		t.Setenv("HERMES_RECEIVE_URL", bad)
		if _, err := config.Load(); err == nil {
			t.Errorf("HERMES_RECEIVE_URL=%q accepted", bad)
		}
	}
	t.Setenv("HERMES_RECEIVE_URL", "")

	for name, value := range map[string]string{"HERMES_RECEIVE_DATA_DIR": "relative", "HERMES_RECEIVE_TLS_KEY": ""} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if _, err := config.Load(); err == nil {
				t.Fatalf("%s=%q accepted", name, value)
			}
		})
	}
}
