package database

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func (db *DB) migrateBackupReceive() error {
	_, err := db.conn.Exec(`
	CREATE TABLE IF NOT EXISTS receive_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		enabled INTEGER NOT NULL DEFAULT 0,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS receive_repos (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		peer_id INTEGER NOT NULL UNIQUE,
		username TEXT NOT NULL COLLATE NOCASE UNIQUE,
		repo_name TEXT NOT NULL,
		quota_bytes INTEGER NOT NULL DEFAULT 0,
		sealed_rest_password TEXT NOT NULL,
		sealed_repo_password TEXT NOT NULL DEFAULT '',
		secret_fingerprint TEXT NOT NULL DEFAULT '',
		keep_last INTEGER NOT NULL DEFAULT 0,
		keep_daily INTEGER NOT NULL DEFAULT 0,
		keep_weekly INTEGER NOT NULL DEFAULT 0,
		keep_monthly INTEGER NOT NULL DEFAULT 0,
		keep_yearly INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS receive_checks (
		repo_id INTEGER PRIMARY KEY,
		peer_id INTEGER NOT NULL,
		status TEXT NOT NULL,
		message TEXT NOT NULL DEFAULT '',
		checked_at DATETIME NOT NULL,
		last_ok_at DATETIME,
		pruned_at DATETIME,
		integrity_only INTEGER NOT NULL DEFAULT 0
	);
	`)
	if err != nil {
		return err
	}
	// Ignore the error: the column already exists except in databases
	// created before it was added.
	db.conn.Exec(`ALTER TABLE receive_repos ADD COLUMN secret_fingerprint TEXT NOT NULL DEFAULT ''`)
	db.conn.Exec(`ALTER TABLE receive_checks ADD COLUMN integrity_only INTEGER NOT NULL DEFAULT 0`) // same
	return nil
}

// GetReceiveSettings returns the receive settings; a node that never
// saved any has receiving disabled.
func (db *DB) GetReceiveSettings() (models.ReceiveSettings, error) {
	var s models.ReceiveSettings
	err := db.conn.QueryRow(`SELECT enabled, updated_at FROM receive_settings WHERE id = 1`).
		Scan(&s.Enabled, &s.UpdatedAt)
	if err == sql.ErrNoRows {
		return models.ReceiveSettings{}, nil
	}
	return s, err
}

// SetReceiveEnabled turns receiving backups from peers on or off.
func (db *DB) SetReceiveEnabled(enabled bool) error {
	_, err := db.conn.Exec(`
		INSERT INTO receive_settings (id, enabled, updated_at) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled, updated_at = excluded.updated_at`,
		enabled, time.Now().UTC())
	return err
}

const receiveRepoColumns = `id, peer_id, username, repo_name, quota_bytes,
	sealed_rest_password, sealed_repo_password,
	keep_last, keep_daily, keep_weekly, keep_monthly, keep_yearly, created_at, updated_at, secret_fingerprint`

func scanReceiveRepo(s interface{ Scan(...interface{}) error }) (models.ReceiveRepo, error) {
	var r models.ReceiveRepo
	err := s.Scan(&r.ID, &r.PeerID, &r.Username, &r.RepoName, &r.QuotaBytes,
		&r.SealedRestPassword, &r.SealedRepoPassword,
		&r.Retention.KeepLast, &r.Retention.KeepDaily, &r.Retention.KeepWeekly,
		&r.Retention.KeepMonthly, &r.Retention.KeepYearly, &r.CreatedAt, &r.UpdatedAt,
		&r.SecretFingerprint)
	return r, err
}

