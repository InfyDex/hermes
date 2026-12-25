package database

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// migrateBackupRuns creates the backup_runs table, which records one
// row per execution of a backup plan.
func (db *DB) migrateBackupRuns() error {
	schema := `
	CREATE TABLE IF NOT EXISTS backup_runs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		plan_id INTEGER NOT NULL,
		started_at DATETIME NOT NULL,
		finished_at DATETIME,
		status TEXT NOT NULL DEFAULT 'running',
		snapshot_id TEXT NOT NULL DEFAULT '',
		files_new INTEGER NOT NULL DEFAULT 0,
		files_changed INTEGER NOT NULL DEFAULT 0,
		bytes_added INTEGER NOT NULL DEFAULT 0,
		bytes_total INTEGER NOT NULL DEFAULT 0,
		duration_s REAL NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		log_path TEXT NOT NULL DEFAULT '',
		FOREIGN KEY (plan_id) REFERENCES backup_plans(id)
	);
	CREATE INDEX IF NOT EXISTS idx_backup_runs_plan_id ON backup_runs(plan_id);
	CREATE INDEX IF NOT EXISTS idx_backup_runs_status ON backup_runs(status);
	`
	if _, err := db.conn.Exec(schema); err != nil {
		return err
	}
	// warning was added after the initial backup_runs table: databases
	// created before it get the column here. The error is ignored when
	// the column already exists, same pattern as the backup_plans
	// pre_steps ALTER.
	db.conn.Exec(`ALTER TABLE backup_runs ADD COLUMN warning TEXT NOT NULL DEFAULT ''`) // ignore error if column already exists
	// progress holds the last JSON progress snapshot of the run.
	db.conn.Exec(`ALTER TABLE backup_runs ADD COLUMN progress TEXT NOT NULL DEFAULT ''`) // ignore error if column already exists
	return nil
}

// CreateBackupRun stores a new run row and sets its ID. The caller sets
// Status (normally "running") and StartedAt; the finishing fields stay
// at their defaults until UpdateBackupRun is called.
func (db *DB) CreateBackupRun(r *models.BackupRun) error {
	result, err := db.conn.Exec(`
		INSERT INTO backup_runs (plan_id, started_at, status, log_path)
		VALUES (?, ?, ?, ?)`,
		r.PlanID, r.StartedAt, r.Status, r.LogPath)
	if err != nil {
		return err
	}
	r.ID, err = result.LastInsertId()
	return err
}

// UpdateBackupRun stores the finishing state of a run: when it ended,
// its final status, the restic snapshot statistics, the duration, the
// error message, the non-fatal warning and the log path.
func (db *DB) UpdateBackupRun(r *models.BackupRun) error {
	_, err := db.conn.Exec(`
		UPDATE backup_runs SET finished_at=?, status=?, snapshot_id=?, files_new=?,
		    files_changed=?, bytes_added=?, bytes_total=?, duration_s=?, error=?, warning=?, log_path=?
		WHERE id=?`,
		r.FinishedAt, r.Status, r.SnapshotID, r.FilesNew,
		r.FilesChanged, r.BytesAdded, r.BytesTotal, r.DurationS, r.Error, r.Warning, r.LogPath, r.ID)
	return err
}

// SetBackupRunLogPath records where a run writes its log. The log file
// is named after the run id (backup-<planID>-<runID>.log), so the path
// is only known once the row exists.
func (db *DB) SetBackupRunLogPath(id int64, path string) error {
	_, err := db.conn.Exec(`UPDATE backup_runs SET log_path=? WHERE id=?`, path, id)
	return err
}

// SetBackupRunProgress stores the latest progress snapshot of a run.
func (db *DB) SetBackupRunProgress(id int64, progress string) error {
	_, err := db.conn.Exec(`UPDATE backup_runs SET progress=? WHERE id=?`, progress, id)
	return err
}

// GetBackupRunProgress returns the stored progress snapshot of a run,
// empty when there is none or no such run.
func (db *DB) GetBackupRunProgress(id int64) (string, error) {
	var progress string
	err := db.conn.QueryRow(`SELECT progress FROM backup_runs WHERE id=?`, id).Scan(&progress)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return progress, err
}

