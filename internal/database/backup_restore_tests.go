package database

import (
	"database/sql"
	"errors"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// migrateBackupRestoreTests creates the table holding the results of
// the restore tests of backup plans.
func (db *DB) migrateBackupRestoreTests() error {
	_, err := db.conn.Exec(`
	CREATE TABLE IF NOT EXISTS backup_restore_tests (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		plan_id INTEGER NOT NULL,
		tested_at DATETIME NOT NULL,
		status TEXT NOT NULL,
		snapshot_id TEXT NOT NULL DEFAULT '',
		files INTEGER NOT NULL DEFAULT 0,
		bytes INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_backup_restore_tests_plan_id ON backup_restore_tests(plan_id);`)
	return err
}

// CreateBackupRestoreTest stores a finished restore test and sets its ID.
func (db *DB) CreateBackupRestoreTest(t *models.BackupRestoreTest) error {
	res, err := db.conn.Exec(`
		INSERT INTO backup_restore_tests (plan_id, tested_at, status, snapshot_id, files, bytes, error)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		t.PlanID, t.TestedAt, t.Status, t.SnapshotID, t.Files, t.Bytes, t.Error)
	if err != nil {
		return err
	}
	t.ID, err = res.LastInsertId()
	return err
}

// LatestBackupRestoreTest returns the newest restore test of a plan, or
// nil when it was never tested.
func (db *DB) LatestBackupRestoreTest(planID int64) (*models.BackupRestoreTest, error) {
	var t models.BackupRestoreTest
	err := db.conn.QueryRow(`
		SELECT id, plan_id, tested_at, status, snapshot_id, files, bytes, error
		FROM backup_restore_tests WHERE plan_id = ? ORDER BY id DESC LIMIT 1`, planID).
		Scan(&t.ID, &t.PlanID, &t.TestedAt, &t.Status, &t.SnapshotID, &t.Files, &t.Bytes, &t.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}