// ListReceiveRepos returns the receive repositories of existing peers
// by user name. A repository whose peer is gone is never listed, so it
// is never served.
func (db *DB) ListReceiveRepos() ([]models.ReceiveRepo, error) {
	rows, err := db.conn.Query(`SELECT ` + receiveRepoColumns + ` FROM receive_repos
		WHERE peer_id IN (SELECT id FROM peers) ORDER BY username ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.ReceiveRepo
	for rows.Next() {
		r, err := scanReceiveRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReceiveFingerprint is what ReceiveRepo.SecretFingerprint holds: it
// binds the repository password to a pair key.
func ReceiveFingerprint(pairKey string) string {
	sum := sha256.Sum256([]byte("hermes-receive-pair\x00" + pairKey))
	return hex.EncodeToString(sum[:])
}

// ListServedReceiveRepos returns the repositories whose password was
// issued under their peer's current pair key. Securing a pair again thus
// shuts the old password out until the peer is given a new one.
func (db *DB) ListServedReceiveRepos() ([]models.ReceiveRepo, error) {
	all, err := db.ListReceiveRepos()
	if err != nil {
		return nil, err
	}
	var out []models.ReceiveRepo
	for _, r := range all {
		peer, err := db.GetPeer(r.PeerID)
		if err != nil {
			return nil, err
		}
		if peer != nil && peer.PairKey != "" && r.SecretFingerprint == ReceiveFingerprint(peer.PairKey) {
			out = append(out, r)
		}
	}
	return out, nil
}

// GetReceiveRepo returns the repository with the id, or nil.
func (db *DB) GetReceiveRepo(id int64) (*models.ReceiveRepo, error) {
	return db.getReceiveRepo(`id = ?`, id)
}

// GetReceiveRepoByPeer returns the peer's repository, or nil.
func (db *DB) GetReceiveRepoByPeer(peerID int64) (*models.ReceiveRepo, error) {
	return db.getReceiveRepo(`peer_id = ?`, peerID)
}

func (db *DB) getReceiveRepo(where string, arg int64) (*models.ReceiveRepo, error) {
	r, err := scanReceiveRepo(db.conn.QueryRow(
		`SELECT `+receiveRepoColumns+` FROM receive_repos WHERE `+where, arg))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// CreateReceiveRepo stores a repository for an existing peer. Each
// peer has at most one, and user names are unique ignoring case; a
// collision yields ErrDuplicateName.
func (db *DB) CreateReceiveRepo(r *models.ReceiveRepo) error {
	if err := r.Validate(); err != nil {
		return err
	}
	peer, err := db.GetPeer(r.PeerID)
	if err != nil {
		return err
	}
	if peer == nil {
		return fmt.Errorf("%w: %d", ErrPeerNotFound, r.PeerID)
	}
	now := time.Now().UTC()
	result, err := db.conn.Exec(`
		INSERT INTO receive_repos (peer_id, username, repo_name, quota_bytes,
			sealed_rest_password, sealed_repo_password,
			keep_last, keep_daily, keep_weekly, keep_monthly, keep_yearly, created_at, updated_at, secret_fingerprint)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.PeerID, r.Username, r.RepoName, r.QuotaBytes, r.SealedRestPassword, r.SealedRepoPassword,
		r.Retention.KeepLast, r.Retention.KeepDaily, r.Retention.KeepWeekly,
		r.Retention.KeepMonthly, r.Retention.KeepYearly, now, now, r.SecretFingerprint)
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: peer %d or user %q already has a receive repository",
			ErrDuplicateName, r.PeerID, r.Username)
	}
	if err != nil {
		return err
	}
	r.CreatedAt, r.UpdatedAt = now, now
	r.ID, err = result.LastInsertId()
	return err
}

