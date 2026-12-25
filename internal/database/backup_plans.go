package database

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func (db *DB) migrateBackupPlans() error {
	schema := `
	CREATE TABLE IF NOT EXISTS backup_plans (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		destination_id INTEGER NOT NULL,
		sources TEXT NOT NULL DEFAULT '[]',
		excludes TEXT NOT NULL DEFAULT '[]',
		exclude_presets TEXT NOT NULL DEFAULT '[]',
		pre_steps TEXT NOT NULL DEFAULT '[]',
		cron_expr TEXT NOT NULL DEFAULT '',
		enabled INTEGER NOT NULL DEFAULT 0,
		bandwidth_up_kbps INTEGER NOT NULL DEFAULT 0,
		bandwidth_down_kbps INTEGER NOT NULL DEFAULT 0,
		window_start TEXT NOT NULL DEFAULT '',
		window_end TEXT NOT NULL DEFAULT '',
		retention TEXT NOT NULL DEFAULT '{}',
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (destination_id) REFERENCES backup_destinations(id)
	);
	CREATE INDEX IF NOT EXISTS idx_backup_plans_destination_id ON backup_plans(destination_id);
	`
	_, err := db.conn.Exec(schema)
	if err != nil {
		return err
	}
	// pre_steps was added after the initial backup_plans table:
	// databases created before it get the column here. The error is
	// ignored when the column already exists, same pattern as the
	// jobs ALTER statements in database.go.
	db.conn.Exec(`ALTER TABLE backup_plans ADD COLUMN pre_steps TEXT NOT NULL DEFAULT '[]'`)    // ignore error if column already exists
	db.conn.Exec(`ALTER TABLE backup_plans ADD COLUMN restore_test INTEGER NOT NULL DEFAULT 0`) // same
	return nil
}

