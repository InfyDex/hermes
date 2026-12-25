package database

import (
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// migrateDiskSamples creates the table holding the disk usage history
// behind the growth forecast.
func (db *DB) migrateDiskSamples() error {
	_, err := db.conn.Exec(`
	CREATE TABLE IF NOT EXISTS disk_samples (
		path TEXT NOT NULL,
		taken_at INTEGER NOT NULL,
		used INTEGER NOT NULL,
		avail INTEGER NOT NULL,
		PRIMARY KEY (path, taken_at)
	);`)
	return err
}

// AddDiskSample stores a sample; one taken in the same second for the
// same path is replaced.
func (db *DB) AddDiskSample(s models.DiskSample) error {
	_, err := db.conn.Exec(`INSERT OR REPLACE INTO disk_samples (path, taken_at, used, avail) VALUES (?, ?, ?, ?)`,
		s.Path, s.TakenAt.Unix(), int64(s.Used), int64(s.Avail))
	return err
}

// ListDiskSamples returns the samples of path taken at or after since,
// oldest first.
func (db *DB) ListDiskSamples(path string, since time.Time) ([]models.DiskSample, error) {
	rows, err := db.conn.Query(`SELECT taken_at, used, avail FROM disk_samples
		WHERE path = ? AND taken_at >= ? ORDER BY taken_at`, path, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.DiskSample
	for rows.Next() {
		var taken, used, avail int64
		if err := rows.Scan(&taken, &used, &avail); err != nil {
			return nil, err
		}
		out = append(out, models.DiskSample{Path: path, TakenAt: time.Unix(taken, 0).UTC(), Used: uint64(used), Avail: uint64(avail)})
	}
	return out, rows.Err()
}

// DeleteDiskSamplesBefore removes the samples taken before cutoff.
func (db *DB) DeleteDiskSamplesBefore(cutoff time.Time) error {
	_, err := db.conn.Exec(`DELETE FROM disk_samples WHERE taken_at < ?`, cutoff.Unix())
	return err
}