// UpdateReceiveRepo replaces the quota, passwords, pair-key fingerprint
// and retention of a repository. The peer, user name and repository name are fixed, since
// they locate the stored data. An empty SealedRepoPassword withdraws
// the shared repository password.
func (db *DB) UpdateReceiveRepo(r *models.ReceiveRepo) error {
	if err := r.Validate(); err != nil {
		return err
	}
	now := time.Now().UTC()
	result, err := db.conn.Exec(`
		UPDATE receive_repos SET quota_bytes=?, sealed_rest_password=?, sealed_repo_password=?,
			keep_last=?, keep_daily=?, keep_weekly=?, keep_monthly=?, keep_yearly=?, updated_at=?, secret_fingerprint=?
		WHERE id=? AND peer_id=? AND username=? COLLATE BINARY AND repo_name=?`,
		r.QuotaBytes, r.SealedRestPassword, r.SealedRepoPassword,
		r.Retention.KeepLast, r.Retention.KeepDaily, r.Retention.KeepWeekly,
		r.Retention.KeepMonthly, r.Retention.KeepYearly, now, r.SecretFingerprint,
		r.ID, r.PeerID, r.Username, r.RepoName)
	if err != nil {
		return err
	}
	if err := requireReceiveRow(result, r.ID); err != nil {
		return err
	}
	r.UpdatedAt = now
	return nil
}

// UpdateReceiveRepoLimits replaces only the quota and retention, so
// that an edit by the admin never undoes a password the peer changed or
// withdrew meanwhile.
func (db *DB) UpdateReceiveRepoLimits(id, quotaBytes int64, k models.BackupRetention) error {
	if quotaBytes < 0 || k.KeepLast < 0 || k.KeepDaily < 0 || k.KeepWeekly < 0 || k.KeepMonthly < 0 || k.KeepYearly < 0 {
		return fmt.Errorf("%w: quota and retention must not be negative", models.ErrInvalidReceiveRepo)
	}
	result, err := db.conn.Exec(`
		UPDATE receive_repos SET quota_bytes=?,
			keep_last=?, keep_daily=?, keep_weekly=?, keep_monthly=?, keep_yearly=?, updated_at=?
		WHERE id=?`,
		quotaBytes, k.KeepLast, k.KeepDaily, k.KeepWeekly, k.KeepMonthly, k.KeepYearly, time.Now().UTC(), id)
	if err != nil {
		return err
	}
	return requireReceiveRow(result, id)
}

// DeleteReceiveRepo forgets a repository and its credentials. The data
// on disk is left alone.
func (db *DB) DeleteReceiveRepo(id int64) error {
	result, err := db.conn.Exec(`DELETE FROM receive_repos WHERE id = ?`, id)
	if err != nil {
		return err
	}
	return requireReceiveRow(result, id)
}

func requireReceiveRow(result sql.Result, id int64) error {
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %d", ErrReceiveRepoNotFound, id)
	}
	return nil
}

// SaveReceiveCheck replaces the latest check of a repository.
func (db *DB) SaveReceiveCheck(c models.ReceiveCheck) error {
	optional := func(t time.Time) sql.NullTime { return sql.NullTime{Time: t.UTC(), Valid: !t.IsZero()} }
	_, err := db.conn.Exec(`
		INSERT OR REPLACE INTO receive_checks
			(repo_id, peer_id, status, message, checked_at, last_ok_at, pruned_at, integrity_only)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		c.RepoID, c.PeerID, c.Status, c.Message, c.CheckedAt.UTC(),
		optional(c.LastOKAt), optional(c.PrunedAt), c.IntegrityOnly)
	return err
}

// GetReceiveCheck returns the latest check of a repository, or nil.
func (db *DB) GetReceiveCheck(repoID int64) (*models.ReceiveCheck, error) {
	var c models.ReceiveCheck
	var lastOK, pruned sql.NullTime
	err := db.conn.QueryRow(`
		SELECT repo_id, peer_id, status, message, checked_at, last_ok_at, pruned_at, integrity_only
		FROM receive_checks WHERE repo_id = ?`, repoID).
		Scan(&c.RepoID, &c.PeerID, &c.Status, &c.Message, &c.CheckedAt, &lastOK, &pruned, &c.IntegrityOnly)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.LastOKAt, c.PrunedAt = lastOK.Time, pruned.Time
	return &c, nil
}