// CreateBackupPlan validates the plan, checks that its destination
// exists, stores a new row and sets ID, CreatedAt and UpdatedAt on p.
// A name that collides with an existing plan yields ErrDuplicateName.
func (db *DB) CreateBackupPlan(p *models.BackupPlan) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if err := db.checkPlanDestination(p.DestinationID); err != nil {
		return err
	}
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	sources, err := marshalPlanList(p.Sources)
	if err != nil {
		return fmt.Errorf("encode backup plan sources: %w", err)
	}
	excludes, err := marshalPlanList(p.Excludes)
	if err != nil {
		return fmt.Errorf("encode backup plan excludes: %w", err)
	}
	presets, err := marshalPlanList(p.ExcludePresets)
	if err != nil {
		return fmt.Errorf("encode backup plan exclude presets: %w", err)
	}
	preSteps, err := marshalPlanPreSteps(p.PreSteps)
	if err != nil {
		return fmt.Errorf("encode backup plan pre-steps: %w", err)
	}
	retention, err := json.Marshal(p.Retention)
	if err != nil {
		return fmt.Errorf("encode backup plan retention: %w", err)
	}
	result, err := db.conn.Exec(`
		INSERT INTO backup_plans (name, destination_id, sources, excludes, exclude_presets,
		                          pre_steps, cron_expr, enabled, bandwidth_up_kbps, bandwidth_down_kbps,
		                          window_start, window_end, retention, created_at, updated_at, restore_test)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.Name, p.DestinationID, sources, excludes, presets, preSteps,
		p.CronExpr, p.Enabled, p.BandwidthUpKbps, p.BandwidthDownKbps,
		p.WindowStart, p.WindowEnd, retention, p.CreatedAt, p.UpdatedAt, p.RestoreTest)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: %q", ErrDuplicateName, p.Name)
		}
		return err
	}
	p.ID, err = result.LastInsertId()
	return err
}

// UpdateBackupPlan validates the plan, checks that its destination
// exists and the plan itself does, stores the updated row and bumps
// UpdatedAt. A name that collides with another plan yields
// ErrDuplicateName; a missing plan id yields ErrPlanNotFound.
func (db *DB) UpdateBackupPlan(p *models.BackupPlan) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if err := db.checkPlanDestination(p.DestinationID); err != nil {
		return err
	}
	p.UpdatedAt = time.Now().UTC()
	sources, err := marshalPlanList(p.Sources)
	if err != nil {
		return fmt.Errorf("encode backup plan sources: %w", err)
	}
	excludes, err := marshalPlanList(p.Excludes)
	if err != nil {
		return fmt.Errorf("encode backup plan excludes: %w", err)
	}
	presets, err := marshalPlanList(p.ExcludePresets)
	if err != nil {
		return fmt.Errorf("encode backup plan exclude presets: %w", err)
	}
	preSteps, err := marshalPlanPreSteps(p.PreSteps)
	if err != nil {
		return fmt.Errorf("encode backup plan pre-steps: %w", err)
	}
	retention, err := json.Marshal(p.Retention)
	if err != nil {
		return fmt.Errorf("encode backup plan retention: %w", err)
	}
	result, err := db.conn.Exec(`
		UPDATE backup_plans SET name=?, destination_id=?, sources=?, excludes=?, exclude_presets=?,
		    pre_steps=?, cron_expr=?, enabled=?, bandwidth_up_kbps=?, bandwidth_down_kbps=?,
		    window_start=?, window_end=?, retention=?, updated_at=?, restore_test=?
		WHERE id=?`,
		p.Name, p.DestinationID, sources, excludes, presets, preSteps,
		p.CronExpr, p.Enabled, p.BandwidthUpKbps, p.BandwidthDownKbps,
		p.WindowStart, p.WindowEnd, retention, p.UpdatedAt, p.RestoreTest, p.ID)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: %q", ErrDuplicateName, p.Name)
		}
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %d", ErrPlanNotFound, p.ID)
	}
	return nil
}

// checkPlanDestination reports ErrDestinationNotFound when no backup
// destination with the given id exists. The FOREIGN KEY clause on
// backup_plans.destination_id is not enforced (the DSN does not turn
// foreign keys on), so the store checks the reference itself.
func (db *DB) checkPlanDestination(id int64) error {
	var n int
	err := db.conn.QueryRow(`SELECT COUNT(*) FROM backup_destinations WHERE id = ?`, id).Scan(&n)
	if err != nil {
		return fmt.Errorf("check backup destination: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %d", ErrDestinationNotFound, id)
	}
	return nil
}

// isUniqueViolation reports whether err is a SQLite UNIQUE constraint
// failure.
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func (db *DB) GetBackupPlan(id int64) (*models.BackupPlan, error) {
	row := db.conn.QueryRow(`
		SELECT id, name, destination_id, sources, excludes, exclude_presets, pre_steps,
		       cron_expr, enabled, bandwidth_up_kbps, bandwidth_down_kbps,
		       window_start, window_end, retention, created_at, updated_at, restore_test
		FROM backup_plans WHERE id = ?`, id)
	p, err := scanBackupPlanRow(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (db *DB) ListBackupPlans() ([]models.BackupPlan, error) {
	rows, err := db.conn.Query(`
		SELECT id, name, destination_id, sources, excludes, exclude_presets, pre_steps,
		       cron_expr, enabled, bandwidth_up_kbps, bandwidth_down_kbps,
		       window_start, window_end, retention, created_at, updated_at, restore_test
		FROM backup_plans ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.BackupPlan
	for rows.Next() {
		p, err := scanBackupPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (db *DB) DeleteBackupPlan(id int64) error {
	result, err := db.conn.Exec(`DELETE FROM backup_plans WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %d", ErrPlanNotFound, id)
	}
	return nil
}

type backupPlanScanner interface {
	Scan(dest ...interface{}) error
}

func scanBackupPlanFields(s backupPlanScanner) (models.BackupPlan, error) {
	var p models.BackupPlan
	var sources, excludes, presets, preSteps, retention []byte
	err := s.Scan(&p.ID, &p.Name, &p.DestinationID, &sources, &excludes, &presets, &preSteps,
		&p.CronExpr, &p.Enabled, &p.BandwidthUpKbps, &p.BandwidthDownKbps,
		&p.WindowStart, &p.WindowEnd, &retention, &p.CreatedAt, &p.UpdatedAt, &p.RestoreTest)
	if err != nil {
		return p, err
	}
	if err := unmarshalPlanList(sources, &p.Sources); err != nil {
		return p, fmt.Errorf("decode backup plan sources: %w", err)
	}
	if err := unmarshalPlanList(excludes, &p.Excludes); err != nil {
		return p, fmt.Errorf("decode backup plan excludes: %w", err)
	}
	if err := unmarshalPlanList(presets, &p.ExcludePresets); err != nil {
		return p, fmt.Errorf("decode backup plan exclude presets: %w", err)
	}
	if err := unmarshalPlanPreSteps(preSteps, &p.PreSteps); err != nil {
		return p, fmt.Errorf("decode backup plan pre-steps: %w", err)
	}
	if err := json.Unmarshal(retention, &p.Retention); err != nil {
		return p, fmt.Errorf("decode backup plan retention: %w", err)
	}
	return p, nil
}

func scanBackupPlan(rows *sql.Rows) (models.BackupPlan, error) {
	return scanBackupPlanFields(rows)
}

func scanBackupPlanRow(row *sql.Row) (models.BackupPlan, error) {
	return scanBackupPlanFields(row)
}

// marshalPlanList encodes a string list for storage; a nil list is
// stored as an empty JSON array.
func marshalPlanList(list []string) ([]byte, error) {
	if list == nil {
		list = []string{}
	}
	return json.Marshal(list)
}

// unmarshalPlanList decodes a stored string list; JSON null decodes
// to an empty slice.
func unmarshalPlanList(data []byte, out *[]string) error {
	if err := json.Unmarshal(data, out); err != nil {
		return err
	}
	if *out == nil {
		*out = []string{}
	}
	return nil
}

// marshalPlanPreSteps encodes the pre-step list for storage; a nil
// list is stored as an empty JSON array.
func marshalPlanPreSteps(steps []models.BackupPreStep) ([]byte, error) {
	if steps == nil {
		steps = []models.BackupPreStep{}
	}
	return json.Marshal(steps)
}

// unmarshalPlanPreSteps decodes a stored pre-step list; JSON null
// decodes to an empty slice.
func unmarshalPlanPreSteps(data []byte, out *[]models.BackupPreStep) error {
	if err := json.Unmarshal(data, out); err != nil {
		return err
	}
	if *out == nil {
		*out = []models.BackupPreStep{}
	}
	return nil
}
