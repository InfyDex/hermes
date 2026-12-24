package database

import (
	"database/sql"
	"errors"
)

// migrateMonitorState creates the table holding the alert state of the
// monitors.
func (db *DB) migrateMonitorState() error {
	_, err := db.conn.Exec(`
	CREATE TABLE IF NOT EXISTS monitor_state (
		key TEXT PRIMARY KEY,
		level TEXT NOT NULL,
		pending INTEGER NOT NULL DEFAULT 0
	);`)
	return err
}

// MonitorState returns the last alerted level of a monitor key, "" when
// there is none, and whether its delivery is still pending.
func (db *DB) MonitorState(key string) (level string, pending bool, err error) {
	err = db.conn.QueryRow(`SELECT level, pending FROM monitor_state WHERE key = ?`, key).Scan(&level, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return level, pending, err
}

// SetMonitorState stores the alert state of a monitor key.
func (db *DB) SetMonitorState(key, level string, pending bool) error {
	_, err := db.conn.Exec(`INSERT OR REPLACE INTO monitor_state (key, level, pending) VALUES (?, ?, ?)`,
		key, level, pending)
	return err
}
