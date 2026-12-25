package database

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func (db *DB) migrateBackups() error {
	schema := `
	CREATE TABLE IF NOT EXISTS backup_destinations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		type TEXT NOT NULL DEFAULT 'local',
		location TEXT NOT NULL DEFAULT '',
		sealed_password TEXT NOT NULL DEFAULT '',
		sealed_access_key TEXT NOT NULL DEFAULT '',
		sealed_secret_key TEXT NOT NULL DEFAULT '',
		region TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		last_test_at DATETIME,
		last_test_ok INTEGER NOT NULL DEFAULT 0,
		last_test_message TEXT NOT NULL DEFAULT ''
	);
	`
	_, err := db.conn.Exec(schema)
	if err != nil {
		return err
	}
	// prune was added after the initial backup_destinations table:
	// databases created before it get the column here, defaulting to
	// true so an existing destination keeps pruning. The error is
	// ignored when the column already exists, same pattern as the
	// backup_plans pre_steps ALTER.
	db.conn.Exec(`ALTER TABLE backup_destinations ADD COLUMN prune INTEGER NOT NULL DEFAULT 1`)          // ignore error if column already exists
	db.conn.Exec(`ALTER TABLE backup_destinations ADD COLUMN peer_id INTEGER NOT NULL DEFAULT 0`)        // ignore error if column already exists
	db.conn.Exec(`ALTER TABLE backup_destinations ADD COLUMN share_password INTEGER NOT NULL DEFAULT 0`) // ignore error if column already exists
	return nil
}

func (db *DB) ListBackupDestinations() ([]models.BackupDestination, error) {
	rows, err := db.conn.Query(`
		SELECT id, name, type, location, sealed_password, sealed_access_key, sealed_secret_key,
		       region, created_at, updated_at, last_test_at, last_test_ok, last_test_message, prune, peer_id, share_password
		FROM backup_destinations ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.BackupDestination
	for rows.Next() {
		d, err := scanBackupDestination(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (db *DB) GetBackupDestination(id int64) (*models.BackupDestination, error) {
	row := db.conn.QueryRow(`
		SELECT id, name, type, location, sealed_password, sealed_access_key, sealed_secret_key,
		       region, created_at, updated_at, last_test_at, last_test_ok, last_test_message, prune, peer_id, share_password
		FROM backup_destinations WHERE id = ?`, id)
	d, err := scanBackupDestinationRow(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (db *DB) CreateBackupDestination(d *models.BackupDestination) error {
	now := time.Now().UTC()
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	}
	d.UpdatedAt = now
	// prune is deliberately not part of the insert: the column
	// defaults to true, which is what a new destination gets, and the
	// model's zero value (false) must not silently turn pruning off.
	// SetBackupDestinationPrune is what flags an append-only one.
	result, err := db.conn.Exec(`
		INSERT INTO backup_destinations (name, type, location, sealed_password, sealed_access_key,
		                                 sealed_secret_key, region, peer_id, share_password, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.Name, d.Type, d.Location, d.SealedPassword, d.SealedAccessKey, d.SealedSecretKey,
		d.Region, d.PeerID, d.SharePassword, d.CreatedAt, d.UpdatedAt)
	if err != nil {
		return err
	}
	d.ID, err = result.LastInsertId()
	if err != nil {
		return err
	}
	// Report what the row actually got: the column default is true, and
	// the caller's model still holds its zero value.
	d.Prune = true
	return nil
}

func (db *DB) UpdateBackupDestination(d *models.BackupDestination) error {
	d.UpdatedAt = time.Now().UTC()
	// prune is not part of the update either: editing a destination
	// must not turn pruning off (or on) behind the back of whoever
	// flagged the repository append-only.
	_, err := db.conn.Exec(`
		UPDATE backup_destinations SET name=?, type=?, location=?, sealed_password=?,
		    sealed_access_key=?, sealed_secret_key=?, region=?, peer_id=?, share_password=?,
		    updated_at=?
		WHERE id=?`,
		d.Name, d.Type, d.Location, d.SealedPassword, d.SealedAccessKey, d.SealedSecretKey,
		d.Region, d.PeerID, d.SharePassword, d.UpdatedAt, d.ID)
	return err
}

// DeleteBackupDestination removes a destination. It refuses with
// ErrDestinationInUse while backup plans still reference it: the
// FOREIGN KEY clause is not enforced (the DSN does not turn foreign
// keys on), so deleting blindly would orphan those plans.
func (db *DB) DeleteBackupDestination(id int64) error {
	var plans int
	err := db.conn.QueryRow(`SELECT COUNT(*) FROM backup_plans WHERE destination_id = ?`, id).Scan(&plans)
	if err != nil {
		return fmt.Errorf("count backup plans: %w", err)
	}
	if plans > 0 {
		return fmt.Errorf("%w: destination %d is used by %d backup plan(s)", ErrDestinationInUse, id, plans)
	}
	result, err := db.conn.Exec(`DELETE FROM backup_destinations WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %d", ErrDestinationNotFound, id)
	}
	return nil
}

// SetBackupDestinationTestResult records the outcome of the last
// connectivity test for a destination.
func (db *DB) SetBackupDestinationTestResult(id int64, ok bool, message string) error {
	_, err := db.conn.Exec(`
		UPDATE backup_destinations SET last_test_at=?, last_test_ok=?, last_test_message=?
		WHERE id=?`,
		time.Now().UTC(), ok, message, id)
	return err
}

// ClearBackupDestinationTestResult resets the last_test_* columns,
// e.g. when an update invalidates a previously recorded test result.
func (db *DB) ClearBackupDestinationTestResult(id int64) error {
	_, err := db.conn.Exec(`
		UPDATE backup_destinations SET last_test_at=NULL, last_test_ok=0, last_test_message=''
		WHERE id=?`, id)
	return err
}

// SetBackupDestinationPrune flags whether the sender may prune this
// destination's repository with "restic forget --prune". It is true by
// default; an append-only repository — a Fleet peer repository, phase
// 4 — is flagged false so a run only marks snapshots as forgotten.
// The REST API and the web UI do not expose the flag yet.
func (db *DB) SetBackupDestinationPrune(id int64, prune bool) error {
	_, err := db.conn.Exec(`UPDATE backup_destinations SET prune=? WHERE id=?`, prune, id)
	return err
}

type backupDestinationScanner interface {
	Scan(dest ...interface{}) error
}

func scanBackupDestinationFields(s backupDestinationScanner) (models.BackupDestination, error) {
	var d models.BackupDestination
	var lastTestAt sql.NullTime
	err := s.Scan(&d.ID, &d.Name, &d.Type, &d.Location, &d.SealedPassword, &d.SealedAccessKey,
		&d.SealedSecretKey, &d.Region, &d.CreatedAt, &d.UpdatedAt, &lastTestAt, &d.LastTestOK, &d.LastTestMessage, &d.Prune,
		&d.PeerID, &d.SharePassword)
	if err != nil {
		return d, err
	}
	if lastTestAt.Valid {
		t := lastTestAt.Time
		d.LastTestAt = &t
	}
	return d, nil
}

func scanBackupDestination(rows *sql.Rows) (models.BackupDestination, error) {
	return scanBackupDestinationFields(rows)
}

func scanBackupDestinationRow(row *sql.Row) (models.BackupDestination, error) {
	return scanBackupDestinationFields(row)
}