// GetBackupRun returns the run with the given ID, or nil when no such
// run exists.
func (db *DB) GetBackupRun(id int64) (*models.BackupRun, error) {
	row := db.conn.QueryRow(`
		SELECT id, plan_id, started_at, finished_at, status, snapshot_id,
		       files_new, files_changed, bytes_added, bytes_total, duration_s, error, warning, log_path
		FROM backup_runs WHERE id = ?`, id)
	r, err := scanBackupRunRow(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ListBackupRuns returns the runs of a plan, newest first. A limit of
// zero or less returns every run of the plan.
func (db *DB) ListBackupRuns(planID int64, limit int) ([]models.BackupRun, error) {
	query := `
		SELECT id, plan_id, started_at, finished_at, status, snapshot_id,
		       files_new, files_changed, bytes_added, bytes_total, duration_s, error, warning, log_path
		FROM backup_runs WHERE plan_id = ? ORDER BY id DESC`
	var args []interface{}
	args = append(args, planID)
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := db.conn.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.BackupRun
	for rows.Next() {
		r, err := scanBackupRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListRunningBackupRuns returns every run still marked "running",
// oldest first.
func (db *DB) ListRunningBackupRuns() ([]models.BackupRun, error) {
	rows, err := db.conn.Query(`
		SELECT id, plan_id, started_at, finished_at, status, snapshot_id,
		       files_new, files_changed, bytes_added, bytes_total, duration_s, error, warning, log_path
		FROM backup_runs WHERE status = ? ORDER BY id`, models.BackupRunStatusRunning)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.BackupRun
	for rows.Next() {
		r, err := scanBackupRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListOldBackupRuns returns the runs that started before the cutoff
// and are no longer running, oldest first. A run still marked "running"
// is never returned: the retention sweep must not delete the record or
// the log of a run that may still be writing them. The newest
// successful run of each existing plan is never returned either: the
// backup-age monitor needs it however old it is.
func (db *DB) ListOldBackupRuns(cutoff time.Time) ([]models.BackupRun, error) {
	rows, err := db.conn.Query(`
		SELECT id, plan_id, started_at, finished_at, status, snapshot_id,
		       files_new, files_changed, bytes_added, bytes_total, duration_s, error, warning, log_path
		FROM backup_runs WHERE started_at < ? AND status != ?
		AND id NOT IN (
			SELECT MAX(r.id) FROM backup_runs r
			JOIN backup_plans p ON p.id = r.plan_id
			WHERE r.status = ? GROUP BY r.plan_id)
		ORDER BY id`,
		cutoff, models.BackupRunStatusRunning, models.BackupRunStatusOK)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.BackupRun
	for rows.Next() {
		r, err := scanBackupRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteBackupRun removes the run row with the given ID. Deleting a
// missing ID is not an error: the sweep is idempotent.
func (db *DB) DeleteBackupRun(id int64) error {
	_, err := db.conn.Exec(`DELETE FROM backup_runs WHERE id=?`, id)
	return err
}

// CountRunningBackupRuns reports how many runs of a plan are still
// marked "running". A healthy process keeps this at most one per plan;
// a value above one means earlier runs crashed before finishing.
func (db *DB) CountRunningBackupRuns(planID int64) (int, error) {
	var n int
	err := db.conn.QueryRow(`SELECT COUNT(*) FROM backup_runs WHERE plan_id = ? AND status = ?`,
		planID, models.BackupRunStatusRunning).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count running backup runs: %w", err)
	}
	return n, err
}

// staleRunErrorMessage is what a run left behind by a crash is
// recorded with.
const staleRunErrorMessage = "run left running by a crash; marked failed at startup"

// MarkStaleRunningFailed fails every run still marked "running".
// Such a row can only come from a run whose process died before it
// could finish, so the caller marks them at startup, before any new run
// starts. Their finish time is now and their duration the time since
// they started, which overstates how long the work really ran; the
// alternative is no finish time at all. It returns how many rows were
// marked.
func (db *DB) MarkStaleRunningFailed() (int, error) {
	rows, err := db.conn.Query(`SELECT id, started_at FROM backup_runs WHERE status = ?`,
		models.BackupRunStatusRunning)
	if err != nil {
		return 0, fmt.Errorf("select stale backup runs: %w", err)
	}
	var ids []int64
	var starts []time.Time
	for rows.Next() {
		var id int64
		var started time.Time
		if err := rows.Scan(&id, &started); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan stale backup run: %w", err)
		}
		ids = append(ids, id)
		starts = append(starts, started)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("select stale backup runs: %w", err)
	}
	rows.Close()

	now := time.Now().UTC()
	marked := 0
	for i, id := range ids {
		_, err := db.conn.Exec(`
			UPDATE backup_runs SET status=?, finished_at=?, duration_s=?, error=? WHERE id=?`,
			models.BackupRunStatusFailed, now, now.Sub(starts[i]).Seconds(), staleRunErrorMessage, id)
		if err != nil {
			return marked, fmt.Errorf("fail stale backup run %d: %w", id, err)
		}
		marked++
	}
	return marked, nil
}

type backupRunScanner interface {
	Scan(dest ...interface{}) error
}

func scanBackupRunFields(s backupRunScanner) (models.BackupRun, error) {
	var r models.BackupRun
	err := s.Scan(&r.ID, &r.PlanID, &r.StartedAt, &r.FinishedAt, &r.Status, &r.SnapshotID,
		&r.FilesNew, &r.FilesChanged, &r.BytesAdded, &r.BytesTotal, &r.DurationS, &r.Error, &r.Warning, &r.LogPath)
	return r, err
}

func scanBackupRun(rows *sql.Rows) (models.BackupRun, error) {
	return scanBackupRunFields(rows)
}

func scanBackupRunRow(row *sql.Row) (models.BackupRun, error) {
	return scanBackupRunFields(row)
}
